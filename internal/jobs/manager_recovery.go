package jobs

import (
	"context"
	"time"

	"github.com/inipew/goultroid/internal/logging"
)

// signalRecovery coalesces arbitrarily many recovery hints into one bounded wake.
func (m *Manager) signalRecovery() {
	m.mu.RLock()
	wake := m.recoveryWake
	m.mu.RUnlock()
	if wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

// durableCoordinatorLoop owns all durable Jobs maintenance timing:
// startup/restart recovery, deferred-occurrence deadlines, outbox replay, and
// low-frequency crash-safety scans. Explicit wake sources remain independent,
// but one timer/goroutine owns their fallback deadlines.
func (m *Manager) durableCoordinatorLoop(done chan struct{}) {
	defer m.workerDone(done)

	var timer *time.Timer
	var timerC <-chan time.Time
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()

	now := time.Now()
	nextRecoverySafety := now.Add(recoveryInterval)
	nextOutboxSafety := now.Add(outboxSafetyInterval)

	for {
		m.mu.RLock()
		stopCh := m.stopCh
		baseCtx := m.baseCtx
		recoveryWake := m.recoveryWake
		outboxWake := m.outboxWake
		hasOutbox := m.stores.Outbox != nil
		m.mu.RUnlock()
		if stopCh == nil || baseCtx == nil || recoveryWake == nil || outboxWake == nil {
			return
		}

		nextWake := nextRecoverySafety
		if hasOutbox && nextOutboxSafety.Before(nextWake) {
			nextWake = nextOutboxSafety
		}

		// Deferred retry timing is durable state and may be earlier than either
		// safety scan. A read failure does not create a tight loop; recovery safety
		// remains the fallback authority.
		if store := m.stores.DeferredDeadlines; store != nil {
			queryCtx, cancel := context.WithTimeout(baseCtx, 5*time.Second)
			due, found, err := store.EarliestDeferredOccurrenceDue(queryCtx, time.Now().UTC())
			cancel()
			if err == nil && found && due.Before(nextWake) {
				nextWake = due
			}
		}

		wait := time.Until(nextWake)
		if wait < 0 {
			wait = 0
		}
		if timer == nil {
			timer = time.NewTimer(wait)
		} else {
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(wait)
		}
		timerC = timer.C

		select {
		case <-stopCh:
			return
		case <-baseCtx.Done():
			return
		case <-recoveryWake:
			m.runRecoveryPass(baseCtx)
		case <-outboxWake:
			if hasOutbox {
				m.drainOutbox(baseCtx)
			}
		case fired := <-timerC:
			utcNow := fired.UTC()
			// A timer firing can represent the deferred occurrence deadline, one
			// or both safety deadlines, or all of them. Recovery is cheap enough to
			// be the convergence owner whenever the nearest durable deadline fires.
			m.runRecoveryPass(baseCtx)
			if !utcNow.Before(nextRecoverySafety.UTC()) {
				nextRecoverySafety = fired.Add(recoveryInterval)
			}
			if hasOutbox && !utcNow.Before(nextOutboxSafety.UTC()) {
				m.drainOutbox(baseCtx)
				nextOutboxSafety = fired.Add(outboxSafetyInterval)
			}
		}
	}
}

func (m *Manager) runRecoveryPass(baseCtx context.Context) {
	passCID := logging.NewCorrelationID()
	m.mu.RLock()
	accepting := m.accepting
	m.mu.RUnlock()
	if !accepting {
		return
	}
	ctx, cancel := context.WithTimeout(baseCtx, recoveryTimeout)
	defer cancel()

	report, err := m.Recover(ctx, recoveryScanLimit)
	if err != nil {
		// Shutdown or cancellation of the parent context is not an operational failure.
		if baseCtx.Err() != nil {
			return
		}
		// If the parent context is still active, any failure (including internal
		// recoveryTimeout deadline exceeded) is an operational failure.
		errMsg := err.Error()
		if len(errMsg) > 256 {
			errMsg = errMsg[:256]
		}
		now := time.Now().UTC()
		m.recoveryMu.Lock()
		m.recoveryDiagnostics.PassCount++
		m.recoveryDiagnostics.FailureCount++
		m.recoveryDiagnostics.LastFailureAt = now
		m.recoveryDiagnostics.LastFailureMessage = errMsg
		m.recoveryMu.Unlock()

		cat, retryable := logging.ClassifyError(err)
		m.getLogger().Warn("job recovery pass failed",
			logging.Component("jobs"),
			logging.Operation("recover"),
			logging.Event("job_recovery_failed"),
			logging.Int("scan_limit", recoveryScanLimit),
			logging.ErrorCategoryField(cat),
			logging.Retryable(retryable),
			logging.Correlation(passCID),
			logging.Error(err),
		)
		return
	}

	now := time.Now().UTC()
	m.recoveryMu.Lock()
	m.recoveryDiagnostics.PassCount++
	m.recoveryDiagnostics.LastSuccessAt = now
	m.recoveryDiagnostics.LastReport = report
	m.recoveryMu.Unlock()
}

func occurrenceTerminal(state OccurrenceState) bool {
	switch state {
	case OccurrenceCompleted, OccurrenceFailed, OccurrenceCancelled:
		return true
	default:
		return false
	}
}

// Recover scans unresolved occurrences and converges each one. Repeated calls converge; limit bounds each scan.
func (m *Manager) Recover(ctx context.Context, limit int) (RecoverReport, error) {
	var report RecoverReport

	var candidates []RecoveryCandidate
	if store := m.stores.RecoveryCandidates; store != nil {
		var err error
		candidates, err = store.ListRecoveryCandidates(ctx, limit)
		if err != nil {
			return report, err
		}
	} else {
		unresolved, err := m.stores.Recovery.ListUnresolvedOccurrences(ctx, limit)
		if err != nil {
			return report, err
		}
		candidates = make([]RecoveryCandidate, 0, len(unresolved))
		for _, occ := range unresolved {
			if occ == nil {
				continue
			}
			candidates = append(candidates, RecoveryCandidate{Occurrence: *occ})
		}
	}

	for i := range candidates {
		candidate := &candidates[i]
		occ := &candidate.Occurrence
		report.Scanned++
		if occ.ReadyAt.After(time.Now().UTC()) {
			// Occurrence is deferred (waiting for FloodWait / durable backoff).
			continue
		}
		m.mu.RLock()
		_, activelyTracked := m.tracked[occ.ID]
		def, found := m.definitions[occ.JobID]
		handler := m.handlers[def.HandlerType]
		m.mu.RUnlock()
		// A tracked occurrence already has exactly one retry worker responsible
		// for observing its current ticket and deciding whether to finalize or
		// create the next attempt. Recovery must never race that owner: doing so
		// can lease two sequential attempts from the same terminal predecessor
		// and exceed the retry budget.
		if activelyTracked {
			report.Stale++
			continue
		}
		if occ.State == OccurrenceReady {
			if !found || !def.Enabled || handler == nil {
				report.Orphaned++
				continue
			}
			if derr := m.driveAttempt(ctx, occ.ID, def, handler, timingOwnedOccurrence(occ)); derr != nil {
				report.Stale++
				continue
			}
			report.Redriven++
			continue
		}
		summary := candidate.Summary
		if summary == nil {
			var err error
			summary, err = m.loadAttemptSummary(ctx, occ.ID)
			if err != nil {
				report.Stale++
				continue
			}
		}
		if summary.OccurrenceState != OccurrenceDispatched {
			report.Stale++
			continue
		}
		latest := &summary.Latest
		switch latest.State {
		case AttemptLeased, AttemptRunning:
			if !latest.LeaseUntil.After(time.Now().UTC()) && m.stores.ExpiredAttempts != nil {
				blocked, err := m.stores.ExpiredAttempts.BlockExpiredAttempt(ctx, occ.ID, latest.ID, latest.LeaseEpoch, time.Now().UTC())
				if err == nil && blocked {
					m.untrackOrWakeTimingOccurrence(occ)
					report.Blocked++
					continue
				}
			}
			report.Stale++
			continue
		case AttemptCompleted, AttemptFailed, AttemptTimedOut, AttemptCancelled, AttemptAbortedBeforeStart, AttemptDeferred:
		default:
			report.Stale++
			continue
		}
		if !found || !def.Enabled || handler == nil {
			report.Orphaned++
			continue
		}
		if latest.State != AttemptDeferred {
			if semantics, typed := persistedAttemptSemantics(*latest); typed && !semantics.ShouldRetry() && !semantics.IsSuccess() {
				if ferr := m.stores.Occurrences.FinalizeOccurrence(ctx, occ.ID, occurrenceStateForSemantics(semantics)); ferr != nil {
					report.Stale++
					continue
				}
				m.untrackOrWakeTimingOccurrence(occ)
				report.Finalized++
				continue
			}
		}
		if latest.State == AttemptDeferred && summary.Deferrals >= maxDeferrals(def.RetryPolicy) {
			if ferr := m.stores.Occurrences.FinalizeOccurrence(ctx, occ.ID, OccurrenceFailed); ferr != nil {
				report.Stale++
				continue
			}
			m.untrackOrWakeTimingOccurrence(occ)
			report.Finalized++
			continue
		}
		retryUses := summary.RetryBudgetUses
		if retryUses >= maxAttempts(def.RetryPolicy) {
			if ferr := m.stores.Occurrences.FinalizeOccurrence(ctx, occ.ID, OccurrenceFailed); ferr != nil {
				report.Stale++
				continue
			}
			m.untrackOrWakeTimingOccurrence(occ)
			report.Finalized++
			continue
		}
		if derr := m.driveAttempt(ctx, occ.ID, def, handler, timingOwnedOccurrence(occ)); derr != nil {
			report.Stale++
			continue
		}
		report.Redriven++
	}
	return report, nil
}
