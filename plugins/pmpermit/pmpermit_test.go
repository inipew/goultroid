package pmpermit_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/database"
	"github.com/inipew/goultroid/internal/logging"
	pmpermitSvc "github.com/inipew/goultroid/internal/services/pmpermit"
	"github.com/inipew/goultroid/internal/settings"
	"github.com/inipew/goultroid/internal/telegram"
	"github.com/inipew/goultroid/plugins/pmpermit"
)

func handleMessageEvent(p *pmpermit.Plugin, ctx context.Context, e tg.Entities, msg *tg.Message, isCmd bool, cmdName string) error {
	return p.HandleMessageEvent(ctx, telegram.NormalizeMessageEnvelope(e, msg, isCmd, cmdName, 0))
}

type mockTelegram struct {
	core.MockTelegramServicer
	sentText      string
	edited        string
	botSentIDs    map[int]bool
	botSentPeerID int64
}

func (m *mockTelegram) SendMessage(ctx context.Context, peer tg.InputPeerClass, text string) (*tg.Message, error) {
	m.sentText = text
	return &tg.Message{ID: 1, Message: text}, nil
}

func (m *mockTelegram) EditMessage(ctx context.Context, peer tg.InputPeerClass, msgID int, text string) error {
	m.edited = text
	return nil
}

func (m *mockTelegram) IsBotSent(msgID int) bool {
	if m.botSentIDs != nil && m.botSentIDs[msgID] {
		return true
	}
	return false
}

func (m *mockTelegram) IsBotSentForPeer(peer tg.PeerClass, msgID int, selfID int64) bool {
	p, ok := peer.(*tg.PeerUser)
	return ok && p != nil && p.UserID == m.botSentPeerID && m.botSentIDs[msgID]
}

type noOpDelayedActions struct{}

func (noOpDelayedActions) Schedule(context.Context, time.Duration, int64, func(context.Context) error) error {
	return nil
}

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

func TestPMPermitPlugin(t *testing.T) {
	db := setupTestDB(t)
	mockTG := &mockTelegram{}
	perms := core.NewPermissions(12345, nil)
	svc := pmpermitSvc.NewService(pmpermit.NewSQLiteRepository(db), mockTG, 12345, perms, logging.Nop())

	p := pmpermit.New(svc)
	if p.Name() != "pmpermit" {
		t.Errorf("expected plugin name pmpermit, got %s", p.Name())
	}
	if err := p.Init(); err != nil {
		t.Fatalf("Init failed: %v", err)
	}

	cmds := p.Commands()
	if len(cmds) != 6 {
		t.Fatalf("expected 6 commands, got %d", len(cmds))
	}

	ctx := &core.Context{
		Ctx:            context.Background(),
		Svc:            mockTG,
		PeerID:         &tg.InputPeerUser{UserID: 88888},
		Message:        &core.Message{ID: 1, IsOutgoing: true},
		Args:           []string{"88888"},
		Resolver:       &core.MockPeerResolver{UserID: 88888, UserPeer: &tg.InputPeerUser{UserID: 88888, AccessHash: 12345}},
		DelayedActions: noOpDelayedActions{},
	}

	// 1. Approve command
	if err := cmds[0].Handler(ctx); err != nil {
		t.Fatalf("approve failed: %v", err)
	}
	if !strings.Contains(mockTG.edited, "Approved") {
		t.Errorf("expected approval message, got %s", mockTG.edited)
	}

	// 2. Disapprove command
	if err := cmds[1].Handler(ctx); err != nil {
		t.Fatalf("disapprove failed: %v", err)
	}
	if !strings.Contains(mockTG.edited, "Revoked approval") {
		t.Errorf("expected revoke message, got %s", mockTG.edited)
	}

	// 3. Block command
	if err := cmds[2].Handler(ctx); err != nil {
		t.Fatalf("block failed: %v", err)
	}
	if !strings.Contains(mockTG.edited, "Blocked") {
		t.Errorf("expected block message, got %s", mockTG.edited)
	}

	// 4. Unblock command
	if err := cmds[3].Handler(ctx); err != nil {
		t.Fatalf("unblock failed: %v", err)
	}
	if !strings.Contains(mockTG.edited, "Unblocked") {
		t.Errorf("expected unblock message, got %s", mockTG.edited)
	}

	// 5. ListApproved command
	listCtx := &core.Context{
		Ctx:            context.Background(),
		Svc:            mockTG,
		PeerID:         &tg.InputPeerUser{UserID: 88888},
		Message:        &core.Message{ID: 1, IsOutgoing: true},
		DelayedActions: noOpDelayedActions{},
	}
	_ = svc.ApproveWithPeer(context.Background(), &tg.InputPeerUser{UserID: 88888, AccessHash: 12345}, 88888, "approved test", 0)
	if err := cmds[4].Handler(listCtx); err != nil {
		t.Fatalf("listapproved failed: %v", err)
	}
	if !strings.Contains(mockTG.edited, "APPROVED") {
		t.Errorf("expected list of approved users, got %s", mockTG.edited)
	}

	// 6. Toggle command
	toggleCtx := &core.Context{
		Ctx:     context.Background(),
		Svc:     mockTG,
		PeerID:  &tg.InputPeerUser{UserID: 88888},
		Sender:  &core.User{ID: 12345},
		Message: &core.Message{ID: 1, SenderID: 12345, IsOutgoing: true},
		Args:    []string{"off"},
	}
	if err := cmds[5].Handler(toggleCtx); err != nil {
		t.Fatalf("toggle failed: %v", err)
	}
	if !strings.Contains(mockTG.edited, "DISABLED") {
		t.Errorf("expected disabled toggle, got %s", mockTG.edited)
	}
	if svc.IsEnabled() {
		t.Errorf("expected svc to be disabled")
	}

	// Status dashboard
	statusCtx := &core.Context{
		Ctx:     context.Background(),
		Svc:     mockTG,
		PeerID:  &tg.InputPeerUser{UserID: 88888},
		Message: &core.Message{ID: 1, IsOutgoing: true},
		Args:    []string{"status"},
	}
	if err := cmds[5].Handler(statusCtx); err != nil {
		t.Fatalf("status failed: %v", err)
	}
	if !strings.Contains(mockTG.edited, "Dashboard") {
		t.Errorf("expected dashboard, got %s", mockTG.edited)
	}

	// Test self-test
	testCtx := &core.Context{
		Ctx:            context.Background(),
		Svc:            mockTG,
		PeerID:         &tg.InputPeerUser{UserID: 88888},
		Message:        &core.Message{ID: 1, IsOutgoing: true},
		Args:           []string{"test"},
		DelayedActions: noOpDelayedActions{},
	}
	if err := cmds[5].Handler(testCtx); err != nil {
		t.Fatalf("test subcommand failed: %v", err)
	}
	if !strings.Contains(mockTG.edited, "Self-Test OK") {
		t.Errorf("expected self-test ok, got %s", mockTG.edited)
	}
}

func TestPMPermitPlugin_HandleIncomingMessage(t *testing.T) {
	db := setupTestDB(t)
	mockTG := &mockTelegram{}
	perms := core.NewPermissions(12345, nil)
	svc := pmpermitSvc.NewService(pmpermit.NewSQLiteRepository(db), mockTG, 12345, perms, logging.Nop())
	p := pmpermit.New(svc)

	ctx := context.Background()
	e := tg.Entities{
		Users: map[int64]*tg.User{
			9999: {ID: 9999, AccessHash: 123456},
		},
	}

	// Outgoing message should auto-approve (Bug2 fix: we chat first)
	outMsg := &tg.Message{
		ID:     1,
		Out:    true,
		PeerID: &tg.PeerUser{UserID: 8888},
	}
	e.Users[8888] = &tg.User{ID: 8888, AccessHash: 999}
	if err := handleMessageEvent(p, ctx, e, outMsg, false, ""); err != nil {
		t.Errorf("expected outgoing message handled, got %v", err)
	}
	if ok, _ := svc.IsApproved(ctx, 8888); !ok {
		t.Errorf("expected outgoing auto-approve for user 8888")
	}

	// Group message should be skipped
	groupMsg := &tg.Message{
		ID:     2,
		Out:    false,
		PeerID: &tg.PeerChannel{ChannelID: 100},
	}
	if err := handleMessageEvent(p, ctx, e, groupMsg, false, ""); err != nil {
		t.Errorf("expected group message skipped, got %v", err)
	}

	// Incoming PM from unapproved user should trigger warning
	inMsg := &tg.Message{
		ID:     3,
		Out:    false,
		PeerID: &tg.PeerUser{UserID: 9999},
		FromID: &tg.PeerUser{UserID: 9999},
	}
	if err := handleMessageEvent(p, ctx, e, inMsg, false, ""); !errors.Is(err, core.ErrInterceptHandled) {
		t.Errorf("expected ErrInterceptHandled on intercepted PM, got %v", err)
	}
	if !strings.Contains(mockTG.sentText, "Warning") {
		t.Errorf("expected warning sent, got: %s", mockTG.sentText)
	}
}

func TestPMPermitPlugin_HandleIncomingMessage_ResolvesMissingAccessHash(t *testing.T) {
	db := setupTestDB(t)
	mockTG := &mockTelegram{}
	perms := core.NewPermissions(12345, nil)
	svc := pmpermitSvc.NewService(pmpermit.NewSQLiteRepository(db), mockTG, 12345, perms, logging.Nop())
	p := pmpermit.New(svc)
	p.SetResolver(&core.MockPeerResolver{
		UserID:   9999,
		UserPeer: &tg.InputPeerUser{UserID: 9999, AccessHash: 123456},
	})

	msg := &tg.Message{
		ID:     3,
		PeerID: &tg.PeerUser{UserID: 9999},
		FromID: &tg.PeerUser{UserID: 9999},
	}
	entities := tg.Entities{Users: map[int64]*tg.User{
		9999: {ID: 9999}, // Telegram min user: access hash is absent.
	}}

	err := handleMessageEvent(p, context.Background(), entities, msg, false, "")
	if !errors.Is(err, core.ErrInterceptHandled) {
		t.Fatalf("expected resolved PM to be intercepted, got %v", err)
	}
	if !strings.Contains(mockTG.sentText, "Warning") {
		t.Fatalf("expected warning to be sent through resolved peer, got %q", mockTG.sentText)
	}
}

func TestPMPermitPlugin_HandleIncomingMessage_UnresolvedSenderIsSafelyIntercepted(t *testing.T) {
	db := setupTestDB(t)
	perms := core.NewPermissions(12345, nil)
	svc := pmpermitSvc.NewService(pmpermit.NewSQLiteRepository(db), &mockTelegram{}, 12345, perms, logging.Nop())
	p := pmpermit.New(svc)

	msg := &tg.Message{
		ID:     4,
		PeerID: &tg.PeerUser{UserID: 9999},
		FromID: &tg.PeerUser{UserID: 9999},
	}
	err := handleMessageEvent(p, context.Background(), tg.Entities{}, msg, false, "")
	if !errors.Is(err, core.ErrInterceptHandled) {
		t.Fatalf("expected unresolved PM to be safely intercepted, got %v", err)
	}
}

func TestPMPermitPlugin_DisapproveAndWarningDoNotAutoApprove(t *testing.T) {
	db := setupTestDB(t)
	mockTG := &mockTelegram{
		botSentPeerID: 7777,
		botSentIDs: map[int]bool{
			99: true, // ID 99 was sent by bot automation to user 7777
		},
	}
	perms := core.NewPermissions(12345, nil)
	svc := pmpermitSvc.NewService(pmpermit.NewSQLiteRepository(db), mockTG, 12345, perms, logging.Nop())
	p := pmpermit.New(svc)

	ctx := context.Background()
	targetID := int64(7777)
	e := tg.Entities{
		Users: map[int64]*tg.User{
			targetID: {ID: targetID, AccessHash: 123},
		},
	}

	// 1. Outgoing command like .disapprove or .blockpm must NEVER auto-approve
	cmdMsg := &tg.Message{
		ID:      10,
		Out:     true,
		Message: ".disapprove",
		PeerID:  &tg.PeerUser{UserID: targetID},
	}
	if err := handleMessageEvent(p, ctx, e, cmdMsg, true, "disapprove"); err != nil {
		t.Fatalf("HandleIncomingMessage failed: %v", err)
	}
	if ok, _ := svc.IsApproved(ctx, targetID); ok {
		t.Errorf("outgoing .disapprove command should NOT auto-approve")
	}

	// 2. Outgoing bot warning message must NEVER auto-approve
	warnMsg := &tg.Message{
		ID:      11,
		Out:     true,
		Message: "👋 <b>Hello!</b>\n\nI haven't approved you for private messaging yet. Warning 1/4",
		PeerID:  &tg.PeerUser{UserID: targetID},
	}
	if err := handleMessageEvent(p, ctx, e, warnMsg, false, ""); err != nil {
		t.Fatalf("HandleIncomingMessage failed: %v", err)
	}
	if ok, _ := svc.IsApproved(ctx, targetID); ok {
		t.Errorf("outgoing bot warning message should NOT auto-approve")
	}

	// 3. Outgoing automated message (IsBotSent == true) must NEVER auto-approve
	botAutoMsg := &tg.Message{
		ID:      99,
		Out:     true,
		Message: "Automated broadcast or download notification",
		PeerID:  &tg.PeerUser{UserID: targetID},
	}
	if err := handleMessageEvent(p, ctx, e, botAutoMsg, false, ""); err != nil {
		t.Fatalf("HandleIncomingMessage failed: %v", err)
	}
	if ok, _ := svc.IsApproved(ctx, targetID); ok {
		t.Errorf("outgoing automated bot message should NOT auto-approve")
	}

	// 4. Legitimate owner message to a blocked user SHOULD unblock and auto-approve
	_ = svc.Block(ctx, targetID, "test block")
	chatMsgToBlocked := &tg.Message{
		ID:      12,
		Out:     true,
		Message: "Hello blocked user, unblocking you now",
		PeerID:  &tg.PeerUser{UserID: targetID},
	}
	if err := handleMessageEvent(p, ctx, e, chatMsgToBlocked, false, ""); err != nil {
		t.Fatalf("HandleIncomingMessage failed: %v", err)
	}
	if ok, _ := svc.IsApproved(ctx, targetID); !ok {
		t.Errorf("legitimate owner message to blocked user SHOULD unblock and auto-approve")
	}
	if svc.IsBlocked(ctx, targetID) {
		t.Errorf("user should no longer be marked as blocked after owner messages them")
	}

	// 5. Legitimate chat to a non-blocked unapproved user SHOULD auto-approve
	newTarget := int64(6666)
	e.Users[newTarget] = &tg.User{ID: newTarget, AccessHash: 456}
	chatMsg := &tg.Message{
		ID:      13,
		Out:     true,
		Message: "Hey friend, how are you?",
		PeerID:  &tg.PeerUser{UserID: newTarget},
	}
	if err := handleMessageEvent(p, ctx, e, chatMsg, false, ""); err != nil {
		t.Fatalf("HandleIncomingMessage failed: %v", err)
	}
	if ok, _ := svc.IsApproved(ctx, newTarget); !ok {
		t.Errorf("legitimate outgoing chat SHOULD auto-approve user")
	}
}

func TestPMPermitMessageHookStateTracksEnabled(t *testing.T) {
	svc := pmpermitSvc.NewService(nil, nil, 1, core.NewPermissions(1, nil), logging.Nop())
	p := pmpermit.New(svc)

	if !p.MessageHookInterested(0) {
		t.Fatal("enabled PMPermit should be interested in routed messages")
	}
	svc.SetEnabled(false)
	if p.MessageHookInterested(0) {
		t.Fatal("disabled PMPermit should be skipped before TaskEngine admission")
	}
	svc.SetEnabled(true)
	if !p.MessageHookInterested(0) {
		t.Fatal("re-enabled PMPermit did not restore routing interest")
	}
}

func TestPMPermitTogglePersistsAndAppliesLive(t *testing.T) {
	db := setupTestDB(t)
	mockTG := &mockTelegram{}
	perms := core.NewPermissions(12345, nil)
	svc := pmpermitSvc.NewService(pmpermit.NewSQLiteRepository(db), mockTG, 12345, perms, logging.Nop())

	registry := settings.NewRegistry()
	if err := settings.RegisterDefaultDefinitions(registry); err != nil {
		t.Fatal(err)
	}
	settingsRepo := settings.NewSQLiteRepository(db.DB)
	if err := settingsRepo.InitSchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	bus := core.NewEventBus()
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bus.Close() }()
	settingsSvc := settings.NewService(settingsRepo, registry, bus)
	binder := settings.NewLiveBinder(settingsSvc, bus)
	if err := binder.Bind("pmpermit", "enabled", func(value settings.SettingValue) error {
		enabled, err := value.BoolE()
		if err != nil {
			return err
		}
		svc.SetEnabled(enabled)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := binder.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = binder.Stop(context.Background()) }()

	p := pmpermit.New(svc)
	p.SetSettingsService(settingsSvc)
	var toggle core.Command
	for _, cmd := range p.Commands() {
		if cmd.Name == "pmpermit" {
			toggle = cmd
			break
		}
	}
	if toggle.Handler == nil {
		t.Fatal("pmpermit command not found")
	}
	ctx := &core.Context{
		Ctx:     context.Background(),
		Svc:     mockTG,
		PeerID:  &tg.InputPeerUser{UserID: 12345},
		Sender:  &core.User{ID: 12345},
		Message: &core.Message{ID: 1, IsOutgoing: true},
		Args:    []string{"off"},
	}
	if err := toggle.Handler(ctx); err != nil {
		t.Fatalf("toggle off: %v", err)
	}
	if svc.IsEnabled() {
		t.Fatal("PM Permit remained enabled after persisted live toggle")
	}
	enabled, err := settingsSvc.ResolveBool(context.Background(), 0, 0, "pmpermit", "enabled")
	if err != nil {
		t.Fatal(err)
	}
	if enabled {
		t.Fatal("persisted pmpermit:enabled remained true")
	}
}

// A3-C: a missing DB warning lookup must not auto-approve an outgoing user.
func TestA3COutgoingUnknownWarningIDFailClosed(t *testing.T) {
	db := setupTestDB(t)
	ownerID := int64(1001)
	svc := pmpermitSvc.NewService(pmpermit.NewSQLiteRepository(db), &mockTelegram{}, ownerID, core.NewPermissions(ownerID, nil), logging.Nop())
	p := pmpermit.New(svc)

	// Simulate a DB outage after normal plugin registration. The outbound
	// message has an otherwise valid user peer and could trigger auto-approval.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	msg := &tg.Message{
		ID:      901,
		Out:     true,
		PeerID:  &tg.PeerUser{UserID: 2002},
		FromID:  &tg.PeerUser{UserID: ownerID},
		Message: "manual message",
	}
	entities := tg.Entities{Users: map[int64]*tg.User{2002: {ID: 2002, AccessHash: 555}}}
	err := handleMessageEvent(p, ctx, entities, msg, false, "")
	if !errors.Is(err, core.ErrInterceptHandled) {
		t.Fatalf("DB error must suppress uncertain outgoing approval, got %v", err)
	}
}
