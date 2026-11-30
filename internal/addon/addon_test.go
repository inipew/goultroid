package addon_test

import (
	"context"
	"errors"
	"testing"

	"github.com/inipew/goultroid/internal/addon"
	"github.com/inipew/goultroid/internal/database"
	"github.com/inipew/goultroid/internal/logging"
)

func setupTestDB(t *testing.T) *database.DB {
	t.Helper()
	db, err := database.Open(":memory:")
	if err != nil {
		t.Fatalf("failed to open in-memory db: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Close()
	})
	return db
}

func TestManifest_ParseAndValidate(t *testing.T) {
	// 1. Valid YAML manifest
	validYAML := `
name: sample-addon
version: 1.2.0
min_goultroid: 0.5.0
description: A useful helper addon
author: Pew
commands:
  - helper
  - assist
capabilities:
  - telegram.send
  - media.download
`
	m, err := addon.ParseManifest([]byte(validYAML))
	if err != nil {
		t.Fatalf("ParseManifest failed: %v", err)
	}
	if m.Name != "sample-addon" || m.Version != "1.2.0" || len(m.Commands) != 2 || len(m.Capabilities) != 2 {
		t.Errorf("unexpected parsed manifest: %+v", m)
	}

	// 2. Invalid name (too short or special characters)
	invalidNameYAML := `
name: a!
version: 1.0.0
commands: [test]
`
	if _, err := addon.ParseManifest([]byte(invalidNameYAML)); err == nil {
		t.Fatalf("expected error on invalid name, got nil")
	}

	// 3. Missing commands
	noCmdYAML := `
name: no-cmd
version: 1.0.0
`
	if _, err := addon.ParseManifest([]byte(noCmdYAML)); err == nil {
		t.Fatalf("expected error on missing commands, got nil")
	}

	// 4. Invalid capability
	badCapYAML := `
name: bad-cap
version: 1.0.0
commands: [test]
capabilities:
  - root.takeover
`
	if _, err := addon.ParseManifest([]byte(badCapYAML)); err == nil {
		t.Fatalf("expected error on invalid capability, got nil")
	}
}

func TestManifest_CheckCompatibility(t *testing.T) {
	m := &addon.Manifest{
		Name:         "compat-test",
		Version:      "1.0.0",
		MinGoUltroid: "1.2.0",
	}

	// Compatible
	if err := addon.CheckCompatibility(m, "1.2.0"); err != nil {
		t.Errorf("expected 1.2.0 to be compatible: %v", err)
	}
	if err := addon.CheckCompatibility(m, "v1.3.0"); err != nil {
		t.Errorf("expected v1.3.0 to be compatible: %v", err)
	}
	if err := addon.CheckCompatibility(m, "2.0.0"); err != nil {
		t.Errorf("expected 2.0.0 to be compatible: %v", err)
	}

	// Incompatible
	if err := addon.CheckCompatibility(m, "1.1.9"); err == nil {
		t.Errorf("expected 1.1.9 to be incompatible with min 1.2.0, got nil")
	}
	if err := addon.CheckCompatibility(m, "0.9.0"); err == nil {
		t.Errorf("expected 0.9.0 to be incompatible, got nil")
	}
}

func TestCapabilityGate_Enforcement(t *testing.T) {
	gate := addon.NewCapabilityGate()

	addonName := "downloader-pro"
	gate.Register(addonName, []addon.Capability{
		addon.CapMediaDownload,
		addon.CapStorageWrite,
	})

	// Authorized capabilities
	if !gate.HasCapability(addonName, addon.CapMediaDownload) {
		t.Errorf("expected CapMediaDownload to be authorized")
	}
	if err := gate.Assert(addonName, addon.CapMediaDownload); err != nil {
		t.Errorf("Assert failed for authorized cap: %v", err)
	}

	// Unauthorized capability
	if gate.HasCapability(addonName, addon.CapProcessExecute) {
		t.Errorf("CapProcessExecute should not be authorized")
	}
	if err := gate.Assert(addonName, addon.CapProcessExecute); err == nil {
		t.Errorf("expected error asserting unauthorized capability, got nil")
	}

	// Unregister
	gate.Unregister(addonName)
	if gate.HasCapability(addonName, addon.CapMediaDownload) {
		t.Errorf("expected all capabilities revoked after unregister")
	}
}

func TestManager_Lifecycle(t *testing.T) {
	db := setupTestDB(t)
	repo := addon.NewSQLiteRepository(db)
	gate := addon.NewCapabilityGate()
	mgr := addon.NewManager(repo, gate, "1.5.0", logging.Nop())
	ctx := context.Background()

	manifestContent := `
name: quote-generator
version: 1.0.0
min_goultroid: 1.0.0
description: Generates aesthetic quotes
author: Bob
commands:
  - quote
capabilities:
  - telegram.send
`

	// 1. Install
	m, err := mgr.Install(ctx, []byte(manifestContent), "https://github.com/example/quotes")
	if err != nil {
		t.Fatalf("Install failed: %v", err)
	}
	if m.Name != "quote-generator" {
		t.Errorf("unexpected manifest name: %s", m.Name)
	}

	// Gate should have telegram.send
	if !gate.HasCapability("quote-generator", addon.CapTelegramSend) {
		t.Fatalf("expected capability telegram.send granted in gate")
	}

	// Duplicate install should fail
	if _, err := mgr.Install(ctx, []byte(manifestContent), ""); err == nil {
		t.Fatalf("expected error on duplicate install, got nil")
	}

	// 2. List & Get
	list, err := mgr.List(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("List returned unexpected: len=%d, err=%v", len(list), err)
	}
	rec, err := mgr.Get(ctx, "quote-generator")
	if err != nil || rec == nil || rec.Author != "Bob" {
		t.Fatalf("Get returned unexpected: %+v (err=%v)", rec, err)
	}

	// 3. Disable
	if err := mgr.Disable(ctx, "quote-generator"); err != nil {
		t.Fatalf("Disable failed: %v", err)
	}
	if gate.HasCapability("quote-generator", addon.CapTelegramSend) {
		t.Fatalf("expected capability revoked after disable")
	}
	rec, _ = mgr.Get(ctx, "quote-generator")
	if rec.Status != string(addon.StatusDisabled) {
		t.Errorf("expected disabled status, got %s", rec.Status)
	}

	// 4. Enable
	if err := mgr.Enable(ctx, "quote-generator"); err != nil {
		t.Fatalf("Enable failed: %v", err)
	}
	if !gate.HasCapability("quote-generator", addon.CapTelegramSend) {
		t.Fatalf("expected capability restored after enable")
	}

	// 5. Uninstall
	if err := mgr.Uninstall(ctx, "quote-generator"); err != nil {
		t.Fatalf("Uninstall failed: %v", err)
	}
	if gate.HasCapability("quote-generator", addon.CapTelegramSend) {
		t.Fatalf("expected capability revoked after uninstall")
	}
	rec, _ = mgr.Get(ctx, "quote-generator")
	if rec != nil {
		t.Errorf("expected nil after uninstall, got %+v", rec)
	}
}

func TestManager_ShutdownState(t *testing.T) {
	db := setupTestDB(t)
	repo := addon.NewSQLiteRepository(db)
	gate := addon.NewCapabilityGate()
	mgr := addon.NewManager(repo, gate, "1.5.0", logging.Nop())
	ctx := context.Background()

	if err := mgr.ShutdownRuntimes(); err != nil {
		t.Fatalf("ShutdownRuntimes failed: %v", err)
	}

	// Should reject StartRuntime after shutdown
	if err := mgr.StartRuntime(ctx, "nonexistent", "/bin/sh", ""); err == nil {
		t.Errorf("expected error starting runtime after shutdown, got nil")
	}

	// Should reject authorized runtime calls after shutdown
	if _, err := mgr.CallRuntimeWithCapability(ctx, "nonexistent", addon.CapTelegramRead, "hello", nil); err == nil {
		t.Errorf("expected error calling runtime after shutdown, got nil")
	}
}

func TestManager_RuntimeCallRequiresCapability(t *testing.T) {
	mgr := addon.NewManager(nil, addon.NewCapabilityGate(), "1.5.0", logging.Nop())
	_, err := mgr.CallRuntimeWithCapability(context.Background(), "untrusted", addon.CapProcessExecute, "exec", nil)
	if !errors.Is(err, addon.ErrUnauthorizedCapability) {
		t.Fatalf("CallRuntimeWithCapability() error = %v, want ErrUnauthorizedCapability", err)
	}
}

func TestManifest_EventSubscriptionRequiresTelegramRead(t *testing.T) {
	valid := []byte(`
name: event-addon
version: 1.0.0
events:
  - message.created
  - reaction.updated
capabilities:
  - telegram.read
`)
	manifest, err := addon.ParseManifest(valid)
	if err != nil {
		t.Fatalf("event-only manifest rejected: %v", err)
	}
	if len(manifest.Commands) != 0 || len(manifest.Events) != 2 {
		t.Fatalf("unexpected event manifest: %+v", manifest)
	}

	missingCapability := []byte(`
name: event-denied
version: 1.0.0
events:
  - message.created
`)
	if _, err := addon.ParseManifest(missingCapability); err == nil {
		t.Fatal("event declaration without telegram.read was accepted")
	}

	rawEvent := []byte(`
name: raw-event
version: 1.0.0
events:
  - update.raw
capabilities:
  - telegram.read
  - telegram.raw
`)
	if _, err := addon.ParseManifest(rawEvent); err == nil {
		t.Fatal("raw MTProto event was accepted as canonical addon event")
	}
}

func TestCapabilityGate_PrivilegedRawRequiresExplicitGrant(t *testing.T) {
	gate := addon.NewCapabilityGate()
	gate.Register("raw-addon", []addon.Capability{addon.CapTelegramRead, addon.CapTelegramRaw})

	if !gate.HasCapability("raw-addon", addon.CapTelegramRead) {
		t.Fatal("ordinary declared capability was not granted")
	}
	if gate.HasCapability("raw-addon", addon.CapTelegramRaw) {
		t.Fatal("privileged telegram.raw was auto-granted")
	}
	if err := gate.AllowPrivileged("raw-addon", addon.CapTelegramRaw); err != nil {
		t.Fatalf("AllowPrivileged: %v", err)
	}
	if !gate.HasCapability("raw-addon", addon.CapTelegramRaw) {
		t.Fatal("explicit privileged grant did not become active")
	}

	gate.Unregister("raw-addon")
	if gate.HasCapability("raw-addon", addon.CapTelegramRaw) {
		t.Fatal("disabled/unregistered addon retained active raw capability")
	}
	gate.Register("raw-addon", []addon.Capability{addon.CapTelegramRead, addon.CapTelegramRaw})
	if gate.HasCapability("raw-addon", addon.CapTelegramRaw) {
		t.Fatal("privileged approval survived unregister/re-enable")
	}
	if err := gate.AllowPrivileged("raw-addon", addon.CapTelegramRaw); err != nil {
		t.Fatal(err)
	}
	gate.ClearPrivileged("raw-addon")
	if gate.HasCapability("raw-addon", addon.CapTelegramRaw) {
		t.Fatal("ClearPrivileged did not revoke raw capability")
	}
}

func TestManager_PersistsRuntimeContractAcrossReload(t *testing.T) {
	db := setupTestDB(t)
	repo := addon.NewSQLiteRepository(db)
	gate := addon.NewCapabilityGate()
	mgr := addon.NewManager(repo, gate, "1.5.0", logging.Nop())
	ctx := context.Background()

	raw := []byte(`
name: event-persist
version: 1.0.0
commands: [hello]
events: [message.created]
capabilities: [telegram.read]
`)
	if _, err := mgr.Install(ctx, raw, ""); err != nil {
		t.Fatalf("install: %v", err)
	}

	contract, err := repo.GetContract(ctx, "event-persist")
	if err != nil {
		t.Fatal(err)
	}
	if len(contract.Commands) != 1 || contract.Commands[0] != "hello" ||
		len(contract.Events) != 1 || contract.Events[0] != addon.EventMessageCreated {
		t.Fatalf("persisted contract=%+v", contract)
	}

	reloaded := addon.NewManager(repo, addon.NewCapabilityGate(), "1.5.0", logging.Nop())
	if err := reloaded.LoadInstalled(ctx); err != nil {
		t.Fatal(err)
	}
	if !reloaded.Gate().HasCapability("event-persist", addon.CapTelegramRead) {
		t.Fatal("reloaded manager did not restore declared capability")
	}
}

func TestManifestRejectsUnroutableCommandName(t *testing.T) {
	raw := []byte(`
name: bad-command-addon
version: 1.0.0
commands:
  - "bad command"
`)
	if _, err := addon.ParseManifest(raw); err == nil {
		t.Fatal("manifest accepted command name that Router cannot tokenize")
	}
}
