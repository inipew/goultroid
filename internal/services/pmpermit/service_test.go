package pmpermit_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/services/pmpermit"
)

type mockRepo struct {
	mu      sync.Mutex
	records map[int64]*pmpermit.PMPermitRecord
	warnIDs map[int64][]int
}

func newMockRepo() *mockRepo {
	return &mockRepo{
		records: make(map[int64]*pmpermit.PMPermitRecord),
		warnIDs: make(map[int64][]int),
	}
}

func (m *mockRepo) GetPMRecord(ctx context.Context, userID int64) (*pmpermit.PMPermitRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[userID]
	if !ok {
		return nil, nil
	}
	cp := *rec
	return &cp, nil
}

func (m *mockRepo) SetPMStatus(ctx context.Context, userID int64, status string, reason string, expiresAt *time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[userID]
	now := time.Now().UTC()
	if !ok {
		rec = &pmpermit.PMPermitRecord{
			UserID:      userID,
			FirstSeenAt: now,
		}
		m.records[userID] = rec
	}
	rec.Status = status
	rec.Reason = reason
	rec.ExpiresAt = expiresAt
	rec.LastSeenAt = now
	return nil
}

func (m *mockRepo) IncrementPMWarn(ctx context.Context, userID int64) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.records[userID]
	now := time.Now().UTC()
	if !ok {
		rec = &pmpermit.PMPermitRecord{
			UserID:      userID,
			Status:      pmpermit.StatusPending,
			FirstSeenAt: now,
		}
		m.records[userID] = rec
	}
	rec.WarnCount++
	rec.LastSeenAt = now
	return rec.WarnCount, nil
}

func (m *mockRepo) ResetPMWarn(ctx context.Context, userID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec, ok := m.records[userID]; ok {
		rec.WarnCount = 0
	}
	return nil
}

func (m *mockRepo) GetWarnMsgIDs(ctx context.Context, userID int64) ([]int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]int(nil), m.warnIDs[userID]...), nil
}

func (m *mockRepo) AddWarnMsgID(ctx context.Context, userID int64, msgID int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.warnIDs[userID] = append(m.warnIDs[userID], msgID)
	return nil
}

func (m *mockRepo) ClearWarnMsgIDs(ctx context.Context, userID int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.warnIDs, userID)
	return nil
}

func (m *mockRepo) ListPMRecords(ctx context.Context, status string, limit, offset int) ([]*pmpermit.PMPermitRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var res []*pmpermit.PMPermitRecord
	for _, rec := range m.records {
		if status == "" || rec.Status == status {
			cp := *rec
			res = append(res, &cp)
		}
	}
	return res, nil
}

func (m *mockRepo) CountPMRecords(ctx context.Context) (pending, approved, blocked int, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rec := range m.records {
		switch rec.Status {
		case pmpermit.StatusPending:
			pending++
		case pmpermit.StatusApproved:
			approved++
		case pmpermit.StatusBlocked:
			blocked++
		}
	}
	return pending, approved, blocked, nil
}

type mockTelegram struct {
	core.MockTelegramServicer
	lastMessage  string
	msgCount     int
	deletedIDs   []int
	blockedIDs   []int64
	unblockedIDs []int64
}

func (m *mockTelegram) SendMessage(ctx context.Context, peer tg.InputPeerClass, text string) (*tg.Message, error) {
	m.lastMessage = text
	m.msgCount++
	return &tg.Message{ID: m.msgCount, Message: text}, nil
}

func (m *mockTelegram) DeleteMessage(ctx context.Context, peer tg.InputPeerClass, msgIDs []int) error {
	m.deletedIDs = append(m.deletedIDs, msgIDs...)
	return nil
}

func (m *mockTelegram) BlockUser(ctx context.Context, peer tg.InputPeerClass) error {
	if u, ok := peer.(*tg.InputPeerUser); ok {
		m.blockedIDs = append(m.blockedIDs, u.UserID)
	}
	return nil
}

func (m *mockTelegram) UnblockUser(ctx context.Context, peer tg.InputPeerClass) error {
	if u, ok := peer.(*tg.InputPeerUser); ok {
		m.unblockedIDs = append(m.unblockedIDs, u.UserID)
	}
	return nil
}

func setupTestDB(t *testing.T) *mockRepo {
	t.Helper()
	return newMockRepo()
}

func TestPMPermit_Bypass(t *testing.T) {
	db := setupTestDB(t)
	perms := core.NewPermissions(12345, []int64{99999})
	svc := pmpermit.NewService(db, nil, 12345, perms, logging.Nop())

	ctx := context.Background()

	// Owner bypass
	approved, err := svc.IsApproved(ctx, 12345)
	if err != nil || !approved {
		t.Errorf("expected owner to be approved, got %v (err=%v)", approved, err)
	}

	// Sudo bypass
	approved, err = svc.IsApproved(ctx, 99999)
	if err != nil || !approved {
		t.Errorf("expected sudo user to be approved, got %v (err=%v)", approved, err)
	}

	// Random unapproved user
	approved, err = svc.IsApproved(ctx, 55555)
	if err != nil || approved {
		t.Errorf("expected random user to NOT be approved, got %v (err=%v)", approved, err)
	}
}

func TestPMPermit_ApproveAndExpire(t *testing.T) {
	db := setupTestDB(t)
	perms := core.NewPermissions(12345, nil)
	svc := pmpermit.NewService(db, nil, 12345, perms, logging.Nop())

	ctx := context.Background()
	targetUser := int64(77777)

	// 1. Approve indefinitely
	if err := svc.Approve(ctx, targetUser, "friend", 0); err != nil {
		t.Fatalf("Approve failed: %v", err)
	}
	approved, _ := svc.IsApproved(ctx, targetUser)
	if !approved {
		t.Errorf("expected approved true")
	}

	// 2. Disapprove
	if err := svc.Disapprove(ctx, targetUser); err != nil {
		t.Fatalf("Disapprove failed: %v", err)
	}
	approved, _ = svc.IsApproved(ctx, targetUser)
	if approved {
		t.Errorf("expected approved false after disapprove")
	}

	// 3. Approve with expired duration
	if err := svc.Approve(ctx, targetUser, "temp", -time.Minute); err != nil {
		t.Fatalf("Approve with negative duration failed: %v", err)
	}
	approved, _ = svc.IsApproved(ctx, targetUser)
	if approved {
		t.Errorf("expected expired approval to return false")
	}
}

func TestPMPermit_HandleIncomingPM(t *testing.T) {
	db := setupTestDB(t)
	mockTG := &mockTelegram{}
	perms := core.NewPermissions(12345, nil)
	svc := pmpermit.NewService(db, mockTG, 12345, perms, logging.Nop())
	svc.SetMaxWarns(3)
	svc.SetWarnCooldown(0)

	ctx := context.Background()
	sender := int64(88888)
	peer := &tg.InputPeerUser{UserID: sender, AccessHash: 123}

	// 1st unapproved message -> warning 1
	handled, err := svc.HandleIncomingPM(ctx, peer, sender)
	if err != nil || !handled {
		t.Fatalf("expected handled true, got %v, err=%v", handled, err)
	}
	if mockTG.msgCount != 1 {
		t.Errorf("expected 1 warning message sent, got %d", mockTG.msgCount)
	}
	if !strings.Contains(mockTG.lastMessage, "Warning 1/3") || !strings.Contains(mockTG.lastMessage, "2 remaining before block") {
		t.Errorf("unexpected first warning template output: %q", mockTG.lastMessage)
	}

	// 2nd unapproved message -> warning 2
	handled, _ = svc.HandleIncomingPM(ctx, peer, sender)
	if !handled || mockTG.msgCount != 2 {
		t.Errorf("expected warning 2, got msgCount %d", mockTG.msgCount)
	}

	// 3rd unapproved message -> limit reached & blocked
	handled, _ = svc.HandleIncomingPM(ctx, peer, sender)
	if !handled || mockTG.msgCount != 3 {
		t.Errorf("expected block notice on 3rd warning, got msgCount %d", mockTG.msgCount)
	}
	if !strings.Contains(mockTG.lastMessage, "PM Permit Limit Reached") {
		t.Errorf("unexpected limit template output: %q", mockTG.lastMessage)
	}

	rec, err := db.GetPMRecord(ctx, sender)
	if err != nil || rec == nil || rec.Status != pmpermit.StatusBlocked {
		t.Errorf("expected user to be blocked in database, got %+v", rec)
	}
}

func TestPMPermit_DeleteWarnMessagesOnApprove(t *testing.T) {
	db := setupTestDB(t)
	mockTG := &mockTelegram{}
	perms := core.NewPermissions(12345, nil)
	svc := pmpermit.NewService(db, mockTG, 12345, perms, logging.Nop())
	svc.SetMaxWarns(4)
	svc.SetWarnCooldown(0)

	ctx := context.Background()
	sender := int64(66666)
	peer := &tg.InputPeerUser{UserID: sender, AccessHash: 123}

	// Send 2 unapproved incoming messages, creating 2 warnings
	_, _ = svc.HandleIncomingPM(ctx, peer, sender)
	_, _ = svc.HandleIncomingPM(ctx, peer, sender)

	if mockTG.msgCount != 2 {
		t.Fatalf("expected 2 warning messages sent, got %d", mockTG.msgCount)
	}

	// Now approve the user
	if err := svc.ApproveWithPeer(ctx, peer, sender, "verified", 0); err != nil {
		t.Fatalf("Approve failed: %v", err)
	}

	// Verify that warning messages were deleted
	if len(mockTG.deletedIDs) < 2 {
		t.Errorf("expected at least 2 messages deleted, got %d (%v)", len(mockTG.deletedIDs), mockTG.deletedIDs)
	}

	// Verify DB warn_msg_ids is cleared
	ids, err := db.GetWarnMsgIDs(ctx, sender)
	if err != nil || len(ids) != 0 {
		t.Errorf("expected DB warn_msg_ids to be empty, got %v (err=%v)", ids, err)
	}
}

func TestPMPermit_AutoApproveOutgoing_CleansWarningsAndUnblocks(t *testing.T) {
	db := setupTestDB(t)
	mockTG := &mockTelegram{}
	perms := core.NewPermissions(12345, nil)
	svc := pmpermit.NewService(db, mockTG, 12345, perms, logging.Nop())
	svc.SetMaxWarns(2)
	svc.SetWarnCooldown(0)

	ctx := context.Background()
	user := int64(54321)
	peer := &tg.InputPeerUser{UserID: user, AccessHash: 123}

	// User sends 2 messages and gets blocked
	_, _ = svc.HandleIncomingPM(ctx, peer, user)
	_, _ = svc.HandleIncomingPM(ctx, peer, user)

	// User is blocked
	rec, _ := db.GetPMRecord(ctx, user)
	if rec == nil || rec.Status != pmpermit.StatusBlocked {
		t.Fatalf("expected user to be blocked")
	}

	// Now owner sends outgoing message to user -> AutoApproveOutgoing
	if err := svc.AutoApproveOutgoing(ctx, peer, user); err != nil {
		t.Fatalf("AutoApproveOutgoing failed: %v", err)
	}

	// Check approved
	approved, _ := svc.IsApproved(ctx, user)
	if !approved {
		t.Errorf("expected user to be approved after outgoing chat")
	}

	// Check UnblockUser was called
	foundUnblock := false
	for _, id := range mockTG.unblockedIDs {
		if id == user {
			foundUnblock = true
			break
		}
	}
	if !foundUnblock {
		t.Errorf("expected UnblockUser to be called for %d, got %v", user, mockTG.unblockedIDs)
	}
}

func TestPMPermit_BlockUser_MTProto(t *testing.T) {
	db := setupTestDB(t)
	mockTG := &mockTelegram{}
	perms := core.NewPermissions(12345, nil)
	svc := pmpermit.NewService(db, mockTG, 12345, perms, logging.Nop())
	svc.SetMaxWarns(1)

	ctx := context.Background()
	spammer := int64(111222)
	peer := &tg.InputPeerUser{UserID: spammer, AccessHash: 123}

	// 1 message reaches maxWarns=1 -> blocked via MTProto
	_, _ = svc.HandleIncomingPM(ctx, peer, spammer)

	foundBlock := false
	for _, id := range mockTG.blockedIDs {
		if id == spammer {
			foundBlock = true
			break
		}
	}
	if !foundBlock {
		t.Errorf("expected BlockUser (MTProto) to be called for %d, got %v", spammer, mockTG.blockedIDs)
	}
}

func TestPMPermit_DisapproveResetsWarnCount(t *testing.T) {
	db := setupTestDB(t)
	perms := core.NewPermissions(12345, nil)
	svc := pmpermit.NewService(db, nil, 12345, perms, logging.Nop())

	ctx := context.Background()
	user := int64(9999)

	// User has 2 warns
	_, _ = db.IncrementPMWarn(ctx, user)
	_, _ = db.IncrementPMWarn(ctx, user)
	rec, _ := db.GetPMRecord(ctx, user)
	if rec.WarnCount != 2 {
		t.Fatalf("expected warn count 2, got %d", rec.WarnCount)
	}

	// Disapprove user
	if err := svc.Disapprove(ctx, user); err != nil {
		t.Fatalf("Disapprove failed: %v", err)
	}

	// Verify warn count is reset to 0
	rec, _ = db.GetPMRecord(ctx, user)
	if rec.WarnCount != 0 {
		t.Errorf("expected warn count to be reset to 0 after disapprove, got %d", rec.WarnCount)
	}
	if rec.Status != pmpermit.StatusPending {
		t.Errorf("expected status pending, got %s", rec.Status)
	}
}

func TestPMPermit_SilentDropOnBlocked(t *testing.T) {
	db := setupTestDB(t)
	mockTG := &mockTelegram{}
	perms := core.NewPermissions(12345, nil)
	svc := pmpermit.NewService(db, mockTG, 12345, perms, logging.Nop())
	svc.SetWarnCooldown(0)

	ctx := context.Background()
	user := int64(77777)
	peer := &tg.InputPeerUser{UserID: user, AccessHash: 123}

	// Explicitly block user
	_ = svc.Block(ctx, user, "bad actor")
	initialMsgs := mockTG.msgCount

	// Blocked user sends another message -> must be silently dropped (handled=true, no reply)
	handled, err := svc.HandleIncomingPM(ctx, peer, user)
	if err != nil || !handled {
		t.Fatalf("expected handled true on blocked user, got %v (err=%v)", handled, err)
	}
	if mockTG.msgCount != initialMsgs {
		t.Errorf("expected 0 reply messages sent to blocked user, got %d", mockTG.msgCount-initialMsgs)
	}
}

func TestPMPermit_ActorBypass(t *testing.T) {
	db := setupTestDB(t)
	mockTG := &mockTelegram{}
	perms := core.NewPermissions(12345, nil)
	svc := pmpermit.NewService(db, mockTG, 12345, perms, logging.Nop())
	svc.SetWarnCooldown(0)

	ctx := context.Background()

	// 1. Bot bypass
	botID := int64(1001)
	handled, err := svc.HandleIncomingPM(ctx, &tg.InputPeerUser{UserID: botID}, botID, pmpermit.PMActor{
		UserID: botID,
		IsBot:  true,
	})
	if err != nil || handled {
		t.Errorf("expected bot to bypass pmpermit (handled=false), got %v", handled)
	}

	// 2. Verified user bypass
	verifiedID := int64(1002)
	handled, err = svc.HandleIncomingPM(ctx, &tg.InputPeerUser{UserID: verifiedID}, verifiedID, pmpermit.PMActor{
		UserID:   verifiedID,
		Verified: true,
	})
	if err != nil || handled {
		t.Errorf("expected verified user to bypass pmpermit (handled=false), got %v", handled)
	}

	// 3. Self bypass
	selfID := int64(12345)
	handled, err = svc.HandleIncomingPM(ctx, &tg.InputPeerUser{UserID: selfID}, selfID, pmpermit.PMActor{
		UserID: selfID,
		IsSelf: true,
	})
	if err != nil || handled {
		t.Errorf("expected self to bypass pmpermit (handled=false), got %v", handled)
	}
}

func TestPMPermit_WarnCooldown_Burst(t *testing.T) {
	db := setupTestDB(t)
	mockTG := &mockTelegram{}
	perms := core.NewPermissions(12345, nil)
	svc := pmpermit.NewService(db, mockTG, 12345, perms, logging.Nop())
	svc.SetMaxWarns(4)
	svc.SetWarnCooldown(500 * time.Millisecond) // 500ms cooldown

	ctx := context.Background()
	user := int64(333444)
	peer := &tg.InputPeerUser{UserID: user, AccessHash: 123}

	// Message 1: triggers warning 1
	handled, _ := svc.HandleIncomingPM(ctx, peer, user)
	if !handled || mockTG.msgCount != 1 {
		t.Fatalf("expected msg 1 to send warning, got count=%d", mockTG.msgCount)
	}

	// Message 2 immediate burst (in cooldown): silently dropped, does NOT trigger warning 2
	handled, _ = svc.HandleIncomingPM(ctx, peer, user)
	if !handled || mockTG.msgCount != 1 {
		t.Fatalf("expected burst msg 2 to be in cooldown, got count=%d", mockTG.msgCount)
	}

	// Wait for cooldown to expire
	time.Sleep(550 * time.Millisecond)

	// Message 3: triggers warning 2
	handled, _ = svc.HandleIncomingPM(ctx, peer, user)
	if !handled || mockTG.msgCount != 2 {
		t.Fatalf("expected msg 3 to send warning 2, got count=%d", mockTG.msgCount)
	}
}

func TestPMPermit_UnblockAndStats(t *testing.T) {
	db := setupTestDB(t)
	mockTG := &mockTelegram{}
	perms := core.NewPermissions(12345, nil)
	svc := pmpermit.NewService(db, mockTG, 12345, perms, logging.Nop())
	svc.SetWarnCooldown(0)

	ctx := context.Background()
	userA := int64(111)
	userB := int64(222)
	userC := int64(333)

	userBPeer := &tg.InputPeerUser{UserID: userB, AccessHash: 123}
	_ = svc.ApproveWithPeer(ctx, &tg.InputPeerUser{UserID: userA, AccessHash: 123}, userA, "friend", 0)
	_ = svc.BlockWithPeer(ctx, userBPeer, userB, "spam")
	_, _ = db.IncrementPMWarn(ctx, userC)

	pending, approved, blocked, err := svc.GetStats(ctx)
	if err != nil {
		t.Fatalf("GetStats failed: %v", err)
	}
	if approved != 1 || blocked != 1 || pending != 1 {
		t.Errorf("expected stats 1/1/1, got pending=%d, approved=%d, blocked=%d", pending, approved, blocked)
	}

	apprList, _ := svc.ListApproved(ctx, 10, 0)
	if len(apprList) != 1 || apprList[0].UserID != userA {
		t.Errorf("expected approved userA in list, got %v", apprList)
	}

	// Unblock userB
	if err := svc.Unblock(ctx, userBPeer, userB); err != nil {
		t.Fatalf("Unblock failed: %v", err)
	}
	rec, _ := db.GetPMRecord(ctx, userB)
	if rec == nil || rec.Status != pmpermit.StatusPending {
		t.Errorf("expected userB status pending after unblock, got %+v", rec)
	}
}

func TestPMPermit_EventBus(t *testing.T) {
	db := setupTestDB(t)
	mockTG := &mockTelegram{}
	perms := core.NewPermissions(12345, nil)
	svc := pmpermit.NewService(db, mockTG, 12345, perms, logging.Nop())
	svc.SetWarnCooldown(0)

	bus := core.NewEventBus()
	if err := bus.Start(context.Background()); err != nil {
		t.Fatalf("start event bus: %v", err)
	}
	defer bus.Close()
	svc.SetEventBus(bus)

	var lastAction string
	var lastUserID int64
	var mu sync.Mutex
	bus.Subscribe(core.EventTypePMPermit, func(evt core.Event) {
		mu.Lock()
		defer mu.Unlock()
		if pmEvt, ok := evt.(*core.PMPermitEvent); ok {
			lastAction = pmEvt.Action
			lastUserID = pmEvt.UserID
		}
	})

	ctx := context.Background()
	_ = svc.ApproveWithPeer(ctx, &tg.InputPeerUser{UserID: 9988, AccessHash: 123}, 9988, "test", 0)

	for i := 0; i < 20; i++ {
		mu.Lock()
		act := lastAction
		mu.Unlock()
		if act == "approve" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if lastAction != "approve" || lastUserID != 9988 {
		t.Errorf("expected event approve for 9988, got action=%s, user=%d", lastAction, lastUserID)
	}
}

type failingBlockTelegram struct {
	mockTelegram
	blockErr error
}

func (f *failingBlockTelegram) BlockUser(ctx context.Context, peer tg.InputPeerClass) error {
	return f.blockErr
}

func TestPMPermit_HandleIncomingPM_ThresholdBlockPropagatesWarnCount(t *testing.T) {
	repo := setupTestDB(t)
	tgMock := &mockTelegram{}
	svc := pmpermit.NewService(repo, tgMock, 100, nil, logging.Nop())
	svc.SetEnabled(true)
	svc.SetMaxWarns(2)
	svc.SetWarnCooldown(0)

	bus := core.NewEventBus()
	if err := bus.Start(context.Background()); err != nil {
		t.Fatalf("start event bus: %v", err)
	}
	defer bus.Close()
	svc.SetEventBus(bus)

	events := make(chan *core.PMPermitEvent, 4)
	unsub := bus.Subscribe(core.EventTypePMPermit, func(evt core.Event) {
		if pmEvt, ok := evt.(*core.PMPermitEvent); ok {
			events <- pmEvt
		}
	})
	defer unsub()

	ctx := context.Background()
	peer := &tg.InputPeerUser{UserID: 5551, AccessHash: 99}

	if handled, err := svc.HandleIncomingPM(ctx, peer, 5551); err != nil || !handled {
		t.Fatalf("first HandleIncomingPM: handled=%v err=%v", handled, err)
	}
	var e1, e2 *core.PMPermitEvent
	select {
	case e1 = <-events:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first PMPermitEvent")
	}
	if handled, err := svc.HandleIncomingPM(ctx, peer, 5551); err != nil || !handled {
		t.Fatalf("second HandleIncomingPM: handled=%v err=%v", handled, err)
	}
	select {
	case e2 = <-events:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for threshold block PMPermitEvent")
	}

	if e1.Action != "warn" || e1.State != "pending" || e1.WarnCount != 1 || e1.MaxWarns != 2 {
		t.Fatalf("unexpected first event: %+v", e1)
	}
	if e2.Action != "block" || e2.State != "blocked" || e2.WarnCount != 2 || e2.MaxWarns != 2 || e2.Reason != "warning_threshold" {
		t.Fatalf("unexpected threshold block event: %+v", e2)
	}
}

func TestPMPermit_BlockWithPeer_TelegramFailureKeepsDurableBlockedState(t *testing.T) {
	repo := setupTestDB(t)
	tgMock := &failingBlockTelegram{blockErr: errors.New("rpc timeout secret=tok123")}
	svc := pmpermit.NewService(repo, tgMock, 100, nil, logging.Nop())

	bus := core.NewEventBus()
	if err := bus.Start(context.Background()); err != nil {
		t.Fatalf("start event bus: %v", err)
	}
	defer bus.Close()
	svc.SetEventBus(bus)

	events := make(chan *core.PMPermitEvent, 2)
	unsub := bus.Subscribe(core.EventTypePMPermit, func(evt core.Event) {
		if pmEvt, ok := evt.(*core.PMPermitEvent); ok {
			events <- pmEvt
		}
	})
	defer unsub()

	ctx := context.Background()
	peer := &tg.InputPeerUser{UserID: 5552, AccessHash: 99}
	err := svc.BlockWithPeer(ctx, peer, 5552, "spam")
	if err == nil {
		t.Fatal("expected BlockWithPeer error when BlockUser fails")
	}

	rec, recErr := repo.GetPMRecord(ctx, 5552)
	if recErr != nil || rec == nil || rec.Status != pmpermit.StatusBlocked {
		t.Fatalf("expected durable status blocked in repo, got %+v (err=%v)", rec, recErr)
	}

	select {
	case evt := <-events:
		if evt.Action != "block" || evt.State != "blocked" || evt.Success || evt.Error != "operation_failed" || evt.WarnCount != 0 {
			t.Fatalf("unexpected failed block event: %+v", evt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for failed block event")
	}
}

type failingSendTelegram struct {
	mockTelegram
	sendErr error
}

func (f *failingSendTelegram) SendMessage(ctx context.Context, peer tg.InputPeerClass, text string) (*tg.Message, error) {
	return nil, f.sendErr
}

func TestPMPermit_HandleIncomingPM_WarnSendFailureReportsFailedOutcome(t *testing.T) {
	repo := setupTestDB(t)
	tgMock := &failingSendTelegram{sendErr: errors.New("PEER_FLOOD secret=tok999")}
	svc := pmpermit.NewService(repo, tgMock, 100, nil, logging.Nop())
	svc.SetEnabled(true)
	svc.SetMaxWarns(4)
	svc.SetWarnCooldown(0)

	bus := core.NewEventBus()
	if err := bus.Start(context.Background()); err != nil {
		t.Fatalf("start event bus: %v", err)
	}
	defer bus.Close()
	svc.SetEventBus(bus)

	events := make(chan *core.PMPermitEvent, 2)
	unsub := bus.Subscribe(core.EventTypePMPermit, func(evt core.Event) {
		if pmEvt, ok := evt.(*core.PMPermitEvent); ok {
			events <- pmEvt
		}
	})
	defer unsub()

	ctx := context.Background()
	peer := &tg.InputPeerUser{UserID: 5553, AccessHash: 99}
	handled, err := svc.HandleIncomingPM(ctx, peer, 5553)
	if err != nil || !handled {
		t.Fatalf("HandleIncomingPM: handled=%v err=%v", handled, err)
	}

	select {
	case evt := <-events:
		if evt.Action != "warn" || evt.State != "pending" || evt.WarnCount != 1 || evt.MaxWarns != 4 || evt.Success || evt.Error != "operation_failed" {
			t.Fatalf("unexpected failed warn event: %+v", evt)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for failed warn event")
	}

	rec, recErr := repo.GetPMRecord(ctx, 5553)
	if recErr != nil || rec == nil || rec.WarnCount != 1 {
		t.Fatalf("expected repo WarnCount=1 after warn send failure, got %+v (err=%v)", rec, recErr)
	}
}

func TestPMPermit_ManualWarn_IncrementsBypassesCooldownAndBlocksAtThreshold(t *testing.T) {
	repo := setupTestDB(t)
	tgMock := &mockTelegram{}
	svc := pmpermit.NewService(repo, tgMock, 100, nil, logging.Nop())
	svc.SetEnabled(true)
	svc.SetMaxWarns(3)
	svc.SetWarnCooldown(time.Hour)

	ctx := context.Background()
	peer := &tg.InputPeerUser{UserID: 5560, AccessHash: 99}

	res1, err := svc.ManualWarn(ctx, peer, 5560)
	if err != nil || res1.WarnCount != 1 || res1.MaxWarns != 3 || res1.Blocked {
		t.Fatalf("first ManualWarn: res=%+v err=%v", res1, err)
	}
	res2, err := svc.ManualWarn(ctx, peer, 5560)
	if err != nil || res2.WarnCount != 2 || res2.Blocked {
		t.Fatalf("second ManualWarn (must bypass cooldown): res=%+v err=%v", res2, err)
	}
	res3, err := svc.ManualWarn(ctx, peer, 5560)
	if err != nil || res3.WarnCount != 3 || !res3.Blocked {
		t.Fatalf("third ManualWarn (must block at threshold): res=%+v err=%v", res3, err)
	}
	rec, err := repo.GetPMRecord(ctx, 5560)
	if err != nil || rec == nil || rec.Status != pmpermit.StatusBlocked || rec.WarnCount != 3 {
		t.Fatalf("expected blocked record with 3 warns, got %+v (err=%v)", rec, err)
	}
}

func TestPMPermit_ManualWarn_FailClosedOnUnresolvedPeerAndSendFailure(t *testing.T) {
	repo := setupTestDB(t)
	tgMock := &failingSendTelegram{sendErr: errors.New("PEER_FLOOD")}
	svc := pmpermit.NewService(repo, tgMock, 100, nil, logging.Nop())
	svc.SetMaxWarns(3)

	ctx := context.Background()
	if _, err := svc.ManualWarn(ctx, &tg.InputPeerUser{UserID: 5561}, 5561); err == nil {
		t.Fatal("expected ManualWarn to fail closed on peer without AccessHash")
	}
	if rec, _ := repo.GetPMRecord(ctx, 5561); rec != nil && rec.WarnCount != 0 {
		t.Fatalf("expected 0 warns when peer unresolved, got %d", rec.WarnCount)
	}

	peer := &tg.InputPeerUser{UserID: 5561, AccessHash: 77}
	if _, err := svc.ManualWarn(ctx, peer, 5561); err == nil {
		t.Fatal("expected ManualWarn error on SendMessage failure")
	}
}
