package addon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/platform/process"
	"github.com/inipew/goultroid/internal/tasks"
)

// Manager coordinates addon installation, validation, capability gating,
// external-process lifecycle, and database persistence.
type runtimeStartup struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type Manager struct {
	repo         Repository
	gate         *CapabilityGate
	broker       *CapabilityBroker
	procMgr      *process.Manager
	appVersion   string
	logger       logging.Logger
	shuttingDown atomic.Bool

	runtimeMu         sync.RWMutex
	runtimes          map[string]*ExternalRuntime
	runtimeBindings   map[string]*runtimeBinding
	runtimeStarting   map[string]*runtimeStartup
	eventBus          *core.EventBus
	commandRouter     *core.Router
	taskClient        tasks.Client
	runtimeGeneration atomic.Uint64
}

func NewManager(repo Repository, gate *CapabilityGate, appVersion string, logger logging.Logger) *Manager {
	if logger == nil {
		logger = logging.Nop()
	}
	if gate == nil {
		gate = NewCapabilityGate()
	}
	if appVersion == "" {
		appVersion = "1.0.0"
	}
	return &Manager{
		repo: repo, gate: gate, broker: NewCapabilityBroker(gate), appVersion: appVersion,
		logger: logger.Named("addon"), runtimes: make(map[string]*ExternalRuntime),
		runtimeBindings: make(map[string]*runtimeBinding),
		runtimeStarting: make(map[string]*runtimeStartup),
	}
}

func (m *Manager) Gate() *CapabilityGate     { return m.gate }
func (m *Manager) Broker() *CapabilityBroker { return m.broker }

func (m *Manager) GrantPrivilegedCapability(ctx context.Context, name string, capability Capability) error {
	cleanName := strings.ToLower(strings.TrimSpace(name))
	if m.repo != nil {
		rec, err := m.repo.GetAddon(ctx, cleanName)
		if err != nil || rec == nil {
			return ErrAddonNotFound
		}
		if rec.Status != string(StatusActive) {
			return ErrAddonDisabled
		}
	}
	return m.gate.AllowPrivileged(cleanName, capability)
}

func (m *Manager) RevokePrivilegedCapability(name string, capability Capability) {
	m.gate.RevokePrivileged(strings.ToLower(strings.TrimSpace(name)), capability)
}

// SetProcessManager attaches a process.Manager to supervise addon external processes.
func (m *Manager) SetProcessManager(pm *process.Manager) {
	m.runtimeMu.Lock()
	defer m.runtimeMu.Unlock()
	m.procMgr = pm
	for _, rt := range m.runtimes {
		rt.SetProcessManager(pm)
	}
}

func (m *Manager) LoadInstalled(ctx context.Context) error {
	if m.repo == nil {
		return nil
	}
	addons, err := m.repo.ListAddons(ctx)
	if err != nil {
		return fmt.Errorf("failed to list installed addons: %w", err)
	}
	count := 0
	for _, a := range addons {
		if a.Status == string(StatusActive) {
			m.gate.Register(a.Name, parseCapabilitiesString(a.Capabilities))
			count++
		}
	}
	m.logger.Info("loaded active external addons",
		logging.Component("addon"),
		logging.Operation("load"),
		logging.Event("addons_loaded"),
		logging.Int("active_count", count),
	)
	return nil
}

func (m *Manager) Install(ctx context.Context, rawManifest []byte, sourceURL string) (*Manifest, error) {
	manifest, err := ParseManifest(rawManifest)
	if err != nil {
		return nil, err
	}
	if err := CheckCompatibility(manifest, m.appVersion); err != nil {
		return nil, err
	}
	if m.repo != nil {
		existing, err := m.repo.GetAddon(ctx, manifest.Name)
		if err == nil && existing != nil {
			return nil, fmt.Errorf("%w: addon %q is already installed", ErrAddonAlreadyInstalled, manifest.Name)
		}
		now := time.Now().UTC()
		rec := &AddonRecord{
			Name: manifest.Name, Version: manifest.Version, Description: manifest.Description,
			Author: manifest.Author, SourceURL: sourceURL, Status: string(StatusActive),
			Capabilities: joinCapabilities(manifest.Capabilities), MinVersion: manifest.MinGoUltroid,
			InstalledAt: now, UpdatedAt: now,
		}
		if err := m.repo.SaveAddon(ctx, rec); err != nil {
			return nil, fmt.Errorf("failed to persist addon: %w", err)
		}
		if contracts, ok := m.repo.(ContractRepository); ok {
			if err := contracts.SaveContract(ctx, manifest.Name, AddonContract{
				Commands: append([]string(nil), manifest.Commands...),
				Events:   append([]EventType(nil), manifest.Events...),
			}); err != nil {
				_ = m.repo.DeleteAddon(ctx, manifest.Name)
				return nil, fmt.Errorf("failed to persist addon runtime contract: %w", err)
			}
		} else if len(manifest.Commands) > 0 || len(manifest.Events) > 0 {
			_ = m.repo.DeleteAddon(ctx, manifest.Name)
			return nil, fmt.Errorf("%w: repository cannot persist addon runtime contract", ErrRuntimeBoundaryUnavailable)
		}
	}
	m.gate.Register(manifest.Name, manifest.Capabilities)
	m.logger.Info("installed addon",
		logging.Component("addon"),
		logging.Operation("install"),
		logging.Event("addon_installed"),
		logging.String("name", manifest.Name),
		logging.String("version", manifest.Version),
		logging.Int("capabilities", len(manifest.Capabilities)),
	)
	return manifest, nil
}

// StartRuntime validates and starts an installed addon executable. The optional
// SHA-256 digest is checked before process creation when supplied.
func (m *Manager) StartRuntime(ctx context.Context, name, executable, expectedSHA256 string) error {
	if m.shuttingDown.Load() {
		return errors.New("addon manager is shutting down")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	cleanName := strings.ToLower(strings.TrimSpace(name))
	if cleanName == "" {
		return ErrAddonNotFound
	}
	startCtx, startCancel := context.WithCancel(ctx)
	startup := &runtimeStartup{cancel: startCancel, done: make(chan struct{})}
	m.runtimeMu.Lock()
	if m.shuttingDown.Load() {
		m.runtimeMu.Unlock()
		startCancel()
		return errors.New("addon manager is shutting down")
	}
	if _, running := m.runtimes[cleanName]; running {
		m.runtimeMu.Unlock()
		startCancel()
		return ErrAddonRuntimeRunning
	}
	if _, starting := m.runtimeStarting[cleanName]; starting {
		m.runtimeMu.Unlock()
		startCancel()
		return ErrAddonRuntimeRunning
	}
	m.runtimeStarting[cleanName] = startup
	m.runtimeMu.Unlock()
	defer func() {
		startCancel()
		m.runtimeMu.Lock()
		if m.runtimeStarting[cleanName] == startup {
			delete(m.runtimeStarting, cleanName)
		}
		m.runtimeMu.Unlock()
		close(startup.done)
	}()

	manifest, err := m.manifestForRuntime(startCtx, cleanName)
	if err != nil {
		return err
	}
	if expectedSHA256 != "" {
		if err := VerifySHA256(executable, expectedSHA256); err != nil {
			return err
		}
	}

	runtime := NewExternalRuntime(*manifest, executable, m.broker)
	runtime.SetLogger(m.logger)
	m.runtimeMu.RLock()
	pm := m.procMgr
	m.runtimeMu.RUnlock()
	if pm != nil {
		runtime.SetProcessManager(pm)
	}
	if err := runtime.Start(startCtx); err != nil {
		return err
	}
	if err := startCtx.Err(); err != nil {
		_ = runtime.Stop()
		return err
	}

	binding, err := m.bindRuntimeContract(cleanName, *manifest, runtime)
	if err != nil {
		_ = runtime.Stop()
		return err
	}

	m.runtimeMu.Lock()
	if m.shuttingDown.Load() || startCtx.Err() != nil {
		client := m.taskClient
		m.runtimeMu.Unlock()
		binding.close(client)
		_ = runtime.Stop()
		if err := startCtx.Err(); err != nil {
			return err
		}
		return errors.New("addon manager is shutting down")
	}
	m.runtimes[cleanName] = runtime
	m.runtimeBindings[cleanName] = binding
	m.runtimeMu.Unlock()

	go m.watchRuntime(cleanName, runtime)

	m.logger.Info("started addon runtime",
		logging.Component("addon"),
		logging.Operation("start_runtime"),
		logging.Event("addon_runtime_started"),
		logging.String("name", cleanName),
		logging.String("executable", executable),
		logging.Uint64("generation", binding.scope.Generation),
	)
	return nil
}

func (m *Manager) StopRuntime(name string) error {
	cleanName := strings.ToLower(strings.TrimSpace(name))
	m.runtimeMu.Lock()
	runtime := m.runtimes[cleanName]
	binding := m.runtimeBindings[cleanName]
	startup := m.runtimeStarting[cleanName]
	client := m.taskClient
	delete(m.runtimes, cleanName)
	delete(m.runtimeBindings, cleanName)
	m.runtimeMu.Unlock()
	if startup != nil {
		startup.cancel()
		<-startup.done
	}
	if binding != nil {
		binding.close(client)
	}
	if runtime == nil {
		return nil
	}
	if err := runtime.Stop(); err != nil {
		return fmt.Errorf("stop addon %q: %w", cleanName, err)
	}
	return nil
}

func (m *Manager) RuntimeRunning(name string) bool {
	cleanName := strings.ToLower(strings.TrimSpace(name))
	m.runtimeMu.RLock()
	runtime := m.runtimes[cleanName]
	m.runtimeMu.RUnlock()
	return runtime != nil && runtime.Running()
}

// callRuntime performs an already-authorized IPC request. Keeping this boundary
// private prevents callers from bypassing the capability broker.
func (m *Manager) callRuntime(ctx context.Context, name, method string, params any) (interface{}, error) {
	if m.shuttingDown.Load() {
		return nil, ErrAddonDisabled
	}
	cleanName := strings.ToLower(strings.TrimSpace(name))
	m.runtimeMu.RLock()
	runtime := m.runtimes[cleanName]
	m.runtimeMu.RUnlock()
	if runtime == nil {
		return nil, ErrAddonDisabled
	}
	result, err := runtime.Call(ctx, method, params)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (m *Manager) CallRuntimeWithCapability(ctx context.Context, name string, capability Capability, method string, params any) (interface{}, error) {
	cleanName := strings.ToLower(strings.TrimSpace(name))
	if err := m.broker.Authorize(cleanName, capability); err != nil {
		return nil, err
	}
	operation := RuntimeOperation(method)
	required, ok := RequiredCapability(operation)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedRuntimeOperation, method)
	}
	if required == "" {
		return nil, fmt.Errorf("%w: operation %q is host-contract only", ErrUnauthorizedCapability, operation)
	}
	if required != capability {
		return nil, fmt.Errorf("%w: operation %q requires %q, not %q", ErrUnauthorizedCapability, operation, required, capability)
	}
	return m.callRuntime(ctx, cleanName, string(operation), params)
}

func (m *Manager) ShutdownRuntimes() error {
	m.shuttingDown.Store(true)
	m.runtimeMu.Lock()
	runtimes := make(map[string]*ExternalRuntime, len(m.runtimes))
	bindings := make(map[string]*runtimeBinding, len(m.runtimeBindings))
	starting := make([]*runtimeStartup, 0, len(m.runtimeStarting))
	for name, runtime := range m.runtimes {
		runtimes[name] = runtime
	}
	for name, binding := range m.runtimeBindings {
		bindings[name] = binding
	}
	for _, startup := range m.runtimeStarting {
		if startup != nil {
			starting = append(starting, startup)
		}
	}
	client := m.taskClient
	m.runtimes = make(map[string]*ExternalRuntime)
	m.runtimeBindings = make(map[string]*runtimeBinding)
	m.runtimeMu.Unlock()
	for _, startup := range starting {
		startup.cancel()
	}
	for _, binding := range bindings {
		if binding != nil {
			binding.close(client)
		}
	}
	var firstErr error
	for name, runtime := range runtimes {
		if err := runtime.Stop(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("stop addon %q: %w", name, err)
		}
	}
	for _, startup := range starting {
		<-startup.done
	}
	return firstErr
}

func (m *Manager) manifestForRuntime(ctx context.Context, name string) (*Manifest, error) {
	if m.repo == nil {
		return nil, ErrAddonNotFound
	}
	rec, err := m.repo.GetAddon(ctx, name)
	if err != nil || rec == nil {
		return nil, ErrAddonNotFound
	}
	if rec.Status != string(StatusActive) {
		return nil, ErrAddonDisabled
	}
	manifest := &Manifest{Name: rec.Name, Version: rec.Version, Description: rec.Description, Author: rec.Author, MinGoUltroid: rec.MinVersion, Capabilities: parseCapabilitiesString(rec.Capabilities)}
	if contracts, ok := m.repo.(ContractRepository); ok {
		contract, err := contracts.GetContract(ctx, name)
		if err != nil {
			return nil, err
		}
		manifest.Commands = append([]string(nil), contract.Commands...)
		manifest.Events = append([]EventType(nil), contract.Events...)
		if len(manifest.Commands) > 0 || len(manifest.Events) > 0 {
			if err := ValidateManifest(manifest); err != nil {
				return nil, fmt.Errorf("invalid persisted addon contract: %w", err)
			}
		}
	}
	return manifest, nil
}

func (m *Manager) Uninstall(ctx context.Context, name string) error {
	cleanName := strings.ToLower(strings.TrimSpace(name))
	if err := m.StopRuntime(cleanName); err != nil {
		return err
	}
	if m.repo != nil {
		existing, err := m.repo.GetAddon(ctx, cleanName)
		if err != nil || existing == nil {
			return ErrAddonNotFound
		}
		if err := m.repo.DeleteAddon(ctx, cleanName); err != nil {
			return fmt.Errorf("failed to delete addon from db: %w", err)
		}
	}
	if contracts, ok := m.repo.(ContractRepository); ok {
		if err := contracts.DeleteContract(ctx, cleanName); err != nil {
			m.logger.Warn("failed to delete stale addon contract",
				logging.Component("addon"),
				logging.Operation("uninstall"),
				logging.Event("addon_contract_delete_failed"),
				logging.String("name", cleanName),
				logging.Error(err),
			)
		}
	}
	m.gate.Unregister(cleanName)
	m.gate.ClearPrivileged(cleanName)
	m.logger.Info("uninstalled addon",
		logging.Component("addon"),
		logging.Operation("uninstall"),
		logging.Event("addon_uninstalled"),
		logging.String("name", cleanName),
	)
	return nil
}

func (m *Manager) Enable(ctx context.Context, name string) error {
	cleanName := strings.ToLower(strings.TrimSpace(name))
	if m.repo == nil {
		return nil
	}
	rec, err := m.repo.GetAddon(ctx, cleanName)
	if err != nil || rec == nil {
		return ErrAddonNotFound
	}
	if rec.Status == string(StatusActive) {
		return nil
	}
	if err := m.repo.SetAddonStatus(ctx, cleanName, string(StatusActive)); err != nil {
		return err
	}
	m.gate.Register(cleanName, parseCapabilitiesString(rec.Capabilities))
	m.logger.Info("enabled addon",
		logging.Component("addon"),
		logging.Operation("enable"),
		logging.Event("addon_enabled"),
		logging.String("name", cleanName),
	)
	return nil
}

func (m *Manager) Disable(ctx context.Context, name string) error {
	cleanName := strings.ToLower(strings.TrimSpace(name))
	if err := m.StopRuntime(cleanName); err != nil {
		return err
	}
	if m.repo == nil {
		return nil
	}
	rec, err := m.repo.GetAddon(ctx, cleanName)
	if err != nil || rec == nil {
		return ErrAddonNotFound
	}
	if rec.Status == string(StatusDisabled) {
		return nil
	}
	if err := m.repo.SetAddonStatus(ctx, cleanName, string(StatusDisabled)); err != nil {
		return err
	}
	m.gate.Unregister(cleanName)
	m.logger.Info("disabled addon",
		logging.Component("addon"),
		logging.Operation("disable"),
		logging.Event("addon_disabled"),
		logging.String("name", cleanName),
	)
	return nil
}

func (m *Manager) List(ctx context.Context) ([]*AddonRecord, error) {
	if m.repo == nil {
		return nil, nil
	}
	return m.repo.ListAddons(ctx)
}

func (m *Manager) Get(ctx context.Context, name string) (*AddonRecord, error) {
	if m.repo == nil {
		return nil, ErrAddonNotFound
	}
	rec, err := m.repo.GetAddon(ctx, name)
	if err != nil || rec == nil {
		return nil, ErrAddonNotFound
	}
	return rec, nil
}

func parseCapabilitiesString(s string) []Capability {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	res := make([]Capability, 0, len(parts))
	for _, p := range parts {
		c := Capability(strings.TrimSpace(p))
		if ValidCapabilities[c] {
			res = append(res, c)
		}
	}
	return res
}

func joinCapabilities(caps []Capability) string {
	strs := make([]string, len(caps))
	for i, c := range caps {
		strs[i] = string(c)
	}
	return strings.Join(strs, ",")
}
