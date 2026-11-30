# GoUltroid Logging Overhaul — L8 Final Boundary & Runtime Integration Audit

- **Branch:** `test-next`
- **Audited HEAD / Baseline:** `ce176fd0327bca397e6f07fe4ccdfd6ffbd8b181`
- **Go Toolchain:** `go version go1.27.4-X:nodwarf5 linux/amd64`
- **Mode:** Read-only audit (zero production, test, or architecture-test edits)

---

## 1. Executive Summary

The L0–L7 logging migration has eliminated `go.uber.org/zap` and `internal/logging/zaplog` from all production packages outside the logging adapter (`internal/logging/zaplog`) and the composition root (`internal/app`). Correlation ID propagation is consistent across Userbot, Assistant, Scheduler, Jobs, TaskEngine, RPCExecutor, UserLog, domain services, and plugins, with no synthetic correlation ID fabrication in downstream services and no unredacted sink/leak patterns (`SugaredLogger`, `ByteString`, `zap.Any`, `logging.Any`, or raw `err.Error()` strings) found in non-test code.

However, **10 of the 13** direct `*zap.Logger` call sites in `internal/app/` pass `zap.Error(err)` directly to Zap, bypassing `logging.RedactError`. The highest-risk instance is `internal/app/lifecycle.go:87` (`a.logger.Error("telegram transport exited", zap.Error(transportErr))`), where `gotd` transport errors may carry URL, proxy, or session details. Additionally, `internal/architecture` boundary tests currently enforce Zap isolation for `internal/module`, `plugins/*`, and `internal/services/*`, leaving core, transport, execution, and platform packages verified by `go list` inspection rather than dedicated architecture tests.

**Decision Gate Recommendation:** Approve **L8-R1** as a minimal, targeted corrective pass to route those 10 operational/cleanup/wiring error logs in `internal/app/` through `zaplog.Wrap(logger)` (preserving `opLogger`, `initAppLogger`, and `syncAppLogger` on Zap as lifecycle owner) and optionally expand `internal/architecture` boundary assertions to cover the remaining production packages.

---

## 2. L8-A: Zap / `zaplog` Import Inventory & Architecture Boundary Matrix

### 2.1 Production Imports (`Imports`)

Verified via `go list -json ./...`: only **2 production packages** in the repository import `go.uber.org/zap`, `go.uber.org/zap/zapcore`, or `github.com/inipew/goultroid/internal/logging/zaplog`:

| Package | Imported Logging / Zap Packages | Role |
|---|---|---|
| `github.com/inipew/goultroid/internal/app` | `internal/logging/zaplog`, `go.uber.org/zap`, `go.uber.org/zap/zapcore` | Composition root & Zap lifecycle owner |
| `github.com/inipew/goultroid/internal/logging/zaplog` | `go.uber.org/zap`, `go.uber.org/zap/zapcore` | Redacting `logging.Logger` adapter |

### 2.2 Test-Only Imports (`TestImports` / `XTestImports`)

**18 packages** import Zap (`go.uber.org/zap`, `go.uber.org/zap/zaptest/observer`) or `internal/logging/zaplog` strictly for test instrumentation:

`internal/app`, `internal/assistant/client`, `internal/core`, `internal/jobs`, `internal/logging/zaplog`, `internal/platform/audit`, `internal/platform/process`, `internal/platform/secret`, `internal/scheduler`, `internal/services/inline`, `internal/services/userlog`, `internal/telegram`, `internal/voice`, `plugins/admin`, `plugins/afk`, `plugins/downloader`, `plugins/myxl`, `plugins/settings`.

### 2.3 Architecture Test Boundary Coverage

`go test -race -count=1 ./internal/architecture` passed (`ok github.com/inipew/goultroid/internal/architecture 11.743s`).

| Scope | `go list` Prod Zap Imports | Dedicated `internal/architecture` Test |
|---|---|---|
| `internal/module/...` | 0 | `TestPluginAndModuleLoggingBoundaries` (`internal/architecture/logging_boundary_test.go`) |
| `plugins/...` | 0 | `TestPluginAndModuleLoggingBoundaries` (`internal/architecture/logging_boundary_test.go`) |
| `internal/services/...` | 0 | `TestServicesLoggingBoundaries` (`internal/architecture/logging_boundary_test.go`) |
| `internal/core`, `internal/telegram`, `internal/assistant/...`, `internal/taskengine`, `internal/jobs`, `internal/scheduler`, `internal/addon`, `internal/platform/...`, `internal/voice`, `internal/runtime`, `cmd/goultroid` | 0 | None yet (verified by `go list` only) |

---

## 3. L8-B & L8-C: `internal/app` Composition Root & 13 Direct `*zap.Logger` Call Sites

### 3.1 Composition Root Assessment

In `App.New(cfg)` (`internal/app/app.go:97-111`), `initAppLogger(cfg)` constructs `opLogger, logger, logLevel` (`*zaplog.Adapter`, `*zap.Logger`, `zap.AtomicLevel`), injects `logger` into `buildCore`, `buildTelegramRuntime`, and `buildDomainServices`, and ensures `syncAppLogger(opLogger, nil)` is called on construction failure or shutdown. `safeCorePanicReporter` (`internal/app/app.go:664-678`) already routes panic reporting through `logging.Logger` (`logging.Panic`).

### 3.2 Classification of the 13 Direct `*zap.Logger` Call Sites

| # | Location | Call | Classification | Redaction Risk |
|---|---|---|---|---|
| 1 | `internal/app/lifecycle.go:44` | `a.logger.Info("starting GoUltroid...")` | Lifecycle banner | None |
| 2 | `internal/app/lifecycle.go:87` | `a.logger.Error("telegram transport exited", zap.Error(transportErr))` | Operational error (`zap.Error`) | **High** — `gotd` transport errors may contain URL, proxy, or session details |
| 3 | `internal/app/dependencies.go:119` | `logger.Warn("cleanup: failed to close ...", zap.Error(err))` (`cmdLimiter`) | Cleanup error (`zap.Error`) | **Medium** — unredacted error string |
| 4 | `internal/app/dependencies.go:124` | `logger.Warn("cleanup: failed to close ...", zap.Error(err))` (`interLimiter`) | Cleanup error (`zap.Error`) | **Medium** — unredacted error string |
| 5 | `internal/app/dependencies.go:129` | `logger.Warn("cleanup: failed to close ...", zap.Error(err))` (`eventBus`) | Cleanup error (`zap.Error`) | **Medium** — unredacted error string |
| 6 | `internal/app/dependencies.go:134` | `logger.Warn("cleanup: failed to close ...", zap.Error(err))` (`db`) | Cleanup error (`zap.Error`) | **Medium** — DB error may include path/DSN context |
| 7 | `internal/app/wiring_core.go:50` | `logger.Warn("failed to load sudo users from db", zap.Error(err))` | Wiring error (`zap.Error`) | **Medium** — unredacted error string |
| 8 | `internal/app/wiring_core.go:55` | `logger.Info("loaded dynamic sudo users", zap.Int("count", len(dbSudos)))` | Startup diagnostic (`zap.Int`) | None |
| 9 | `internal/app/wiring_core.go:123` | `logger.Warn("failed to create filesystem manager, using fallback", zap.Error(err))` | Wiring error (`zap.Error`) | **Medium** — may include filesystem paths |
| 10 | `internal/app/wiring_core.go:138` | `logger.Warn("failed to initialize plugin storage schema", zap.Error(err))` | Wiring error (`zap.Error`) | **Medium** — unredacted error string |
| 11 | `internal/app/wiring_services.go:98` | `logger.Warn("failed to initialize persistent file storage, falling back to memory", zap.Error(err))` | Wiring error (`zap.Error`) | **Medium** — unredacted error string |
| 12 | `internal/app/wiring_services.go:162` | `logger.Warn("failed to load installed addons", zap.Error(err))` | Wiring error (`zap.Error`) | **Medium** — unredacted error string |
| 13 | `internal/app/wiring_telegram.go:70` | `logger.Info("assistant: configuring datacenter", zap.Int("dc", dc))` | Startup diagnostic (`zap.Int`) | None |

---

## 4. L8-D: End-to-End Correlation ID Continuity Matrix

`NewCorrelationID` and `WithCorrelationID` are invoked only at root ingress and operation boundaries, and helper `internal/core/correlation.go:10,15`:

| Boundary / Subsystem | Correlation ID Origin / Behavior | Observed Call Sites |
|---|---|---|
| Telegram Userbot Ingress | Creates opaque correlation ID at dispatch ingress and preserves into `core.Context` / `TaskEngine` | `internal/telegram/dispatcher_dispatch.go:430,432,518` |
| Assistant Command Router | Creates/preserves correlation ID at command routing boundaries | `internal/assistant/command/router.go:317,319,354,446,643,644` |
| Scheduler & Periodic Timers | Creates correlation ID per scheduled/periodic execution | `internal/scheduler/engine.go:185,188,221,352,469`, `internal/scheduler/periodic_timer.go:671` |
| Jobs Recovery & Retry | Creates correlation ID for recovery and retry operations | `internal/jobs/manager_recovery.go:118`, `internal/jobs/manager_retry.go:374` |
| Core Middleware | Attaches correlation ID if absent at core middleware boundary | `internal/core/middleware.go:73,76` |
| Downstream (`TaskEngine`, `RPCExecutor`, `UserLog`, Services, Plugins) | Preserves caller `context.Context` correlation ID; does not fabricate synthetic CIDs when absent | Verified via `rg` across `internal/` and `plugins/` |

---

## 5. L8-E: Redaction & Leak-Vector Audit

A repository-wide search across non-test code in `internal/` and `plugins/` (excluding `internal/logging/zaplog`) for `SugaredLogger`, `ByteString`, `zap.Any(`, `logging.Any(`, and `logging.String(<key>, err.Error())` found **zero leak patterns**.

The only remaining unredacted operational error path in production code is the set of 10 `zap.Error(err)` calls in `internal/app/` documented in Section 3.2.

---

## 6. L8-F: Logging Benchmarks & Hot-Path Overhead Assessment

Executed `go test -bench=. -benchmem ./internal/logging/...` on `AMD Ryzen 7 5700U with Radeon Graphics` (`linux/amd64`, `go1.27.4-X:nodwarf5`):

| Benchmark | Iterations | `ns/op` | `B/op` | `allocs/op` |
|---|---|---|---|---|
| `BenchmarkRedactString_Plain-16` | 336,603 | 3,771 | 497 | 10 |
| `BenchmarkRedactString_WithURLAndSecrets-16` | 130,695 | 8,239 | 1,318 | 19 |
| `BenchmarkRedactField_Primitives-16` | 977,794 | 1,222 | 160 | 10 |
| `BenchmarkRedactField_Error-16` | 788,734 | 1,605 | 217 | 10 |
| `BenchmarkAdapter_DisabledDebug-16` | 880,470 | 1,495 | 160 | 10 |
| `BenchmarkAdapter_Info-16` | 332,036 | 3,620 | 566 | 31 |
| `BenchmarkAdapter_Error-16` | 299,379 | 3,964 | 550 | 31 |

**Hot-Path Assessment:**
- Even when `Debug` is disabled at `Info` level (`BenchmarkAdapter_DisabledDebug-16`), the adapter performs `1,495 ns/op`, `160 B/op`, `10 allocs/op` because fields/context normalization occur before the level check.
- Enabled `Info`/`Error` calls with redaction cost ~`3.6–4.0 µs/op` (`31 allocs/op`), which is acceptable for command, RPC, and lifecycle logging, though tight per-frame/per-packet loops should avoid unconditional `Debug` calls with heavy field construction.

---

## 7. L8-G: L0–L8 Acceptance Matrix & Findings

### 7.1 L0–L8 Acceptance Matrix

| Gate | Status | Evidence |
|---|---|---|
| Zap eliminated outside `zaplog` & `internal/app` | **PASS** | `go list -json ./...` shows only 2 prod packages importing Zap/`zaplog` |
| `internal/module`, `plugins/*`, `internal/services/*` boundary tests | **PASS** | `go test -race -count=1 ./internal/architecture` passed (`11.743s`) |
| Correlation ID continuity end-to-end | **PASS** | Root ingress/operation boundaries only; downstream preserves caller CID |
| No `SugaredLogger` / `ByteString` / `Any` / raw `err.Error()` leaks | **PASS** | Zero matches in non-test `internal/` and `plugins/` (excluding `zaplog`) |
| Composition root error redaction (`internal/app`) | **GAP (P2)** | 10 `zap.Error(err)` calls in `internal/app` bypass `logging.RedactError` |
| Architecture tests for core/transport/execution/platform | **GAP (P3)** | Covered by `go list` audit, no dedicated `internal/architecture` test yet |

### 7.2 Findings (P0–P3)

- **P0 / P1:** None.
- **P2 — Unredacted `zap.Error(err)` in `internal/app` (10 call sites):**
  - `internal/app/lifecycle.go:87` (`transportErr`, highest risk: `gotd` transport errors), `internal/app/dependencies.go:119,124,129,134`, `internal/app/wiring_core.go:50,123,138`, `internal/app/wiring_services.go:98,162`.
  - All 10 bypass `logging.RedactError`.
- **P3 — Architecture test gap for remaining non-`app` packages & disabled-Debug allocation overhead:**
  - `internal/core`, `internal/telegram`, `internal/assistant/...`, `internal/taskengine`, `internal/jobs`, `internal/scheduler`, `internal/addon`, `internal/platform/...`, `internal/voice`, `internal/runtime`, `cmd/goultroid` lack dedicated `internal/architecture` Zap-ban tests.
  - `BenchmarkAdapter_DisabledDebug-16` allocates `160 B/op` (`10 allocs/op`) when `Debug` is disabled.

---

## 8. Decision Gate: Proposed `L8-R1` Scope

If approved by the user, `L8-R1` should be a **small, targeted corrective pass**:
1. Route the **10 operational/cleanup/wiring `zap.Error(err)` calls** in `internal/app/` (`lifecycle.go:87`, `dependencies.go:119,124,129,134`, `wiring_core.go:50,123,138`, `wiring_services.go:98,162`) through `zaplog.Wrap(logger)` (or `a.opLogger` where available) so all error fields pass `logging.RedactError`, while keeping `initAppLogger`, `syncAppLogger`, and lifecycle ownership on Zap.
2. Add a dedicated `internal/architecture` test asserting that all production packages outside `internal/app` and `internal/logging/zaplog` never import `go.uber.org/zap` or `internal/logging/zaplog`.

---

## 9. Closure Addendum (`L8-R1` & P3 Fast-Path Optimization)

All gaps identified in the L8 audit have been resolved:

| Item | Resolution | Evidence |
|---|---|---|
| **P2 — 10 `zap.Error(err)` call sites in `internal/app`** | Migrated to `logging.Logger` + `logging.Error(err)` via `a.opLogger` / `zaplog.Wrap(logger)` (`lifecycle.go`, `dependencies.go`, `wiring_core.go`, `wiring_services.go`); regression test `TestAppLogTransportExit_RedactsSensitiveError` added | Resolved in `L8-R1` |
| **P3 — Global production Zap boundary test** | Added `TestGlobalZapAndZaplogProductionBoundaries` in `internal/architecture/logging_boundary_test.go` using `collectImports` (distinguishing production `Imports` from `*_test.go`) | Consolidated in `L8-R1` |
| **P3 — `DisabledDebug` hot-path allocation** | Added early `if !a.z.Core().Enabled(level) { return }` check in `internal/logging/zaplog/adapter.go` before `logging.RedactString(msg)` | `BenchmarkAdapter_DisabledDebug-16`: `28.75 ns/op`, `0 B/op`, `0 allocs/op` (down from `1,495 ns/op`, `160 B/op`, `10 allocs/op`) |
