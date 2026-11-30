# PMPermit Ingress, Peer Resolution & State Consistency Corrective Plan

**Status:** Proposed — design and implementation instructions only; no production code changes authorized  
**Target branch:** `test-next`  
**Design baseline:** `be3d81418f2d6261ea3f56a606bdaefec830aa4e`  
**Baseline verified:** 2026-11-30  
**Scope:** Incoming private-message decision path, Telegram peer resolution, warning cooldown/delivery, and consistency between Goultroid PM state and Telegram block state.

---

## 1. Objective

Correct PMPermit behavior so that a user whose approval is revoked with `.disallow` / `.disapprove` is treated as **pending**, and the next deliverable incoming private message receives the configured PMPermit response rather than being silently discarded.

The correction must preserve authorization safety:

- A missing Telegram access hash, resolver failure, database failure, or transport failure must never grant approval.
- A message may be intercepted when the sender is pending or blocked, but the system must distinguish a deliberate block from a pending user who should receive a warning.
- A warning must be reported as delivered only when Telegram accepted the send operation.
- Cooldown must suppress duplicate warning sends without making a pending user appear approved or silently losing the only expected first response.
- Database PM state and Telegram's remote block state must have explicit, tested transition semantics.

This plan is intentionally limited to ingress and state correctness. It does not authorize the P2 UserLog callback/action implementation.

## 2. Baseline and verified source facts

Baseline commit: `be3d81418f2d6261ea3f56a606bdaefec830aa4e`.

Relevant source:
- `plugins/pmpermit/pmpermit.go`
- `internal/services/pmpermit/service.go`
- `internal/services/pmpermit/repository.go`
- `internal/services/pmpermit/service_missing_peer_test.go`
- `plugins/pmpermit/pmpermit_missing_peer_test.go`
- Existing PMPermit service, plugin, SQLite, status-lock, warning-ID, and lifecycle tests.

### 2.1 Current ingress path

For incoming private messages, the plugin:
1. Verifies the message is private.
2. Verifies the sender peer matches the dialog peer and is a user.
3. Derives the sender ID from verified sender metadata / dialog identity.
4. Exempts bot, verified, and self actors.
5. Obtains a usable `InputPeerUser` from the message peer, or checks approval and tries `PeerResolver.ResolveUser`.
6. Calls `Service.HandleIncomingPM`.
7. If handled, marks the message decision handled and suppresses automation, AFK, filters, and commands.

The PMPermit hook is a decision-lane message hook with priority 10. Preserve this ordering and decision ownership.

### 2.2 Confirmed silent-interception path

When a sender is pending but the message peer has no usable access hash and resolution fails or is unavailable, the plugin calls `HandleIncomingPM` with a nil peer.

The service currently treats nil peer as handled without attempting delivery. This is fail-closed for authorization, but it is a silent drop from the user's perspective.

Existing tests explicitly encode this behavior:
- `TestPMPermitHandleIncomingPMWithoutPeerUsesStatusBeforeTransport`
- `TestPMPermitHandleIncomingPMNilPeerExpiredApprovalFailsClosed`
- `TestPMPermitHandleIncomingPMNilPeerMissingRepositoryFailsClosed`
- `TestPMPermitMissingAccessHashPreservesAuthoritativeApproval`
- `TestPMPermitMissingHashRepositoryUnavailableFailsClosed`

These tests must be reviewed and deliberately revised as part of the corrective work. Do not merely delete their assertions.

### 2.3 Confirmed cooldown path

The service has a default warning cooldown of 2.5 seconds and keeps last-warning timestamps in an in-memory map. The current cooldown branch returns handled without sending a message or emitting a distinct suppression outcome.

The disapprove path resets warning count and warning-message IDs, but the cooldown timestamp must also be audited. A recently warned user can otherwise be disapproved and then have the next pending message suppressed by the old cooldown.

### 2.4 State and Telegram block are separate authorities

PMPermit records store `pending`, `approved`, or `blocked`. Telegram also maintains a remote block state. These cannot be updated atomically.

Command semantics must remain explicit:
- `.disallow` / `.disapprove`: revoke PM approval; set Goultroid state to pending. It is not a Telegram unblock operation.
- `.unblockpm`: perform Telegram unblock and then transition the record to pending according to existing service ordering.
- `.approve`: approve the user using the managed Telegram operation and persist approval only under the existing success contract.
- `.blockpm`: block through Telegram and persist blocked state under the existing service contract.
- Automatic warning threshold: block through the existing Telegram operation and preserve warning count/reason.

A user who is still remotely blocked cannot send a new PM update to trigger the pending warning flow. Do not describe this as an ingress warning failure; the owner must use the unblock workflow.

---

## 3. Desired functional contract

### 3.1 State decision matrix

| Durable PMPermit state | Incoming private message | Required behavior |
|---|---|---|
| Approved and not expired | Allowed | Do not intercept; missing access hash must not revoke valid approval |
| Pending, peer usable | Pending moderation | Send the normal greeting/warning response according to counter and cooldown policy; intercept message |
| Pending, peer missing but resolver succeeds | Pending moderation | Same behavior as usable peer |
| Pending, peer cannot be resolved | Pending moderation | Never allow; retain/intercept safely, record a bounded safe failure outcome, and use a documented recovery path; do not increment warning count for a warning that was not delivered |
| Blocked in PMPermit | Blocked | Intercept if an update reaches the client; do not send normal pending warning; keep state blocked |
| Approval expired | Pending | Persist expiration transition, then apply pending behavior |
| State/database lookup fails | Unknown / fail closed | Never allow based on an error; return a safe handled/error outcome consistent with dispatcher policy and emit bounded diagnostics |

### 3.2 First pending contact and warning UX

The current warning template combines greeting and warning count. This corrective phase should preserve that template and its localization/rendering contract unless the owner explicitly approves a separate greeting message.

Required behavior:
- First successfully deliverable pending message sends the configured greeting/warning response.
- Subsequent messages increment warning count only according to the established policy and only when the corresponding warning delivery succeeds or according to a separately documented counter policy.
- Reaching the configured maximum invokes the existing threshold-block flow; do not introduce a second blocking mechanism.
- A failed send must not be displayed or logged as a successful warning.
- No private message body, raw RPC error, access hash, or credentials may enter PMPermit events/logs.

The plan does not assume that every inbound message must receive a reply. Cooldown and threshold rules still prevent reply storms.

### 3.3 No silent allow and no misleading silent drop

Authorization and delivery are separate decisions:
- Authorization decides whether the incoming message may continue to other handlers.
- Delivery decides whether the user receives a PMPermit response.
- A delivery failure must never change a pending/blocked user into approved.
- A missing peer must never be interpreted as approval.
- If the message must be intercepted but no reply can be sent, that outcome must be distinguishable internally from a successful warning and from an approved pass-through.

Do not weaken fail-closed behavior to make the symptom disappear.

---

## 4. Corrective design requirements

### 4.1 Peer resolution

1. Keep sender identity grounded in the verified incoming dialog/sender metadata. Do not use a user-supplied username or message text as authorization identity.
2. Continue to accept an already-valid `InputPeerUser` only when:
   - peer type is user;
   - peer user ID equals the verified sender ID;
   - access hash is non-zero.
3. If the message peer is insufficient, use the existing `core.PeerResolver` / Telegram resolver and its existing cache, storage, singleflight, network bounds, and shared RPC executor.
4. Do not add a second resolver, RPC executor, retry engine, network worker pool, or unbounded retry loop.
5. Resolver errors must be classified into safe internal categories (for example: access hash unavailable, not found, canceled/deadline, transient RPC failure). Do not log raw usernames, peer objects, access hashes, or raw Telegram error strings.
6. A resolver failure for an approved user must not revoke approval or block the message.
7. A resolver failure for a pending user must not allow the message through. Intercept it and expose a bounded failure outcome for diagnostics.
8. Do not increment warning count until the service has a usable peer and can attempt the warning delivery.
9. Consider whether a resolver lookup can use an already-known peer from the update/entity context before network resolution; avoid redundant resolution if a validated peer is already present.
10. Respect caller context and existing resolver deadlines. No background goroutine should outlive the message lifecycle solely to retry resolution.

**Design decision to preserve:** fail-closed authorization with explicit delivery failure, not fail-open authorization and not silent success.

### 4.2 Warning delivery and counter semantics

The existing service serializes user status transitions with per-user locks. Keep that authority.

The implementation phase must inspect and document the exact order of:
- status re-read under the per-user lock;
- cooldown decision;
- warning counter increment;
- warning template send;
- warning message ID persistence;
- warning event publication;
- threshold block and final event publication.

The corrected flow must guarantee:
- No warning count increment when no warning send was attempted because no usable peer exists.
- A Telegram send error produces `Success=false`, `Error="operation_failed"`, and no raw transport error in the event.
- The warning count carried by the event matches the durable count.
- A warning message ID is recorded only for a successfully returned Telegram message with a valid message ID.
- A warning send failure is not retried in an unbounded or duplicate-prone manner.
- Threshold handling preserves the actual warning count and reports the final blocked state.
- If persistence fails after Telegram accepted a warning, the system must not pretend that the send did not occur. Define a safe event/diagnostic outcome and avoid automatic duplicate sends.

Do not change the warning threshold or warning template as part of this corrective phase unless tests reveal a necessary compatibility fix and the design is amended first.

### 4.3 Cooldown semantics

Cooldown is a delivery-rate limiter, not an authorization state.

Required behavior:
1. A pending user remains pending during cooldown.
2. Cooldown suppresses duplicate warning sends only; it never marks the user approved.
3. A cooldown hit must be distinguishable from a warning successfully delivered.
4. A cooldown hit must not increment the warning count.
5. A cooldown hit must not emit a false successful `warn` event.
6. The first pending message after a state transition back to pending must not be suppressed by a stale cooldown timestamp from the prior state. At minimum audit and define behavior for `.disapprove` and `.unblockpm`.
7. Reset or invalidate cooldown only as part of a successful, serialized state transition; avoid races between incoming PM and owner command.
8. Preserve a bounded in-memory state footprint. Audit the cardinality/lifecycle of `lastWarnTime`; do not introduce another per-user map without a hard bound and cleanup policy.
9. Use a monotonic-safe duration comparison based on `time.Time` values; avoid wall-clock serialization unless persistence is explicitly required.
10. No extra Telegram reply should be sent on every cooldown hit.

**Default policy:** cooldown remains 2.5 seconds unless existing configuration says otherwise. The correction is semantic and state-consistency focused, not a rate-limit redesign.

### 4.4 State consistency and command semantics

Audit all state mutation paths:
- `ApproveWithPeer` / `Approve`
- `Disapprove`
- `BlockWithPeer`
- automatic threshold block
- `Unblock`
- approval expiration
- automatic approval on owner outgoing PM

For each path, document:
- Telegram operation performed (if any);
- durable repository mutation;
- approval-cache invalidation/update;
- warning counter behavior;
- warning-message ID behavior;
- cooldown behavior;
- event outcome and final state on success/failure.

Rules:
1. Keep repository as durable authority for PMPermit state and the existing approval cache as a bounded optimization only.
2. Never let cache state override a newer durable transition.
3. Invalidate/update cache under the same per-user serialization boundary as the durable state mutation.
4. Do not claim remote Telegram unblock/block succeeded when its RPC failed.
5. Preserve the established ordering where remote Telegram operation must succeed before the durable state claims the corresponding remote state.
6. Where a current path intentionally persists a blocked state despite a Telegram block RPC failure, document that as a local policy decision and ensure events show durable state plus failed operation accurately. Do not silently change it without tests and design justification.
7. `.disallow` must mean revoke approval to pending; it must not be silently treated as Telegram unblock.
8. If the user is in PMPermit blocked state, `.disallow` must not make them appear pending-and-deliverable while Telegram remains blocked. The owner-facing command result/help should make the distinction clear; do not change command compatibility casually.
9. `.unblockpm` must transition to pending only after the existing Telegram unblock operation succeeds.
10. A status read/write/database failure is not equivalent to an absent record or approved user.

### 4.5 Events and diagnostics

Reuse the existing `core.PMPermitEvent`, EventBus, logging facade, and bounded observability mechanisms.

Do not introduce a new event bus or user activity pipeline.

If new event categories are required, keep them categorical and bounded, for example:
- `peer_resolution_failed`
- `warning_suppressed_cooldown`
- `warning_delivery_failed`
- `warning_delivered`
- `state_transition_failed`

Prefer adding a small typed outcome/reason field or an explicit internal result over overloading arbitrary free-form strings. Avoid high-cardinality labels.

Requirements:
- No raw PM text, owner reason prose, username, phone, access hash, peer serialization, or raw Telegram error in event/log fields.
- Events must distinguish final durable state from operation success where those differ.
- Do not emit a success event for a warning that was not delivered.
- Avoid one event per suppressed message if it can create event/log floods; use bounded sampling/counters or a single bounded diagnostic path.
- Keep user-facing activity delivery separate from internal operational diagnostics.

---

## 5. Implementation phases

### C0 — Baseline and contract audit (read-only)

- Sync `test-next` using the repository work rules and record exact HEAD.
- Confirm current code still matches this design baseline or record intervening changes.
- Trace ingress from Telegram update → envelope → message-hook decision → PMPermit plugin → service → Telegram send.
- Inspect resolver wiring to confirm production uses the shared resolver and shared RPC executor.
- Audit all state transitions and cooldown mutations.
- Inspect existing tests and identify which assertions encode silent interception.
- Produce a short audit note in the plan or implementation PR before changing production code.

**Acceptance:** exact current HEAD and source paths recorded; no production code modified.

### C1 — Explicit ingress outcome model

- Define a small internal outcome model that separates:
  - approved/pass-through;
  - pending/warning delivered;
  - pending/cooldown suppressed;
  - pending/peer resolution unavailable;
  - blocked/intercepted;
  - state lookup/transition failure.
- Keep public interfaces stable where practical. If changing `HandleIncomingPM` return shape, audit every caller and test first.
- Preserve the dispatcher contract: only the intended pass-through outcome allows subsequent handlers.
- Ensure intercepted outcomes continue suppressing automation, AFK, filters, and commands.
- Do not introduce a generic workflow/state-machine framework.

**Acceptance:** every ingress branch has an explicit, tested outcome; no ambiguous `handled=true, nil` path that hides whether a warning was sent or why it was not.

### C2 — Peer resolution and delivery behavior

- Implement validated use of existing peer context/resolver.
- Make pending + unresolved peer remain intercepted and produce a safe failure outcome.
- Do not increment warning count without a usable peer and a send attempt.
- Preserve approved pass-through behavior when peer resolution is unavailable.
- Ensure blocked state remains blocked and does not enter pending warning flow.
- Add regression tests for valid, missing, mismatched, stale, and unresolvable peer cases.

**Acceptance:** no access-hash failure becomes an allow; pending users with a resolvable peer receive the expected warning; unresolved users are safely intercepted and diagnostically distinguishable.

### C3 — Cooldown and warning accounting

- Serialize cooldown checks and resets with existing per-user state lock (or demonstrate an equivalent race-safe design).
- Ensure disapprove/unblock transitions do not inherit stale cooldown suppression.
- Keep warning count, warning send, warning-ID persistence, and event outcome coherent.
- Ensure cooldown does not increment count or emit a false successful warning.
- Bound/clean up any timestamp state.

**Acceptance:** tests prove first deliverable pending contact gets a warning, immediate repeat is suppressed without increment, and a state transition to pending does not inherit a stale cooldown.

### C4 — State consistency and command semantics

- Audit all transitions in §4.4.
- Fix only demonstrated inconsistencies.
- Add tests for Telegram RPC success/failure and repository success/failure at each transition boundary.
- Verify cache invalidation and warning/cooldown reset behavior.
- Clarify command responses/help where `.disallow` and `.unblockpm` are easy to confuse.

**Acceptance:** local state, cache, Telegram operation outcome, and published event agree with the documented transition contract.

### C5 — Final functional and architecture audit

- Re-run focused PMPermit tests, plugin ingress tests, race tests, SQLite tests, and relevant architecture tests.
- Review diff for unintended changes to dispatcher ordering, TaskEngine admission, RPC retry/FloodWait, cancellation, or unrelated plugins.
- Verify no new runtime, resolver, executor, worker pool, callback protocol, retry engine, or unbounded map.
- Update this plan with actual implementation commits and accepted deviations.

**Acceptance:** all criteria in §8 met; P1 functional corrective accepted before P2 work resumes.

---

## 6. Required regression test matrix

| Scenario | Expected result | Counter / state invariant |
|---|---|---|
| Pending, valid peer, first PM | Greeting/warning sent; message intercepted | Count increments once; pending |
| Pending, missing access hash, resolver succeeds | Same as valid peer | Count increments once; pending |
| Pending, resolver returns wrong user ID/type | Never allow; no warning to wrong peer | No count increment |
| Pending, resolver unavailable/not found | Intercept; safe resolution-failure outcome | No count increment |
| Approved, valid peer | Pass through | Approved unchanged |
| Approved, missing hash, resolver failure | Pass through based on authoritative approval | Approved unchanged |
| Expired approval | Persist pending, then pending ingress behavior if delivery possible | No stale approved cache |
| Blocked state | Intercept; no pending warning | Blocked unchanged |
| Warning send fails | Intercept; failed outcome | Count/event consistent; no warning message ID |
| Warning succeeds but warning-ID persistence fails | Do not duplicate blindly; report delivery vs persistence outcome distinctly | Durable count remains coherent |
| Immediate second PM during cooldown | Intercept; suppress duplicate warning | No count increment |
| Disapprove immediately after warning | Next deliverable PM is not suppressed by stale cooldown | Pending; new warning eligible |
| Unblock succeeds | Transition to pending; next PM eligible for warning | Pending |
| Unblock Telegram RPC fails | Do not claim unblocked/pending | Preserve prior durable state |
| Block Telegram RPC fails | Event reflects operation failure and actual durable state | No false remote-success claim |
| Concurrent ingress + disapprove | Serialized deterministic result | No stale cache/cooldown overwrite |
| Concurrent threshold block + owner action | One coherent final state/event | No duplicate threshold block |
| Repository read/write failure | Fail closed, no accidental allow | No fabricated state |
| Bot/self/verified sender | Existing exemption preserved | No warning/counter mutation |
| Mismatched or anonymous sender | Intercept; no approval or warning to wrong identity | State unchanged |

Tests must assert both user-visible transport calls and durable repository state, not only the returned `handled` boolean.

---

## 7. Architecture rules and non-goals

### Must preserve

- Existing PMPermit service owns PMPermit policy and per-user state serialization.
- Existing Telegram resolver owns peer resolution, cache, bounded network concurrency, and shared RPC integration.
- Existing Telegram `RPCExecutor` remains the only managed RPC execution/retry/FloodWait boundary.
- Existing message dispatcher and decision-lane hook ordering remain authoritative.
- Existing EventBus and logging facade remain in use.
- Existing bounded caches/maps remain bounded, with explicit eviction/lifecycle behavior.
- Existing warning template and command aliases remain compatible unless a separately reviewed change is approved.

### Must not add

- A second resolver or peer cache.
- A second Telegram RPC executor or retry/FloodWait engine.
- A new PMPermit runtime, registry, worker pool, scheduler, or background retry loop.
- A new EventBus, callback router, callback protocol, or durable action session.
- An unbounded per-user cooldown/attempt map.
- A bypass that allows pending users through when peer resolution or persistence fails.
- A broad rewrite of the message dispatcher or unrelated plugins.
- Private-message content in logs, UserLog activity, callback payloads, or diagnostics.

### Out of scope

- P2 Group Log Actions and inline moderation buttons.
- New greeting/warning copy or localization redesign, unless separately approved.
- General PMPermit feature expansion.
- Generic message retry or delivery framework.
- Database schema migration unless the audit proves persistence is required and a separate migration design is reviewed.

---

## 8. Final acceptance criteria

The corrective phase is complete only when:

1. `.disallow` on an approved user reliably changes the durable PMPermit state to pending.
2. The next deliverable incoming PM from that pending user receives the expected greeting/warning response.
3. Missing access hash never grants access and never masquerades as a successful warning.
4. Resolver failure is safely intercepted and diagnostically distinguishable.
5. Cooldown suppresses duplicate warning sends without incrementing count or suppressing the first eligible warning after a state transition.
6. Warning send failure is reported as failure, with no raw Telegram error leakage.
7. Blocked, pending, and approved states have distinct ingress behavior.
8. `.disallow` and `.unblockpm` semantics are explicit and tested.
9. Cache, repository, warning count, cooldown, and Telegram operation outcomes remain coherent under concurrency.
10. Focused tests and required race/architecture tests pass.
11. No forbidden parallel runtime/executor/resolver/retry mechanism was introduced.
12. No unrelated production behavior changed.

---

## 9. AI coding instructions (mandatory)

These instructions apply to any AI agent implementing this plan. They are part of the engineering contract, not suggestions.

### 9.1 Before editing

1. Run `git status --short --branch`.
2. Fetch and fast-forward only: `git pull --ff-only`.
3. Record the exact current `test-next` HEAD SHA in the work notes and implementation report. Do not assume the design baseline is still HEAD.
4. Read this plan and inspect the current source at that exact HEAD. At minimum inspect:
   - `plugins/pmpermit/pmpermit.go`
   - `internal/services/pmpermit/service.go`
   - `internal/services/pmpermit/repository.go`
   - PMPermit service/plugin missing-peer tests
   - PMPermit cooldown, warning-ID, status-lock, SQLite, and lifecycle tests
   - `internal/telegram/resolver.go` and production resolver wiring
   - message envelope/dispatcher decision propagation and hook ordering
5. Trace actual call sites of any function whose signature or semantics may change. Do not rely on this document as a substitute for current source inspection.
6. Write a short implementation breakdown with exact files, invariants, and tests before making nontrivial edits.
7. If current HEAD differs from the baseline or source behavior differs from this plan, reconcile the differences first. Do not blindly apply stale assumptions.

### 9.2 During implementation

1. Implement only C1–C5 scope. Do not begin P2 Group Log Actions.
2. Keep each change narrow and attributable to a requirement/test.
3. Preserve fail-closed authorization. Never convert resolver, repository, or transport errors into approval.
4. Keep the verified sender ID as the authorization identity; validate resolved peer ID and type before any user-directed Telegram operation.
5. Keep all per-user status/cooldown/counter mutations serialized through the existing service lock authority. Do not add a parallel lock manager.
6. Do not increment warning count for a warning that could not be attempted because no valid peer exists.
7. Do not claim warning success before Telegram send succeeds. Do not store a warning message ID on send failure.
8. Never expose raw Telegram errors, PM body, access hash, peer serialization, owner-supplied reason prose, or credentials in events/logs.
9. Preserve bounded state. Any new map/cache requires a documented maximum, eviction policy, lifecycle, and concurrency test. Prefer reusing existing state.
10. Respect context cancellation and existing RPCExecutor semantics. Do not add unbounded retries, sleeps, goroutines, or custom Telegram retry logic.
11. Do not change command names/aliases, warning threshold, cooldown default, or warning copy without explicit design justification and tests.
12. Update or replace tests that encode the old silent-interception behavior. Do not delete tests merely to make the suite pass.
13. Add regression tests at both service and plugin/dispatcher boundaries where the behavior crosses those layers.
14. Avoid unrelated formatting or cleanup churn.

### 9.3 Verification

Run the applicable checks after implementation:
- `gofmt -w` on changed Go files, then `gofmt -l` on the changed scope.
- `go vet ./...`
- Focused PMPermit service/plugin tests.
- `go test -race -count=1` for PMPermit service, plugin, core/dispatcher packages affected, and architecture tests.
- SQLite/persistence tests affected by state transitions.
- `go build ./cmd/goultroid`
- `git diff --check`
- Review `git diff --stat` and the complete production diff for scope creep.

Do not inspect or poll CI unless the user explicitly asks. Report any timing-sensitive race-test failures accurately; do not silently rerun until green without recording the first failure and its cause.

### 9.4 Before commit and report

1. Confirm the working tree contains only intended files.
2. Re-run formatting and relevant tests after the final code edit.
3. Record exact parent and resulting commit SHA.
4. Push only to `origin/test-next` and verify the remote branch points to the expected commit.
5. Report:
   - baseline HEAD;
   - commit SHA and parent;
   - files changed;
   - behavior changes by scenario;
   - tests actually run and exact results;
   - known limitations and deferred decisions.
6. Distinguish tests run by the coding agent from checks not run. Never claim CI passed unless explicitly checked with user authorization.

### 9.5 Stop conditions

Stop and ask for design review before continuing if:
- the fix appears to require a new persistent schema or migration;
- the fix requires changing dispatcher decision semantics beyond PMPermit;
- Telegram block/unblock ordering must be changed;
- safe warning delivery cannot be guaranteed with the existing peer/resolver/RPC contracts;
- a new background worker, retry mechanism, runtime, or unbounded state appears necessary;
- existing behavior conflicts with the security rules in this plan.

---

## 10. Open decisions and defaults

| Question | Default for this corrective phase |
|---|---|
| Split greeting and warning into separate messages? | No; preserve existing combined template |
| Change default cooldown? | No; retain 2.5 seconds |
| Allow pending user when resolver fails? | Never |
| Increment warning count when peer cannot be resolved? | No |
| Increment warning count when send fails? | Preserve current policy only if explicitly tested; event must report failure accurately. Prefer count represents warning attempts only if the implementation can safely retry without duplicate delivery; otherwise document the chosen semantics before coding |
| Emit one UserLog item per cooldown suppression? | No |
| Persist cooldown timestamps? | No, unless a demonstrated restart-consistency requirement is separately approved |
| Treat `.disallow` as Telegram unblock? | No; use `.unblockpm` for remote unblock |
| Begin P2 actions in same implementation? | No |

**Plan rule:** if an open decision materially changes warning-count semantics or Telegram state ordering, the coding agent must stop and obtain owner approval before implementing that change.
