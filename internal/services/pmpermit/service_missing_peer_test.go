package pmpermit_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/services/pmpermit"
)

func TestPMPermitHandleIncomingPMWithoutPeerUsesStatusBeforeTransport(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  string
		handled bool
	}{
		{name: "approved", status: pmpermit.StatusApproved, handled: false},
		{name: "pending", status: pmpermit.StatusPending, handled: true},
		{name: "blocked", status: pmpermit.StatusBlocked, handled: true},
		{name: "unknown", handled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			repo := setupTestDB(t)
			const senderID int64 = 2002
			if tc.status != "" {
				if err := repo.SetPMStatus(ctx, senderID, tc.status, "test setup", nil); err != nil {
					t.Fatal(err)
				}
			}
			telegram := &mockTelegram{}
			svc := pmpermit.NewService(repo, telegram, 1001, core.NewPermissions(1001, nil), logging.Nop())
			svc.SetWarnCooldown(0)
			handled, err := svc.HandleIncomingPM(ctx, nil, senderID)
			if err != nil || handled != tc.handled {
				t.Fatalf("handled=%v, err=%v; want handled=%v", handled, err, tc.handled)
			}
			if telegram.msgCount != 0 || len(telegram.blockedIDs) != 0 {
				t.Fatalf("nil peer performed transport operations: messages=%d blocks=%v", telegram.msgCount, telegram.blockedIDs)
			}
			rec, err := repo.GetPMRecord(ctx, senderID)
			if err != nil {
				t.Fatal(err)
			}
			if rec != nil && rec.WarnCount != 0 {
				t.Fatalf("nil peer incremented warn count: %d", rec.WarnCount)
			}
		})
	}
}

func TestPMPermitHandleIncomingPMNilPeerExpiredApprovalFailsClosed(t *testing.T) {
	ctx := context.Background()
	repo := setupTestDB(t)
	expired := time.Now().UTC().Add(-time.Minute)
	if err := repo.SetPMStatus(ctx, 2002, pmpermit.StatusApproved, "temporary", &expired); err != nil {
		t.Fatal(err)
	}
	telegram := &mockTelegram{}
	svc := pmpermit.NewService(repo, telegram, 1001, core.NewPermissions(1001, nil), logging.Nop())
	handled, err := svc.HandleIncomingPM(ctx, nil, 2002)
	if err != nil || !handled {
		t.Fatalf("expired approval should be intercepted: handled=%v err=%v", handled, err)
	}
	rec, err := repo.GetPMRecord(ctx, 2002)
	if err != nil || rec == nil || rec.Status != pmpermit.StatusPending {
		t.Fatalf("expired approval not invalidated: %+v err=%v", rec, err)
	}
	if telegram.msgCount != 0 || len(telegram.blockedIDs) != 0 {
		t.Fatal("expired approval attempted transport without a peer")
	}
}

func TestPMPermitHandleIncomingPMNilPeerMissingRepositoryFailsClosed(t *testing.T) {
	svc := pmpermit.NewService(nil, &mockTelegram{}, 1001, core.NewPermissions(1001, nil), logging.Nop())
	handled, err := svc.HandleIncomingPM(context.Background(), nil, 2002)
	if err != nil || !handled {
		t.Fatalf("missing DB unexpectedly granted approval: handled=%v err=%v", handled, err)
	}
}

func TestPMPermitHandleIncomingPMOutcome_PeerValidationAndBranches(t *testing.T) {
	ctx := context.Background()
	repo := setupTestDB(t)
	tgMock := &mockTelegram{}
	svc := pmpermit.NewService(repo, tgMock, 1001, core.NewPermissions(1001, nil), logging.Nop())
	svc.SetMaxWarns(2)
	svc.SetWarnCooldown(5 * time.Second)

	// Nil peer -> OutcomePeerUnavailable, no warn increment.
	res, err := svc.HandleIncomingPMOutcome(ctx, nil, 3001)
	if err != nil || !res.Handled || res.Outcome != pmpermit.OutcomePeerUnavailable || res.Delivery != pmpermit.DeliveryNone {
		t.Fatalf("nil peer: got %+v err=%v", res, err)
	}
	// Missing AccessHash -> OutcomePeerUnavailable, no warn increment.
	res, err = svc.HandleIncomingPMOutcome(ctx, &tg.InputPeerUser{UserID: 3001, AccessHash: 0}, 3001)
	if err != nil || !res.Handled || res.Outcome != pmpermit.OutcomePeerUnavailable {
		t.Fatalf("zero hash: got %+v err=%v", res, err)
	}
	// Zero UserID peer -> OutcomePeerUnavailable.
	res, err = svc.HandleIncomingPMOutcome(ctx, &tg.InputPeerUser{UserID: 0, AccessHash: 123}, 3001)
	if err != nil || !res.Handled || res.Outcome != pmpermit.OutcomePeerUnavailable {
		t.Fatalf("zero user id peer: got %+v err=%v", res, err)
	}
	// Non-user peer -> OutcomePeerUnavailable.
	res, err = svc.HandleIncomingPMOutcome(ctx, &tg.InputPeerChat{ChatID: 3001}, 3001)
	if err != nil || !res.Handled || res.Outcome != pmpermit.OutcomePeerUnavailable {
		t.Fatalf("non-user peer: got %+v err=%v", res, err)
	}
	// Mismatched UserID -> OutcomePeerUnavailable, no warn increment.
	res, err = svc.HandleIncomingPMOutcome(ctx, &tg.InputPeerUser{UserID: 9999, AccessHash: 123}, 3001)
	if err != nil || !res.Handled || res.Outcome != pmpermit.OutcomePeerUnavailable {
		t.Fatalf("mismatched peer: got %+v err=%v", res, err)
	}
	if rec, _ := repo.GetPMRecord(ctx, 3001); rec != nil && rec.WarnCount != 0 {
		t.Fatalf("unresolved peer must not increment warn count, got %d", rec.WarnCount)
	}

	// Valid peer -> OutcomeWarningDelivered, count=1.
	validPeer := &tg.InputPeerUser{UserID: 3001, AccessHash: 555}
	res, err = svc.HandleIncomingPMOutcome(ctx, validPeer, 3001)
	if err != nil || !res.Handled || res.Outcome != pmpermit.OutcomeWarningDelivered {
		t.Fatalf("first valid PM: got %+v err=%v", res, err)
	}

	// Immediate repeat during cooldown -> OutcomeCooldownSuppressed, count stays 1.
	res, err = svc.HandleIncomingPMOutcome(ctx, validPeer, 3001)
	if err != nil || !res.Handled || res.Outcome != pmpermit.OutcomeCooldownSuppressed {
		t.Fatalf("cooldown hit: got %+v err=%v", res, err)
	}
	if rec, _ := repo.GetPMRecord(ctx, 3001); rec == nil || rec.WarnCount != 1 {
		t.Fatalf("cooldown must not increment warn count, got %+v", rec)
	}

	// Disapprove clears stale cooldown so next PM delivers warning (hitting threshold 2 -> blocked).
	if err := svc.ApproveWithPeer(ctx, validPeer, 3001, "ok", 0); err != nil {
		t.Fatal(err)
	}
	// Trigger a warning on another user, disapprove, and verify immediate PM is not suppressed by stale cooldown.
	peer2 := &tg.InputPeerUser{UserID: 3002, AccessHash: 777}
	res, _ = svc.HandleIncomingPMOutcome(ctx, peer2, 3002)
	if res.Outcome != pmpermit.OutcomeWarningDelivered {
		t.Fatalf("expected warning delivered for 3002, got %+v", res)
	}
	if err := svc.ApproveWithPeer(ctx, peer2, 3002, "ok", 0); err != nil {
		t.Fatal(err)
	}
	if err := svc.Disapprove(ctx, 3002); err != nil {
		t.Fatal(err)
	}
	res, _ = svc.HandleIncomingPMOutcome(ctx, peer2, 3002)
	if res.Outcome != pmpermit.OutcomeWarningDelivered {
		t.Fatalf("expected immediate warning after Disapprove (no stale cooldown), got %+v", res)
	}
}

func TestPMPermitDisapproveAndUnblock_StateConsistency(t *testing.T) {
	ctx := context.Background()
	repo := setupTestDB(t)
	tgMock := &mockTelegram{}
	svc := pmpermit.NewService(repo, tgMock, 1001, core.NewPermissions(1001, nil), logging.Nop())
	svc.SetWarnCooldown(time.Hour)

	peer := &tg.InputPeerUser{UserID: 3003, AccessHash: 888}
	// Warn once to populate cooldown, then block.
	_, _ = svc.HandleIncomingPMOutcome(ctx, peer, 3003)
	if err := svc.BlockWithPeer(ctx, peer, 3003, "spam"); err != nil {
		t.Fatal(err)
	}

	// Disapprove must reject blocked users instead of silently setting pending while Telegram stays blocked.
	if err := svc.Disapprove(ctx, 3003); err == nil {
		t.Fatal("expected Disapprove on blocked user to return error")
	}
	if rec, _ := repo.GetPMRecord(ctx, 3003); rec == nil || rec.Status != pmpermit.StatusBlocked {
		t.Fatalf("expected blocked status preserved, got %+v", rec)
	}

	// Unblock clears cooldown and transitions to pending, so next PM gets warning immediately.
	if err := svc.Unblock(ctx, peer, 3003); err != nil {
		t.Fatal(err)
	}
	res, _ := svc.HandleIncomingPMOutcome(ctx, peer, 3003)
	if res.Outcome != pmpermit.OutcomeWarningDelivered {
		t.Fatalf("expected warning delivered after Unblock (cooldown cleared), got %+v", res)
	}

	// Unblock Telegram failure must preserve blocked state.
	_ = svc.BlockWithPeer(ctx, peer, 3003, "spam again")
	failUnblockTG := &failingUnblockTelegram{unblockErr: errors.New("RPC_ERROR")}
	svc2 := pmpermit.NewService(repo, failUnblockTG, 1001, core.NewPermissions(1001, nil), logging.Nop())
	if err := svc2.Unblock(ctx, peer, 3003); err == nil {
		t.Fatal("expected Unblock to fail when Telegram UnblockUser fails")
	}
	if rec, _ := repo.GetPMRecord(ctx, 3003); rec == nil || rec.Status != pmpermit.StatusBlocked {
		t.Fatalf("expected blocked status preserved on Unblock failure, got %+v", rec)
	}
}

type failingUnblockTelegram struct {
	mockTelegram
	unblockErr error
}

func (f *failingUnblockTelegram) UnblockUser(context.Context, tg.InputPeerClass) error {
	return f.unblockErr
}

func TestPMPermitThreshold_DeliveryDimensionAndUnblockMissingPeer(t *testing.T) {
	ctx := context.Background()
	repo := setupTestDB(t)
	failSendTG := &failingSendTelegram{sendErr: errors.New("RPC_SEND_FAIL")}
	svc := pmpermit.NewService(repo, failSendTG, 1001, core.NewPermissions(1001, nil), logging.Nop())
	svc.SetMaxWarns(1)

	peer := &tg.InputPeerUser{UserID: 3004, AccessHash: 999}
	res, err := svc.HandleIncomingPMOutcome(ctx, peer, 3004)
	if err != nil || !res.Handled || res.Outcome != pmpermit.OutcomeWarningThresholdBlocked || res.Delivery != pmpermit.DeliveryFailed {
		t.Fatalf("expected threshold blocked + delivery failed, got %+v err=%v", res, err)
	}

	// Unblock without AccessHash must fail closed when Telegram service is active.
	if err := svc.Unblock(ctx, &tg.InputPeerUser{UserID: 3004}, 3004); err == nil {
		t.Fatal("expected Unblock without AccessHash to fail closed")
	}
	// Unblock with mismatched UserID or non-user peer must fail closed.
	if err := svc.Unblock(ctx, &tg.InputPeerUser{UserID: 9999, AccessHash: 999}, 3004); err == nil {
		t.Fatal("expected Unblock with mismatched UserID to fail closed")
	}
	if err := svc.Unblock(ctx, &tg.InputPeerChannel{ChannelID: 3004, AccessHash: 999}, 3004); err == nil {
		t.Fatal("expected Unblock with non-user peer to fail closed")
	}
	if rec, _ := repo.GetPMRecord(ctx, 3004); rec == nil || rec.Status != pmpermit.StatusBlocked {
		t.Fatalf("expected blocked status preserved, got %+v", rec)
	}
}

type failingSetStatusRepo struct {
	*mockRepo
	setErr error
}

func (r *failingSetStatusRepo) SetPMStatus(context.Context, int64, string, string, *time.Time) error {
	return r.setErr
}

func TestPMPermitThreshold_DeliveryNoneOnBlockStateFailure(t *testing.T) {
	ctx := context.Background()
	base := setupTestDB(t)
	repo := &failingSetStatusRepo{mockRepo: base, setErr: errors.New("db write error")}
	svc := pmpermit.NewService(repo, &mockTelegram{}, 1001, core.NewPermissions(1001, nil), logging.Nop())
	svc.SetMaxWarns(1)

	peer := &tg.InputPeerUser{UserID: 3007, AccessHash: 999}
	res, err := svc.HandleIncomingPMOutcome(ctx, peer, 3007)
	if err != nil || !res.Handled || res.Outcome != pmpermit.OutcomeStateFailure || res.Delivery != pmpermit.DeliveryNone {
		t.Fatalf("expected OutcomeStateFailure + DeliveryNone when block SetPMStatus fails, got %+v err=%v", res, err)
	}
}

type failingResetWarnRepo struct {
	*mockRepo
	resetErr error
}

func (r *failingResetWarnRepo) ResetPMWarn(context.Context, int64) error {
	return r.resetErr
}

func TestPMPermitDisapprove_ResetWarnFailureReturnsError(t *testing.T) {
	ctx := context.Background()
	base := setupTestDB(t)
	repo := &failingResetWarnRepo{mockRepo: base, resetErr: errors.New("db write error")}
	svc := pmpermit.NewService(repo, &mockTelegram{}, 1001, core.NewPermissions(1001, nil), logging.Nop())

	peer := &tg.InputPeerUser{UserID: 3005, AccessHash: 111}
	if err := svc.ApproveWithPeer(ctx, peer, 3005, "ok", 0); err != nil {
		t.Fatal(err)
	}
	if err := svc.Disapprove(ctx, 3005); err == nil {
		t.Fatal("expected Disapprove to return error when ResetPMWarn fails")
	}
	rec, recErr := repo.GetPMRecord(ctx, 3005)
	if recErr != nil || rec == nil || rec.Status != pmpermit.StatusApproved {
		t.Fatalf("expected StatusApproved preserved on ResetPMWarn failure (no partial mutation), got %+v err=%v", rec, recErr)
	}
	if ok, _ := svc.IsApproved(ctx, 3005); !ok {
		t.Fatal("expected IsApproved to remain true on ResetPMWarn failure")
	}
}

type concurrentSafeTelegram struct {
	core.MockTelegramServicer
	msgCount atomic.Int64
}

func (c *concurrentSafeTelegram) SendMessage(_ context.Context, _ tg.InputPeerClass, text string) (*tg.Message, error) {
	id := int(c.msgCount.Add(1))
	return &tg.Message{ID: id, Message: text}, nil
}

type failingIncrementRepo struct {
	*mockRepo
	incErr error
}

func (r *failingIncrementRepo) IncrementPMWarn(context.Context, int64) (int, error) {
	return 0, r.incErr
}

func TestPMPermitCooldown_ConcurrentCapacitySaturationRace(t *testing.T) {
	ctx := context.Background()
	repo := setupTestDB(t)
	tgMock := &concurrentSafeTelegram{}
	svc := pmpermit.NewService(repo, tgMock, 1001, core.NewPermissions(1001, nil), logging.Nop())
	svc.SetWarnCooldown(time.Hour)
	svc.SetMaxWarns(10)

	const workers = 16
	const perWorker = 160 // 2560 > 2048 maxPMPermitCooldownUsers
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for i := 0; i < perWorker; i++ {
				uid := int64(10000 + workerID*perWorker + i)
				peer := &tg.InputPeerUser{UserID: uid, AccessHash: 1}
				res, err := svc.HandleIncomingPMOutcome(ctx, peer, uid)
				if err != nil || !res.Handled {
					t.Errorf("uid %d: handled=%v err=%v", uid, res.Handled, err)
					return
				}
			}
		}(w)
	}
	wg.Wait()

	pending, _, _, err := repo.CountPMRecords(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if pending > 2048 {
		t.Fatalf("cooldown saturation allowed %d > 2048 DB increments", pending)
	}
}

func TestPMPermitCooldown_RollbackOnIncrementFailure(t *testing.T) {
	ctx := context.Background()
	base := setupTestDB(t)
	repo := &failingIncrementRepo{mockRepo: base, incErr: errors.New("db write error")}
	tgMock := &concurrentSafeTelegram{}
	svc := pmpermit.NewService(repo, tgMock, 1001, core.NewPermissions(1001, nil), logging.Nop())
	svc.SetWarnCooldown(time.Hour)

	peer := &tg.InputPeerUser{UserID: 3006, AccessHash: 123}
	res, err := svc.HandleIncomingPMOutcome(ctx, peer, 3006)
	if err != nil || !res.Handled || res.Outcome != pmpermit.OutcomeStateFailure {
		t.Fatalf("expected OutcomeStateFailure on IncrementPMWarn error, got %+v err=%v", res, err)
	}

	// Once DB recovers, the user must NOT be suppressed by a rolled-back cooldown reservation.
	repo.incErr = nil
	res, err = svc.HandleIncomingPMOutcome(ctx, peer, 3006)
	if err != nil || !res.Handled || res.Outcome != pmpermit.OutcomeWarningDelivered {
		t.Fatalf("expected OutcomeWarningDelivered after rollback and DB recovery, got %+v err=%v", res, err)
	}
}
