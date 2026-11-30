package app

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/inipew/goultroid/internal/addon"
	"github.com/inipew/goultroid/internal/assistant"
	assistantdeeplink "github.com/inipew/goultroid/internal/assistant/deeplink"
	groupeventsadmin "github.com/inipew/goultroid/internal/assistant/groupeventsadmin"
	"github.com/inipew/goultroid/internal/assistant/grouprules"
	assistantinteraction "github.com/inipew/goultroid/internal/assistant/interaction"
	"github.com/inipew/goultroid/internal/assistant/pmpermitlog"
	pmrelayadmin "github.com/inipew/goultroid/internal/assistant/pmrelayadmin"
	savedresponseadmin "github.com/inipew/goultroid/internal/assistant/savedresponseadmin"
	savedresponsecallback "github.com/inipew/goultroid/internal/assistant/savedresponsecallback"
	assistantshell "github.com/inipew/goultroid/internal/assistant/shell"
	"github.com/inipew/goultroid/internal/config"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/database"
	"github.com/inipew/goultroid/internal/execution"
	"github.com/inipew/goultroid/internal/idempotency"
	nativeinteraction "github.com/inipew/goultroid/internal/interaction/native"
	interactionsqlite "github.com/inipew/goultroid/internal/interaction/sqlite"
	"github.com/inipew/goultroid/internal/jobs"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/logging/zaplog"
	"github.com/inipew/goultroid/internal/module"
	"github.com/inipew/goultroid/internal/plugin"
	"github.com/inipew/goultroid/internal/resource"
	"github.com/inipew/goultroid/internal/runtime"
	"github.com/inipew/goultroid/internal/scheduler"
	"github.com/inipew/goultroid/internal/services/download"
	"github.com/inipew/goultroid/internal/services/inline"
	mediaSvc "github.com/inipew/goultroid/internal/services/media"
	processSvc "github.com/inipew/goultroid/internal/services/process"
	"github.com/inipew/goultroid/internal/services/ratelimit"
	"github.com/inipew/goultroid/internal/services/savedresponse"
	"github.com/inipew/goultroid/internal/services/storage"
	"github.com/inipew/goultroid/internal/settings"
	"github.com/inipew/goultroid/internal/taskengine"
	"github.com/inipew/goultroid/internal/telegram"
	"go.uber.org/zap"
)

type App struct {
	cfg                       *config.Config
	opLogger                  *zaplog.Adapter
	logger                    *zap.Logger
	db                        *database.DB
	client                    *telegram.Client
	plugins                   *plugin.Manager
	router                    *core.Router
	sched                     *scheduler.Engine
	eventBus                  *core.EventBus
	assistant                 assistant.Client
	limiter                   *ratelimit.Limiter
	interLimiter              *ratelimit.Limiter
	addonMgr                  *addon.Manager
	inlineEngine              *inline.Engine
	settingsService           *settings.Service
	settingsLive              *settings.LiveBinder
	savedResponseBindings     *savedresponse.BindingService
	deepLinks                 *assistantdeeplink.Router
	savedResponseDeepLinks    *assistantdeeplink.SavedResponseProvider
	savedDeepLinkRegistration *assistantdeeplink.Registration
	savedResponseCallbacks    *savedresponsecallback.Feature
	savedResponseAdmin        *savedresponseadmin.Feature
	pmRelayAdmin              *pmrelayadmin.Feature
	media                     *mediaSvc.Service
	storage                   storage.Storage
	downloadRegistry          *download.Registry
	processRunner             *processSvc.OSRunner
	startTime                 time.Time

	jobs            *jobs.Manager
	taskEngine      *taskengine.Engine
	persistencePump *jobs.PersistencePump
	resources       *resource.Manager
	idemp           *idempotency.Manager
	runtime         *runtime.Runtime
	supervisor      *runtime.Supervisor

	appCancel       context.CancelFunc
	transportCancel context.CancelFunc
	transportDone   <-chan struct{}

	lifecycleMu    sync.Mutex
	lifecycleState atomic.Uint32
	shutdownDone   chan struct{}
	shutdownErr    error
}

func New(cfg *config.Config) (_ *App, retErr error) {
	if cfg == nil {
		return nil, fmt.Errorf("config cannot be nil")
	}
	opLogger, logger, logLevel := initAppLogger(cfg)
	var coreDeps *coreDependencies
	defer func() {
		if retErr == nil {
			return
		}
		cleanupCore(coreDeps, logger)
		if err := syncAppLogger(opLogger, nil); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("sync logger after construction failure: %w", err))
		}
	}()

	var err error
	coreDeps, err = buildCore(cfg, logger)
	if err != nil {
		return nil, err
	}
	tgRuntime, err := buildTelegramRuntime(cfg, coreDeps, logger)
	if err != nil {
		return nil, err
	}
	domServices, err := buildDomainServices(cfg, coreDeps, tgRuntime, logger)
	if err != nil {
		return nil, err
	}

	delayedActions := newDelayedActionScheduler(coreDeps.taskEngine)
	tgRuntime.dispatcher.Executor().SetDelayedActions(delayedActions)

	pluginManager := plugin.NewManager(coreDeps.router)
	interactionStore := interactionsqlite.NewStore(coreDeps.db.DB)
	if err := pluginManager.InteractionRuntime().SetDurableStore(interactionStore); err != nil {
		return nil, fmt.Errorf("configure durable interactions: %w", err)
	}
	pluginManager.SetCleanupExecutor(coreDeps.cleanupExecutor)
	pluginManager.SetPanicReporter(safeCorePanicReporter{logger: opLogger.Named("plugin.panic")})
	coreDeps.eventBus.SetTasks(coreDeps.taskEngine)
	pluginManager.SetHookRegistrar(tgRuntime.dispatcher)
	pluginManager.SetInlineRegistry(coreDeps.inlineEngine.Registry())
	coreDeps.inlineEngine.SetFeatureCatalog(pluginManager.FeatureCatalog())
	coreDeps.inlineEngine.SetInteractionRuntime(pluginManager.InteractionRuntime())
	if coreDeps.resourceManager != nil {
		pluginManager.SetResourceManager(coreDeps.resourceManager)
	}
	if coreDeps.auditService != nil {
		pluginManager.SetAuditor(coreDeps.auditService)
	}
	if coreDeps.storageManager != nil {
		pluginManager.SetStorageManager(coreDeps.storageManager)
	}
	pluginManager.SetPlatformServices(
		coreDeps.capGate,
		coreDeps.netService,
		coreDeps.procManager,
		coreDeps.fsManager,
		coreDeps.secretManager,
		coreDeps.jobsManager,
	)
	pluginManager.SetTaskClient(coreDeps.taskEngine)
	nativeInteractions, err := nativeinteraction.New(
		pluginManager.FeatureCatalog(),
		pluginManager.InteractionRuntime(),
		pluginManager.ActionDispatcher(),
		coreDeps.taskEngine,
		tgRuntime.client.PresentationService,
		coreDeps.perms,
	)
	if err != nil {
		return nil, fmt.Errorf("build native interaction adapter: %w", err)
	}
	// The native group UI borrows the Assistant's live authoritative role
	// verifier, including its shared RPC execution path and bounded cache.
	// When Assistant is absent or stopped, mutations fail closed.
	nativeInteractions.SetGroupRoleProvider(func() core.GroupRoleResolver {
		if provider, ok := tgRuntime.assistant.(interface {
			GroupRoleResolver() core.GroupRoleResolver
		}); ok {
			return provider.GroupRoleResolver()
		}
		return nil
	})
	tgRuntime.dispatcher.SetNativeInteractions(nativeInteractions)
	pluginManager.SetNativeInteractions(nativeInteractions)
	if domServices.schedEngine != nil {
		pluginManager.SetSchedulerCleaner(domServices.schedEngine)
	}
	if domServices.addonManager != nil {
		domServices.addonManager.SetProcessManager(coreDeps.procManager)
		domServices.addonManager.SetRuntimeBoundary(coreDeps.eventBus, coreDeps.taskEngine)
		domServices.addonManager.SetCommandRouter(coreDeps.router)
	}
	if tgRuntime.assistant != nil {
		if aware, ok := tgRuntime.assistant.(interface {
			SetDelayedActions(core.DelayedActionScheduler)
		}); ok {
			aware.SetDelayedActions(delayedActions)
		}
		tgRuntime.assistant.SetCoreRouter(coreDeps.router)
		tgRuntime.assistant.SetSettingsService(domServices.settingsService)
		tgRuntime.assistant.SetGroupStateStore(domServices.groupState)
		tgRuntime.assistant.SetMetricsCollector(coreDeps.metrics)
		tgRuntime.assistant.SetInlineEngine(coreDeps.inlineEngine)
		tgRuntime.assistant.SetTasks(coreDeps.taskEngine)
		tgRuntime.assistant.SetRelayIngress(domServices.pmrelayService)
		tgRuntime.assistant.SetAudienceRegistry(domServices.pmrelayService)
		tgRuntime.assistant.SetBroadcastService(domServices.broadcastService)
		tgRuntime.assistant.SetGroupEventService(domServices.groupEvents)
	}

	if err := migrateBuiltinFeatures(context.Background(), coreDeps.db); err != nil {
		return nil, err
	}
	if domServices.groupEvents != nil {
		if err := domServices.groupEvents.Load(context.Background()); err != nil {
			return nil, fmt.Errorf("load Assistant group event state: %w", err)
		}
	}
	savedResponseBindings := savedresponse.NewBindingService(
		savedresponse.NewSQLiteSurfaceBindingRepository(coreDeps.db),
		pluginManager.SavedResponseRegistry(),
	)
	savedResponseBindings.SetAliasGuard(func(surface savedresponse.Surface, alias string) error {
		switch surface {
		case savedresponse.SurfaceAssistantCommand:
			if alias == "start" {
				return fmt.Errorf("%w: /start is owned by the Assistant shell", savedresponse.ErrBindingReserved)
			}
			if _, ok := coreDeps.router.FindForSurface(alias, execution.SourceAssistant); ok {
				return fmt.Errorf("%w: assistant command %q", savedresponse.ErrBindingReserved, alias)
			}
		case savedresponse.SurfaceInline:
			if registry := coreDeps.inlineEngine.Registry(); registry != nil {
				if _, ok := registry.ResolveOwnedExplicit(alias); ok {
					return fmt.Errorf("%w: inline pattern %q", savedresponse.ErrBindingReserved, alias)
				}
			}
		}
		return nil
	})
	pluginManager.SetRegistrationValidator(func(ctx context.Context) error {
		if err := savedResponseBindings.ValidateEnabledCollisions(ctx); err != nil {
			return err
		}
		if refresher, ok := tgRuntime.assistant.(interface {
			RefreshInteractionBindings() error
		}); ok {
			if err := refresher.RefreshInteractionBindings(); err != nil {
				return fmt.Errorf("refresh Assistant interaction bindings: %w", err)
			}
		}
		return nil
	})

	// Register Assistant group-event controls only after the SavedResponse
	// collision validator is installed so /welcome and /goodbye share the same
	// canonical namespace guarantees as every other Assistant feature.
	groupEventsAdmin := groupeventsadmin.New(domServices.groupEvents)
	if err := pluginManager.RegisterWithContext(context.Background(), groupEventsAdmin); err != nil {
		return nil, fmt.Errorf("register Assistant group events feature: %w", err)
	}

	// Register PM Relay controls only after the SavedResponse collision validator
	// is installed so /relay and /who participate in the same staged canonical
	// namespace validation as every later feature registration.
	pmRelayAdmin := pmrelayadmin.New(domServices.pmrelayService)
	if err := pluginManager.RegisterWithContext(context.Background(), pmRelayAdmin); err != nil {
		return nil, fmt.Errorf("register PM relay admin feature: %w", err)
	}

	savedResponseAdmin := savedresponseadmin.New(savedResponseBindings)
	if err := pluginManager.RegisterWithContext(context.Background(), savedResponseAdmin); err != nil {
		return nil, fmt.Errorf("register saved-response admin feature: %w", err)
	}
	savedResponseService := savedresponse.NewService(domServices.storage, coreDeps.db)
	if coreDeps.fsManager != nil {
		savedResponseService.SetFiles(coreDeps.fsManager.ForOwner("assistant-savedresponse"))
	}
	savedResponseDelivery := savedresponse.NewResponseDelivery(savedResponseService)
	deepLinks := assistantdeeplink.NewRouter(assistantdeeplink.NewSQLiteRepository(coreDeps.db))
	savedResponseDeepLinks := assistantdeeplink.NewSavedResponseProvider(savedResponseBindings, savedResponseDelivery)
	savedDeepLinkRegistration, err := deepLinks.Register(assistantdeeplink.SavedResponseKind, savedResponseDeepLinks)
	if err != nil {
		return nil, fmt.Errorf("register saved-response deep-link provider: %w", err)
	}
	savedResponseCallbacks := savedresponsecallback.New(savedResponseBindings, savedResponseDelivery)
	if err := pluginManager.RegisterWithContext(context.Background(), savedResponseCallbacks); err != nil {
		return nil, fmt.Errorf("register saved-response callback feature: %w", err)
	}
	var pmPeerResolver core.PeerResolver
	if tgRuntime != nil && tgRuntime.dispatcher != nil {
		pmPeerResolver = tgRuntime.dispatcher.Resolver()
	}
	pmPermitLogFeature := pmpermitlog.New(domServices.pmpermitService, domServices.userlogService, coreDeps.perms.OwnerID, pmPeerResolver)
	if tgRuntime != nil && tgRuntime.assistant != nil {
		if aware, ok := tgRuntime.assistant.(interface{ PeerResolver() core.PeerResolver }); ok {
			pmPermitLogFeature.SetAssistantResolver(aware.PeerResolver)
		}
	}
	if err := pluginManager.RegisterWithContext(context.Background(), pmPermitLogFeature); err != nil {
		return nil, fmt.Errorf("register PMPermit group log feature: %w", err)
	}
	if domServices.userlogService != nil {
		domServices.userlogService.SetPMPermitInteractiveDeliverer(pmPermitLogFeature.DeliverActivity)
	}
	if coreDeps.inlineEngine != nil {
		coreDeps.inlineEngine.SetDynamicSource(savedresponse.NewInlineSource(savedResponseBindings, savedResponseService))
	}
	if tgRuntime.assistant != nil {
		if aware, ok := tgRuntime.assistant.(interface {
			SetSavedResponseBindings(*savedresponse.BindingService, *savedresponse.ResponseDelivery)
		}); ok {
			aware.SetSavedResponseBindings(savedResponseBindings, savedResponseDelivery)
		}
		tgRuntime.assistant.SetDeepLinkRouter(deepLinks)
	}
	if _, err := reconcileBuiltinPersistentMedia(context.Background(), coreDeps.db, domServices.storage); err != nil {
		return nil, err
	}

	featureRuntime := &module.Runtime{
		OwnerID:   coreDeps.perms.OwnerID,
		Logger:    zaplog.Wrap(domServices.logger),
		StartTime: domServices.startTime,
		CoreRuntime: module.CoreRuntime{
			DB:          coreDeps.db,
			Permissions: coreDeps.perms,
			Plugins:     pluginManager,
			Router:      coreDeps.router,
			EventBus:    coreDeps.eventBus,
			Metrics:     coreDeps.metrics,
		},
		TelegramRuntime: newModuleTelegramRuntime(tgRuntime.dispatcher),
		ServiceRuntime: module.ServiceRuntime{
			Storage:          domServices.storage,
			DownloadRegistry: domServices.downloadRegistry,
			MediaService:     domServices.mediaService,
			PMPermitService:  domServices.pmpermitService,
			BroadcastService: domServices.broadcastService,
			UserlogService:   domServices.userlogService,
			AddonManager:     domServices.addonManager,
			SettingsService:  domServices.settingsService,
			SchedEngine:      domServices.schedEngine,
		},
		PlatformRuntime: module.PlatformRuntime{
			Gate:       coreDeps.capGate,
			Network:    coreDeps.netService,
			Process:    coreDeps.procManager,
			Files:      coreDeps.fsManager,
			Secrets:    coreDeps.secretManager,
			Audit:      coreDeps.auditService,
			Resources:  coreDeps.resourceManager,
			Jobs:       coreDeps.jobsManager,
			TaskEngine: coreDeps.taskEngine,
		},
	}
	if err := registerBuiltinModules(context.Background(), featureRuntime); err != nil {
		return nil, err
	}
	wireSelfInlineRenderers(pluginManager, tgRuntime.client, tgRuntime.assistant, coreDeps.capGate)

	blacklistPlugin, ok := pluginManager.Find("blacklist")
	if !ok {
		return nil, fmt.Errorf("P7-I blacklist plugin is not registered")
	}
	blacklistRules, ok := blacklistPlugin.(grouprules.Source)
	if !ok {
		return nil, fmt.Errorf("P7-I blacklist plugin does not expose canonical group rules")
	}
	filterPlugin, ok := pluginManager.Find("filters")
	if !ok {
		return nil, fmt.Errorf("P7-I filters plugin is not registered")
	}
	filterRules, ok := filterPlugin.(grouprules.Source)
	if !ok {
		return nil, fmt.Errorf("P7-I filters plugin does not expose canonical group rules")
	}
	groupRules := grouprules.New(blacklistRules, filterRules)
	groupRules.SetEnabledChecker(pluginManager.IsEnabled)
	if tgRuntime.assistant != nil {
		if aware, ok := tgRuntime.assistant.(interface {
			SetGroupRuleService(*grouprules.Service)
		}); ok {
			aware.SetGroupRuleService(groupRules)
		}
	}

	settingsLive, err := buildLiveSettingsBinder(coreDeps, domServices, pluginManager, logLevel)
	if err != nil {
		return nil, fmt.Errorf("build live settings binder: %w", err)
	}
	assistantShell := assistantshell.NewFeature()
	assistantShell.SetInlineCatalog(pluginManager.FeatureCatalog())
	assistantShell.SetHelpCommandProvider(func() []core.Command {
		return coreDeps.router.CommandsForSurface(execution.SourceUserbot)
	})
	assistantShell.SetSettingsService(domServices.settingsService)
	assistantShell.SetStartTime(domServices.startTime)
	if err := pluginManager.RegisterWithContext(context.Background(), assistantShell); err != nil {
		return nil, fmt.Errorf("register assistant shell feature: %w", err)
	}
	if err := pluginManager.InteractionRuntime().RestoreDurable(context.Background()); err != nil {
		return nil, fmt.Errorf("restore durable interactions: %w", err)
	}
	if err := savedResponseBindings.ValidateEnabledCollisions(context.Background()); err != nil {
		return nil, fmt.Errorf("validate saved-response surface collisions: %w", err)
	}
	if tgRuntime.assistant != nil {
		drivers := make([]assistantinteraction.FeatureDriver, 0)
		for _, registered := range pluginManager.Plugins() {
			if driver, ok := registered.(assistantinteraction.FeatureDriver); ok {
				drivers = append(drivers, driver)
			}
		}
		tgRuntime.assistant.SetInteractionDrivers(drivers)
		tgRuntime.assistant.SetInteractionFoundation(pluginManager.FeatureCatalog(), pluginManager.InteractionRuntime(), pluginManager.ActionDispatcher())
	}

	rt := runtime.New(runtime.WithLogger(opLogger.Named("runtime")))
	resources := []resourceComponent{
		{
			name: "database",
			stop: coreDeps.db.Close,
			health: func(ctx context.Context) runtime.ComponentHealth {
				if err := coreDeps.db.PingContext(ctx); err != nil {
					return runtime.ComponentHealth{
						Status:  runtime.HealthUnhealthy,
						Details: "ping-failed",
						Error:   err,
					}
				}
				return runtime.ComponentHealth{Status: runtime.HealthHealthy}
			},
		},
		{name: "idempotency", dependencies: []string{"database"}, start: coreDeps.idempManager.Start, stopContext: coreDeps.idempManager.Stop},
		{name: "command-rate-limiter", dependencies: []string{"database"}, start: coreDeps.cmdLimiter.Start, stop: coreDeps.cmdLimiter.Close},
		{name: "interaction-rate-limiter", dependencies: []string{"database"}, start: coreDeps.interLimiter.Start, stop: coreDeps.interLimiter.Close},
		{name: "addon-runtimes", dependencies: []string{"database", "eventbus", "taskengine"}, stop: domServices.addonManager.ShutdownRuntimes},
	}
	for _, resource := range resources {
		if err := rt.Register(resource); err != nil {
			return nil, fmt.Errorf("register %s component: %w", resource.name, err)
		}
	}
	if err := rt.Register(dependencyComponent{Component: coreDeps.eventBus, dependencies: []string{"database", "taskengine"}}); err != nil {
		return nil, fmt.Errorf("register eventbus component: %w", err)
	}
	if coreDeps.persistencePump != nil {
		if err := rt.Register(coreDeps.persistencePump); err != nil {
			return nil, fmt.Errorf("register persistence-pump component: %w", err)
		}
	}
	if coreDeps.taskEngine != nil {
		if err := rt.Register(dependencyComponent{Component: coreDeps.taskEngine, dependencies: []string{"persistence-pump"}}); err != nil {
			return nil, fmt.Errorf("register taskengine component: %w", err)
		}
	}
	if err := rt.Register(delayedActions); err != nil {
		return nil, fmt.Errorf("register delayed-actions component: %w", err)
	}
	if err := rt.Register(dependencyComponent{Component: coreDeps.jobsManager, dependencies: []string{"taskengine", "eventbus"}}); err != nil {
		return nil, fmt.Errorf("register jobs component: %w", err)
	}
	if err := rt.Register(domServices.schedEngine); err != nil {
		return nil, fmt.Errorf("register scheduler component: %w", err)
	}
	if coreDeps.inlineEngine != nil && coreDeps.inlineEngine.Cache() != nil {
		if err := rt.Register(coreDeps.inlineEngine.Cache()); err != nil {
			return nil, fmt.Errorf("register inline_cache component: %w", err)
		}
	}
	if domServices.settingsService != nil {
		if err := rt.Register(domServices.settingsService); err != nil {
			return nil, fmt.Errorf("register settings component: %w", err)
		}
	}
	if settingsLive != nil {
		if err := rt.Register(settingsLive); err != nil {
			return nil, fmt.Errorf("register live settings component: %w", err)
		}
	}
	if err := rt.Register(dependencyComponent{Component: tgRuntime.dispatcher, dependencies: []string{"eventbus", "taskengine", "settings-live"}}); err != nil {
		return nil, fmt.Errorf("register dispatcher component: %w", err)
	}
	if tgRuntime.assistant != nil {
		if err := rt.Register(tgRuntime.assistant); err != nil {
			return nil, fmt.Errorf("register assistant component: %w", err)
		}
	}
	supervisor := runtime.NewSupervisor(
		runtime.WithSupervisorName("lifecycle-supervisor"),
		runtime.WithSupervisorLogger(opLogger.Named("supervisor")),
	)
	if tgRuntime.client != nil {
		if err := supervisor.Register(runtime.WorkerSpec{
			Name:    "telegram-dialogs-warmup",
			Restart: runtime.NeverRestart,
			Run: func(ctx context.Context) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-tgRuntime.client.Ready():
					return tgRuntime.client.PreloadDialogs(ctx)
				}
			},
		}); err != nil {
			return nil, fmt.Errorf("register Telegram dialog warmup worker: %w", err)
		}
	}
	if tgRuntime.client != nil {
		if err := supervisor.Register(runtime.WorkerSpec{
			Name:    "telegram-restart-notification",
			Restart: runtime.NeverRestart,
			Run: func(ctx context.Context) error {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-tgRuntime.client.Ready():
					return tgRuntime.client.NotifyRestartState(ctx)
				}
			},
		}); err != nil {
			return nil, fmt.Errorf("register Telegram restart notification worker: %w", err)
		}
	}
	if err := rt.Register(supervisor); err != nil {
		return nil, fmt.Errorf("register supervisor component: %w", err)
	}

	if err := rt.Register(dependencyComponent{Component: pluginManager, dependencies: []string{"database", "dispatcher", "jobs", "addon-runtimes"}}); err != nil {
		return nil, fmt.Errorf("register plugins component: %w", err)
	}

	app := &App{
		cfg:                       cfg,
		opLogger:                  opLogger,
		logger:                    logger,
		db:                        coreDeps.db,
		client:                    tgRuntime.client,
		plugins:                   pluginManager,
		router:                    coreDeps.router,
		sched:                     domServices.schedEngine,
		eventBus:                  coreDeps.eventBus,
		assistant:                 tgRuntime.assistant,
		limiter:                   coreDeps.cmdLimiter,
		interLimiter:              coreDeps.interLimiter,
		addonMgr:                  domServices.addonManager,
		inlineEngine:              coreDeps.inlineEngine,
		settingsService:           domServices.settingsService,
		settingsLive:              settingsLive,
		savedResponseBindings:     savedResponseBindings,
		deepLinks:                 deepLinks,
		savedResponseDeepLinks:    savedResponseDeepLinks,
		savedDeepLinkRegistration: savedDeepLinkRegistration,
		savedResponseCallbacks:    savedResponseCallbacks,
		savedResponseAdmin:        savedResponseAdmin,
		pmRelayAdmin:              pmRelayAdmin,
		media:                     domServices.mediaService,
		storage:                   domServices.storage,
		downloadRegistry:          domServices.downloadRegistry,
		processRunner:             domServices.processRunner,
		startTime:                 domServices.startTime,
		jobs:                      coreDeps.jobsManager,
		taskEngine:                coreDeps.taskEngine,
		persistencePump:           coreDeps.persistencePump,
		resources:                 coreDeps.resourceManager,
		idemp:                     coreDeps.idempManager,
		runtime:                   rt,
		supervisor:                supervisor,
		shutdownDone:              make(chan struct{}),
	}
	app.wireSysinfoDiagnostics()
	return app, nil
}

func (a *App) Run(ctx context.Context) error { return a.runLifecycle(ctx) }

type lifecycleState uint32

const (
	lifecycleNew lifecycleState = iota
	lifecycleStarting
	lifecycleRunning
	lifecycleQuiescing
	lifecycleStopping
	lifecycleStopped
	lifecycleFailed
)

func (a *App) state() lifecycleState { return lifecycleState(a.lifecycleState.Load()) }

func (a *App) beginStart() error {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	if s := lifecycleState(a.lifecycleState.Load()); s != lifecycleNew {
		return fmt.Errorf("application cannot start from state %d", s)
	}
	a.lifecycleState.Store(uint32(lifecycleStarting))
	return nil
}

func (a *App) markRunning() {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	if lifecycleState(a.lifecycleState.Load()) == lifecycleStarting {
		a.lifecycleState.Store(uint32(lifecycleRunning))
	}
}

func (a *App) beginQuiesce() bool {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	s := lifecycleState(a.lifecycleState.Load())
	if s == lifecycleStopped || s == lifecycleStopping || s == lifecycleQuiescing {
		return false
	}
	a.lifecycleState.Store(uint32(lifecycleQuiescing))
	return true
}

func (a *App) markStopping() {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	a.lifecycleState.Store(uint32(lifecycleStopping))
}

func (a *App) markStopped(err error) {
	a.lifecycleMu.Lock()
	defer a.lifecycleMu.Unlock()
	a.shutdownErr = err
	a.lifecycleState.Store(uint32(lifecycleStopped))
	select {
	case <-a.shutdownDone:
	default:
		close(a.shutdownDone)
	}
}

func (a *App) LifecycleState() string {
	switch a.state() {
	case lifecycleNew:
		return "new"
	case lifecycleStarting:
		return "starting"
	case lifecycleRunning:
		return "running"
	case lifecycleQuiescing:
		return "quiescing"
	case lifecycleStopping:
		return "stopping"
	case lifecycleStopped:
		return "stopped"
	case lifecycleFailed:
		return "failed"
	default:
		return "unknown"
	}
}

// Supervisor returns the application lifecycle supervisor.
func (a *App) Supervisor() *runtime.Supervisor {
	return a.supervisor
}

// DBMetrics returns the active database metrics collector.
func (a *App) DBMetrics() database.DBMetrics {
	if a != nil && a.db != nil {
		return a.db.Metrics()
	}
	return database.NoopDBMetrics{}
}

// RPCMetrics returns the active Telegram RPC metrics collector.
func (a *App) RPCMetrics() telegram.RPCMetrics {
	if a != nil && a.client != nil && a.client.Executor() != nil {
		return a.client.Executor().Metrics()
	}
	return telegram.NoopRPCMetrics{}
}

type safeCorePanicReporter struct {
	logger logging.Logger
}

func (r safeCorePanicReporter) ReportPanic(report core.PanicReport) {
	if r.logger == nil {
		return
	}
	r.logger.Error("recovered panic",
		logging.Component("plugin"),
		logging.Operation("panic_recovery"),
		logging.Event("panic_recovered"),
		logging.String("owner", report.Owner),
		logging.String("target_component", report.Component),
		logging.Panic(report.Value, report.Stack),
		logging.Time("at", report.At),
	)
}
