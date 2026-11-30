# PMPermit UX & Group Log Actions Upgrade Plan

**Status:** Proposed — design only, implementation not started  
**Target branch:** `test-next`  
**Design baseline:** `e8ebe74c5d6c1a18cb335e94cca4e1ac00c184b2`  
**Scope:** PMPermit presentation, actionable UserLog entries, and UX parity study against Userge/Ultroid

## 1. Objective

Improve PMPermit so that the owner can understand a private-message access decision at a glance and manage that user directly from the configured UserLog group.

The upgrade has three outcomes:

1. Clear, consistent PMPermit status and warning presentation.
2. Inline group-log actions for **Warn**, **Approve**, **Disapprove**, **Block**, and **Unblock**.
3. UX informed by Userge/Ultroid workflows while retaining Goultroid's security, lifecycle, and architecture rules.

This is a design plan only. It does not authorize production code changes until the plan is reviewed and implementation begins from a freshly verified `test-next` HEAD.

## 2. Current implementation baseline

The following facts were verified against `test-next` at the design baseline above.

### 2.1 PMPermit service and command surface

- `plugins/pmpermit/pmpermit.go` exposes owner-only `.approve`, `.disapprove`, `.blockpm`, `.unblockpm`, and `.pmpermit` commands.
- `internal/services/pmpermit/service.go` owns PM state transitions and per-user status serialization.
- The service already provides `ApproveWithPeer`, `Disapprove`, `BlockWithPeer`, and `Unblock`.
- Automatic inbound PM handling increments the warning count, applies the configured cooldown, sends the warning template, and blocks at the configured threshold.
- PMPermit publishes categorical `PMPermitEvent` events for `warn`, `approve`, `auto_approve`, `disapprove`, `block`, and `unblock`. Event payloads intentionally avoid owner-supplied prose and raw Telegram error details.
- The PMPermit plugin has no group-log callback action surface today.

### 2.2 UserLog integration

- `plugins/userlog/userlog.go` subscribes to `EventTypePMPermit`.
- PMPermit events currently become generic `LogActionDetailed` audit entries, with an action label such as `PMPermit WARN`.
- UserLog has a configured destination and category switches for tags, PMs, and actions.
- UserLog currently uses its existing bounded, lazy worker and queue. This plan does not replace that delivery mechanism.
- A PMPermit event does not currently carry a durable UserLog message identity or an action-session identity that can safely update an existing log message.

### 2.3 Important distinction

The logging overhaul concerns internal operational diagnostics. This proposal concerns **user-facing Telegram activity messages and moderation controls**. They are separate concerns and must remain separate in implementation and configuration.

## 3. UX reference study

Use the following upstream implementations as behavioral references, not as code to transplant:

- [Ultroid PMPermit plugin](https://github.com/TeamUltroid/Ultroid/blob/e3f8493c1e5e0330b1f45080602d768e8a97b1e7/plugins/pmpermit.py)
- [Ultroid callback handling](https://github.com/TeamUltroid/Ultroid/blob/e3f8493c1e5e0330b1f45080602d768e8a97b1e7/assistant/callbackstuffs.py)

The useful interaction pattern is:

- Pending users receive a log entry with actions to approve or block; warning can be offered as an additional explicit action.
- Approved users show disapproval/revocation and block actions.
- Blocked users show unblock.
- After a successful transition, update the same log entry and replace its buttons to reflect the new state instead of posting a second unrelated status message.
- Keep the user identity, current state, and warning progress visible.

Goultroid must improve on legacy callback patterns: callback payloads must not be treated as authority, and in-memory callback maps must not become a second session/runtime authority.

## 4. UX and message contract

### 4.1 Pending PM activity

A PMPermit activity entry should show, where available:

- PMPermit heading and a clear **PENDING** state.
- Display name and username when already safely available; numeric user ID as the stable identity.
- Warning count and configured maximum (for example, `2 / 4`).
- Remaining warnings.
- Event category such as incoming private message, warning issued, or threshold reached.
- Event timestamp.
- A concise outcome label; no raw Telegram error string.

Default action set:

- `Warn`
- `Approve`
- `Block`

### 4.2 Approved state

Show **APPROVED**, the user identity, and the latest relevant event metadata.

Actions:

- `Disapprove`
- `Block`

### 4.3 Blocked state

Show **BLOCKED**, user identity, and a categorical reason such as warning threshold or owner action. Do not expose raw error details or private message contents.

Action:

- `Unblock`

### 4.4 Disapproved and unblocked states

Both transitions return the PMPermit record to the pending access state under the current service model. The updated log entry should show **PENDING** and the pending action set.

### 4.5 Formatting rules

- Use consistent state labels, concise descriptions, and stable button ordering.
- Escape all dynamic HTML values.
- Do not assume display name or username is present.
- Use numeric user ID as the stable fallback.
- Keep the log entry readable on mobile Telegram clients.
- Avoid duplicate activity messages for the same transition where an existing message can be edited safely.
- If the original log message was deleted or cannot be edited, send a new status entry only when doing so is safe and non-duplicative; otherwise record delivery failure in bounded diagnostics.

## 5. Action semantics

All five actions must call the existing PMPermit service boundary or a narrowly added service method. They must not implement Telegram moderation state changes in the callback handler itself.

### 5.1 Warn — proposed semantic

**Recommended default:** manual Warn creates one additional warning using the same durable warning counter and warning template as automatic PM ingress.

- Require a resolvable Telegram user peer before sending.
- Serialize against other state transitions for that user using the existing per-user status lock.
- Increment the same durable warning counter.
- Send the normal PMPermit warning template with the updated count, maximum, and remaining count.
- Record the warning message ID using the existing bounded/persisted warning-message tracking.
- Manual owner-triggered Warn should bypass the automatic inbound burst cooldown: an explicit owner action must not be silently suppressed by a user's recent message timing.
- The configured maximum remains authoritative. If the increment reaches the maximum, apply the existing threshold-block behavior and report **BLOCKED**; do not display a successful warning-only state.
- A send failure must not be presented as a delivered warning. Counter semantics and retry safety must be explicitly tested.

This is intentionally not “send the same text again without counting.” Repeated uncounted warnings would make the visible moderation history disagree with the policy counter.

### 5.2 Approve

- Use `ApproveWithPeer` for managed Telegram runtime; do not use storage-only `Approve` when a Telegram service is active.
- Preserve existing ordering and failure semantics: do not claim approval until the required Telegram operation and durable state transition succeed.
- Update the log state to **APPROVED** only after success.

### 5.3 Disapprove

- Use the existing `Disapprove` service operation.
- Update the log state to **PENDING** only after success.
- Make the resulting loss of approval clear in the log message.

### 5.4 Block

- Use `BlockWithPeer` with a resolved, validated user peer.
- Preserve existing service ordering and error behavior.
- Update the log state to **BLOCKED** only after success.

### 5.5 Unblock

- Use the existing `Unblock` operation.
- Preserve Telegram unblock and durable state ordering.
- Update the log state to **PENDING** only after success.

## 6. Callback security and correctness

The group-log buttons are privileged moderation controls. Treat each callback as an untrusted request.

Every callback must:

1. Be handled by the existing a2 callback/session authority. Do not introduce another callback router, session registry, protocol, or runtime.
2. Verify the callback actor against the same owner authorization policy as the PMPermit commands. Sudo access must not be added implicitly; only support it if the existing command permission contract explicitly allows it.
3. Verify the callback originated from the configured UserLog destination and from a message recognized as a PMPermit action entry.
4. Validate action name and payload shape against a strict allowlist.
5. Resolve the target user from a stable numeric ID and obtain a usable peer through existing peer-resolution facilities when required.
6. Re-read the latest PMPermit state from the authoritative repository while holding the existing per-user transition lock.
7. Recompute whether the requested action is valid for the current state. A stale button must not force an invalid transition.
8. Treat duplicate/replayed callbacks idempotently where possible. Repeated clicks must not increment warnings or repeat moderation side effects.
9. Acknowledge callback queries promptly and return a clear stale/unauthorized/failed result without leaking internal errors.
10. Edit the original log message only after the service operation succeeds. On edit failure, do not roll back an already successful moderation operation; report that the action succeeded but the log refresh failed.

Callback data must be compact and must not contain AccessHash, auth material, raw message text, private content, or other secrets. A callback token may identify the action entry, but its authority must be validated against the actual callback message, configured destination, actor, and current repository state. Do not create a permanent unbounded in-memory token map.

If the existing a2 callback model cannot safely represent this interaction, extend that existing model minimally and document its lifecycle/ownership. Do not create a parallel callback mechanism.

## 7. Event and log-message lifecycle

A key design task is to bridge PMPermit domain events to editable UserLog entries without turning the EventBus into a command bus.

Proposed responsibilities:

- PMPermit service: owns state transitions and emits safe domain events after committed outcomes.
- UserLog: owns presentation and delivery to the configured log destination.
- Existing a2 runtime: owns callback routing, actor/session authority, and callback acknowledgement.
- PMPermit action handler: validates the callback and invokes PMPermit service methods.
- Existing Telegram RPC execution path: performs Telegram sends, edits, blocks, unblocks, and callback answers.

The implementation must determine how an event is associated with its corresponding log message. Prefer a small explicit correlation/identity contract with bounded lifetime and durable source-of-truth semantics where needed. Do not rely on matching arbitrary message text, and do not assume event delivery and Telegram message delivery are atomic.

Required cases:

- Initial activity log send succeeds.
- Initial activity log send fails.
- Callback succeeds and log edit succeeds.
- Callback succeeds but log edit fails.
- Callback is stale because another action changed the user's state.
- Callback is duplicated or replayed.
- Log message is deleted or destination is changed.
- UserLog is disabled or its lifecycle is shutting down.
- PMPermit event is emitted while UserLog has no destination configured.

Do not add an unbounded retry queue, durable action executor, or another worker pool for these cases.

## 8. Architecture constraints

Must preserve:

- One PMPermit service as the state-transition authority.
- One EventBus; do not add a second event bus.
- Existing a2 callback/session authority; no parallel callback protocol or registry.
- Existing UserLog lifecycle, bounded queue, lazy worker, and shutdown semantics.
- Existing Telegram `RPCExecutor` as the only managed FloodWait/retry execution path.
- Existing TaskEngine responsibilities; do not route simple callback actions through a new execution engine.
- Existing repository as the authoritative durable state source.
- Per-user serialization and existing bounded caches/maps.
- Near-zero idle footprint; no always-on new goroutine, timer, or polling loop.

Do not:

- Move PMPermit business logic into UserLog.
- Let callback handlers write PMPermit repository rows directly.
- Add a second downloader, worker pool, retry engine, session registry, or generic action framework.
- Store raw PM content, AccessHash, session credentials, or arbitrary owner-supplied reason text in callback data or activity events.
- Change unrelated logging architecture or message-dispatch semantics.
- Make a failed Telegram RPC look like a successful state transition.

## 9. Configuration and compatibility

Initial scope should reuse the existing UserLog destination and action logging configuration where practical.

Before adding settings, inspect the current settings schema and command semantics. Avoid introducing multiple overlapping toggles. If a separate PMPermit activity category is needed, add one narrowly scoped setting with:

- A documented default.
- Owner-only configuration.
- Backward-compatible behavior for existing installations.
- Clear interaction with the existing `actions` category.

Existing text commands must remain functional and preserve their current permission and behavior contracts. The inline actions are an additional control surface, not a replacement.

No migration should be introduced unless a durable event-to-log-message mapping is proven necessary. If one is required, design bounded retention, cleanup, and migration behavior before implementation.

## 10. Implementation phases

### P1 — PMPermit Activity UX & Event Contract

Goals:

- Define a stable, safe PMPermit activity model for log rendering.
- Distinguish incoming warning activity from owner moderation transitions.
- Design pending/approved/blocked presentation and state-specific action sets.
- Define how UserLog associates an activity with its Telegram log message.
- Define behavior when UserLog is disabled or cannot deliver.

Deliverables:

- Approved message templates and state/action matrix.
- Event/correlation contract.
- Tests for rendering, escaping, missing identity fields, and safe event payloads.
- No callback actions yet.

### P2 — Group Log Actions

Goals:

- Add Warn, Approve, Disapprove, Block, and Unblock controls to eligible PMPermit log messages.
- Integrate with the existing a2 callback authority.
- Revalidate owner authority, destination, action, and latest state on every click.
- Invoke the existing PMPermit service methods.
- Edit the same log message after a successful transition.

Deliverables:

- Callback action integration.
- Manual Warn service operation with durable count and warning-ID handling.
- Tests for owner/non-owner, wrong destination, malformed payload, stale state, duplicate callback, missing peer, service failure, and edit failure.
- No new callback runtime or worker.

### P3 — UX Parity, Compatibility & Security Hardening

Goals:

- Compare the finished interaction against the selected Userge/Ultroid behaviors.
- Ensure text commands and buttons produce consistent state outcomes.
- Audit privacy, HTML escaping, callback replay, and error reporting.
- Validate lifecycle shutdown and UserLog destination changes.

Deliverables:

- UX parity checklist and final screenshots/message examples if runtime validation is available.
- Full PMPermit and UserLog test coverage.
- Architecture test updates where a new boundary is introduced.
- Final operational notes and documentation closure.

## 11. Test and verification requirements

At minimum:

### Service tests

- Manual Warn increments the same durable counter.
- Manual Warn records the sent warning message ID.
- Manual Warn bypasses only automatic burst cooldown, not the maximum warning policy.
- Threshold behavior blocks exactly according to the existing policy.
- Send failure does not create a false delivered-warning result.
- Concurrent Warn/Approve/Disapprove/Block/Unblock operations serialize per user.
- Existing automatic ingress behavior remains unchanged.

### Callback tests

- Owner can perform valid actions.
- Non-owner cannot perform actions.
- Callback from another group/channel is rejected.
- Callback message not recognized as a PMPermit entry is rejected.
- Stale action is rejected with current state shown.
- Duplicate/replayed Warn does not increment twice.
- Invalid/malformed callback data is rejected safely.
- Missing or mismatched peer fails closed.
- Telegram RPC failure does not update the displayed state to success.
- Log edit failure after successful action is reported accurately.

### UserLog tests

- Correct state template and action buttons for each state.
- Event-to-log association is deterministic and bounded.
- Existing PM/tag/admin log behavior is unchanged.
- Destination disabled/changed and plugin shutdown cases do not leak work.
- No raw PM text, AccessHash, owner-supplied reason, or raw RPC error is exposed.

### Required verification before implementation commit

- `gofmt` on changed Go files.
- `go vet` for affected packages or project scope.
- `go test -count=1` for affected packages.
- `go test -race -count=1` for affected packages where practical.
- `go test ./...` and `go build ./cmd/goultroid` when the change scope warrants it.
- `git diff --check`.
- Do not inspect or poll CI unless explicitly requested.

## 12. Acceptance criteria

The upgrade is complete only when:

- PMPermit activity entries are visually clear and consistently stateful.
- All five actions are available in the correct states.
- Actions work only for authorized owners and only from the configured UserLog destination.
- Every action revalidates current durable state and is safe against stale/replayed callbacks.
- Manual Warn follows the same durable warning policy as automatic warnings.
- A successful service action is never misreported as failed solely because log editing failed, and a failed service action is never shown as successful.
- Existing commands, PMPermit ingress behavior, UserLog delivery lifecycle, EventBus, a2, and Telegram RPC architecture remain intact.
- No new runtime, registry, worker pool, retry engine, or unbounded state is introduced.

## 13. Open decisions and defaults

The following defaults are recommended for implementation unless the owner changes them during review:

1. **Manual Warn:** increment the existing warning count and send the standard warning; bypass automatic burst cooldown only. At the configured maximum, apply the existing threshold-block behavior.
2. **Message content:** do not copy private message contents into group logs by default. Show identity, status, warning count, event type, and timestamp only.
3. **Action permissions:** owner-only, matching current PMPermit command permission. Do not silently expand to sudo.
4. **Log updates:** edit the same activity entry after successful actions; never claim a state change before the service confirms it.
5. **Action availability:** state-dependent matrix in Sections 4 and 5 is authoritative.
6. **Configuration:** reuse existing UserLog destination and action-category setting unless inspection during P1 proves a dedicated PMPermit activity toggle is necessary.

## 14. Out of scope

- Generic group-chat logging, reply logging, or AFK activity logging.
- A broad UserLog rewrite or typed-event queue migration.
- New generic callback framework.
- New persistent job/action scheduler.
- Changes to unrelated PMPermit policy, warning thresholds, or cooldown defaults.
- Copying raw Userge/Ultroid implementation code.
- Reworking the internal structured logging subsystem.
