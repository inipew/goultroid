package pmpermitlog

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	assistantinteraction "github.com/inipew/goultroid/internal/assistant/interaction"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/feature"
	rootinteraction "github.com/inipew/goultroid/internal/interaction"
	"github.com/inipew/goultroid/internal/interaction/orchestration"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/presentation"
	presentationtelegram "github.com/inipew/goultroid/internal/presentation/telegram"
	"github.com/inipew/goultroid/internal/services/pmpermit"
	"github.com/inipew/goultroid/internal/services/userlog"
	"github.com/inipew/goultroid/internal/tasks"
)

type memPMRepo struct {
	mu      sync.Mutex
	records map[int64]*pmpermit.PMPermitRecord
	warnIDs map[int64][]int
}

func newMemPMRepo() *memPMRepo {
	return &memPMRepo{
		records: make(map[int64]*pmpermit.PMPermitRecord),
		warnIDs: make(map[int64][]int),
	}
}

func (r *memPMRepo) GetPMRecord(_ context.Context, userID int64) (*pmpermit.PMPermitRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.records[userID]
	if !ok {
		return nil, nil
	}
	cp := *rec
	return &cp, nil
}

func (r *memPMRepo) SetPMStatus(_ context.Context, userID int64, status, reason string, exp *time.Time) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec := r.records[userID]
	if rec == nil {
		rec = &pmpermit.PMPermitRecord{UserID: userID}
		r.records[userID] = rec
	}
	rec.Status = status
	rec.Reason = reason
	rec.ExpiresAt = exp
	return nil
}

func (r *memPMRepo) IncrementPMWarn(_ context.Context, userID int64) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec := r.records[userID]
	if rec == nil {
		rec = &pmpermit.PMPermitRecord{UserID: userID, Status: pmpermit.StatusPending}
		r.records[userID] = rec
	}
	rec.WarnCount++
	return rec.WarnCount, nil
}

func (r *memPMRepo) ResetPMWarn(_ context.Context, userID int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if rec := r.records[userID]; rec != nil {
		rec.WarnCount = 0
	}
	return nil
}

func (r *memPMRepo) AddWarnMsgID(_ context.Context, userID int64, msgID int) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.warnIDs[userID] = append(r.warnIDs[userID], msgID)
	return nil
}

func (r *memPMRepo) GetWarnMsgIDs(_ context.Context, userID int64) ([]int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]int(nil), r.warnIDs[userID]...), nil
}

func (r *memPMRepo) ClearWarnMsgIDs(_ context.Context, userID int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.warnIDs, userID)
	return nil
}

func (r *memPMRepo) ListPMRecords(context.Context, string, int, int) ([]*pmpermit.PMPermitRecord, error) {
	return nil, nil
}

func (r *memPMRepo) CountPMRecords(context.Context) (int, int, int, error) { return 0, 0, 0, nil }

type memULRepo struct {
	mu       sync.Mutex
	settings map[string]string
}

func (r *memULRepo) InitSchema(context.Context) error { return nil }
func (r *memULRepo) GetUserLogSetting(_ context.Context, key string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.settings[key], nil
}
func (r *memULRepo) SetUserLogSetting(_ context.Context, key, val string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settings[key] = val
	return nil
}

type mockPMTG struct {
	core.MockTelegramServicer
	blockErr   error
	sendErr    error
	unblockErr error
	nextID     int
}

func (m *mockPMTG) SendMessage(_ context.Context, _ tg.InputPeerClass, text string) (*tg.Message, error) {
	if m.sendErr != nil {
		return nil, m.sendErr
	}
	m.nextID++
	return &tg.Message{ID: m.nextID, Message: text}, nil
}

func (m *mockPMTG) BlockUser(context.Context, tg.InputPeerClass) error   { return m.blockErr }
func (m *mockPMTG) UnblockUser(context.Context, tg.InputPeerClass) error { return m.unblockErr }

type mockPort struct {
	mu      sync.Mutex
	sent    []presentation.CompiledView
	edited  []presentation.CompiledView
	answers []presentation.Answer
	editErr error
	nextID  int
}

func (p *mockPort) Send(_ context.Context, target presentation.Target, view presentation.CompiledView) (presentation.Target, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextID++
	p.sent = append(p.sent, view)
	mt := target.(presentationtelegram.MessageTarget)
	mt.MessageID = 500 + p.nextID
	return mt, nil
}

func (p *mockPort) Edit(_ context.Context, _ presentation.Target, view presentation.CompiledView) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.editErr != nil {
		return p.editErr
	}
	p.edited = append(p.edited, view)
	return nil
}

func (p *mockPort) Answer(_ context.Context, ans presentation.Answer) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.answers = append(p.answers, ans)
	return nil
}

func (p *mockPort) lastAnswer() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.answers) == 0 {
		return ""
	}
	return p.answers[len(p.answers)-1].Text
}

func (p *mockPort) lastCompiled() presentation.CompiledView {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.edited) > 0 {
		return p.edited[len(p.edited)-1]
	}
	return p.sent[len(p.sent)-1]
}

type pmFixture struct {
	feature  *Feature
	pm       *pmpermit.Service
	pmRepo   *memPMRepo
	pmTG     *mockPMTG
	ul       *userlog.Service
	engine   *orchestration.Engine
	port     *mockPort
	resolver *core.MockPeerResolver
	ownerID  int64
	dest     userlog.LogDestination
}

func newPMFixture(t *testing.T) *pmFixture {
	t.Helper()
	ownerID := int64(1001)
	targetUserID := int64(2002)

	pmRepo := newMemPMRepo()
	pmTG := &mockPMTG{}
	pmSvc := pmpermit.NewService(pmRepo, pmTG, ownerID, nil, logging.Nop())
	pmSvc.SetMaxWarns(3)

	ulRepo := &memULRepo{settings: make(map[string]string)}
	ulSvc := userlog.NewService(ulRepo, pmTG, logging.Nop())
	_ = ulSvc.SetLogChat(context.Background(), -100999)
	dest, _ := ulSvc.GetDestination(context.Background())

	resolver := &core.MockPeerResolver{
		UserID:   targetUserID,
		UserPeer: &tg.InputPeerUser{UserID: targetUserID, AccessHash: 987654},
		ChatPeer: &tg.InputPeerChannel{ChannelID: dest.ID, AccessHash: 555666},
	}

	feat := New(pmSvc, ulSvc, ownerID, resolver)
	feat.SetAssistantResolver(func() core.PeerResolver { return resolver })
	catalog := feature.NewRegistry()
	spec, err := feature.BindCanonicalCommands(feat.FeatureSpec(), nil)
	if err != nil {
		t.Fatal(err)
	}
	scope := tasks.ScopeIdentity{Owner: "plugin:" + FeatureID, Generation: 1}
	reg, err := catalog.Register(feature.Owner{ID: FeatureID, Scope: scope}, spec)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(reg.Close)

	sessions, err := rootinteraction.NewRuntime(catalog, rootinteraction.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sessions.Close() })

	port := &mockPort{}
	engine, err := orchestration.New(sessions, rootinteraction.NewDispatcher(sessions), port)
	if err != nil {
		t.Fatal(err)
	}

	cleanup, err := feat.BindAssistant(assistantinteraction.DriverRuntime{
		Engine:  engine,
		Catalog: catalog,
		Admit: func(_ string, _ feature.InteractionKind, _ string, actorID int64, _ presentation.Target) error {
			if actorID != ownerID {
				return ErrUnauthorized
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)

	return &pmFixture{
		feature:  feat,
		pm:       pmSvc,
		pmRepo:   pmRepo,
		pmTG:     pmTG,
		ul:       ulSvc,
		engine:   engine,
		port:     port,
		resolver: resolver,
		ownerID:  ownerID,
		dest:     *dest,
	}
}

func buttonData(view presentation.CompiledView, label string) []byte {
	for _, row := range view.Rows {
		for _, btn := range row {
			if btn.Text == label {
				return btn.Data
			}
		}
	}
	return nil
}

func TestPMPermitLog_FullActionLifecycleAndSecurity(t *testing.T) {
	f := newPMFixture(t)
	ctx := context.Background()
	targetUserID := int64(2002)

	// Deliver initial PENDING entry.
	handled, err := f.feature.DeliverActivity(ctx, f.dest, &core.PMPermitEvent{
		At:        time.Now().UTC(),
		Action:    "warn",
		State:     "pending",
		UserID:    targetUserID,
		WarnCount: 0,
		MaxWarns:  3,
		Success:   true,
	})
	if err != nil || !handled {
		t.Fatalf("DeliverActivity: handled=%v err=%v", handled, err)
	}
	v := f.port.lastCompiled()
	if strings.Contains(string(buttonData(v, "Warn")), "987654") {
		t.Fatal("callback data must not contain AccessHash")
	}

	msgTarget := presentationtelegram.MessageTarget{
		Peer:      f.dest.InputPeer(),
		ChatID:    f.dest.ID,
		MessageID: 501,
	}

	// Non-owner must be rejected without mutating state.
	nonOwnerErr := f.engine.Dispatch(ctx, orchestration.CallbackRequest{
		QueryID: 101,
		ActorID: 9999,
		Data:    buttonData(v, "Approve"),
		Target:  msgTarget,
	})
	if !errors.Is(nonOwnerErr, ErrUnauthorized) && !errors.Is(nonOwnerErr, rootinteraction.ErrBindingMismatch) {
		t.Fatalf("expected unauthorized/binding mismatch for non-owner, got %v", nonOwnerErr)
	}

	// Wrong group/chat must be rejected.
	wrongGroupTarget := presentationtelegram.MessageTarget{
		Peer:      &tg.InputPeerChat{ChatID: 12345},
		ChatID:    12345,
		MessageID: 501,
	}
	if err := f.engine.Dispatch(ctx, orchestration.CallbackRequest{
		QueryID: 102,
		ActorID: f.ownerID,
		Data:    buttonData(v, "Approve"),
		Target:  wrongGroupTarget,
	}); err == nil {
		t.Fatal("expected wrong group callback to be rejected")
	}

	// Malformed callback data must be rejected.
	if err := f.engine.Dispatch(ctx, orchestration.CallbackRequest{
		QueryID: 103,
		ActorID: f.ownerID,
		Data:    []byte("bad-token"),
		Target:  msgTarget,
	}); err == nil {
		t.Fatal("expected malformed callback data to be rejected")
	}

	// Owner clicks Warn -> WarnCount becomes 1; replaying the exact same Warn token must not increment twice.
	warnToken := buttonData(v, "Warn")
	if err := f.engine.Dispatch(ctx, orchestration.CallbackRequest{
		QueryID: 104, ActorID: f.ownerID, Data: warnToken, Target: msgTarget,
	}); err != nil {
		t.Fatalf("Warn dispatch failed: %v", err)
	}
	rec, _ := f.pm.GetRecord(ctx, targetUserID)
	if rec == nil || rec.WarnCount != 1 {
		t.Fatalf("expected WarnCount=1 after first Warn, got %+v", rec)
	}

	// Replay same warn token: must not increment to 2.
	_ = f.engine.Dispatch(ctx, orchestration.CallbackRequest{
		QueryID: 105, ActorID: f.ownerID, Data: warnToken, Target: msgTarget,
	})
	rec, _ = f.pm.GetRecord(ctx, targetUserID)
	if rec.WarnCount != 1 {
		t.Fatalf("replayed Warn must not increment count, got %d", rec.WarnCount)
	}

	// Owner clicks Approve -> APPROVED with [Disapprove, Block].
	v = f.port.lastCompiled()
	if err := f.engine.Dispatch(ctx, orchestration.CallbackRequest{
		QueryID: 106, ActorID: f.ownerID, Data: buttonData(v, "Approve"), Target: msgTarget,
	}); err != nil {
		t.Fatalf("Approve dispatch failed: %v", err)
	}
	v = f.port.lastCompiled()
	if buttonData(v, "Disapprove") == nil || buttonData(v, "Block") == nil {
		t.Fatalf("expected Disapprove and Block buttons in APPROVED state")
	}

	// Stale Warn token from earlier state must be rejected without mutating approved state.
	_ = f.engine.Dispatch(ctx, orchestration.CallbackRequest{
		QueryID: 107, ActorID: f.ownerID, Data: warnToken, Target: msgTarget,
	})
	if ok, _ := f.pm.IsApproved(ctx, targetUserID); !ok {
		t.Fatal("stale Warn must not revoke approval")
	}

	// Owner clicks Disapprove -> PENDING.
	if err := f.engine.Dispatch(ctx, orchestration.CallbackRequest{
		QueryID: 108, ActorID: f.ownerID, Data: buttonData(v, "Disapprove"), Target: msgTarget,
	}); err != nil {
		t.Fatalf("Disapprove dispatch failed: %v", err)
	}
	v = f.port.lastCompiled()
	if buttonData(v, "Approve") == nil {
		t.Fatal("expected Approve button after Disapprove")
	}

	// Owner clicks Block -> BLOCKED with [Unblock].
	if err := f.engine.Dispatch(ctx, orchestration.CallbackRequest{
		QueryID: 109, ActorID: f.ownerID, Data: buttonData(v, "Block"), Target: msgTarget,
	}); err != nil {
		t.Fatalf("Block dispatch failed: %v", err)
	}
	v = f.port.lastCompiled()
	if buttonData(v, "Unblock") == nil {
		t.Fatal("expected Unblock button in BLOCKED state")
	}

	// Owner clicks Unblock -> PENDING.
	if err := f.engine.Dispatch(ctx, orchestration.CallbackRequest{
		QueryID: 110, ActorID: f.ownerID, Data: buttonData(v, "Unblock"), Target: msgTarget,
	}); err != nil {
		t.Fatalf("Unblock dispatch failed: %v", err)
	}
	v = f.port.lastCompiled()
	if buttonData(v, "Warn") == nil || buttonData(v, "Approve") == nil {
		t.Fatal("expected Warn and Approve buttons after Unblock")
	}
}

func TestPMPermitLog_FailureModes(t *testing.T) {
	f := newPMFixture(t)
	ctx := context.Background()
	targetUserID := int64(2002)

	_, err := f.feature.DeliverActivity(ctx, f.dest, &core.PMPermitEvent{
		At: time.Now().UTC(), Action: "warn", State: "pending", UserID: targetUserID, MaxWarns: 3, Success: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	v := f.port.lastCompiled()
	msgTarget := presentationtelegram.MessageTarget{Peer: f.dest.InputPeer(), ChatID: f.dest.ID, MessageID: 501}

	// 1. Missing peer fails closed.
	f.resolver.UserErr = errors.New("peer not found")
	_ = f.engine.Dispatch(ctx, orchestration.CallbackRequest{
		QueryID: 111, ActorID: f.ownerID, Data: buttonData(v, "Approve"), Target: msgTarget,
	})
	if ok, _ := f.pm.IsApproved(ctx, targetUserID); ok {
		t.Fatal("missing peer must fail closed without approving")
	}
	if !strings.Contains(f.port.lastAnswer(), "peer") {
		t.Fatalf("expected peer resolution failure answer, got %q", f.port.lastAnswer())
	}
	f.resolver.UserErr = nil

	// 2. RPC failure on BlockUser must not edit view to BLOCKED.
	f.pmTG.blockErr = errors.New("RPC_FAIL")
	editsBefore := len(f.port.edited)
	_ = f.engine.Dispatch(ctx, orchestration.CallbackRequest{
		QueryID: 112, ActorID: f.ownerID, Data: buttonData(v, "Block"), Target: msgTarget,
	})
	if len(f.port.edited) != editsBefore {
		t.Fatal("RPC failure must not edit log message to success state")
	}
	if f.port.lastAnswer() != "Action failed" {
		t.Fatalf("expected 'Action failed' answer, got %q", f.port.lastAnswer())
	}
	f.pmTG.blockErr = nil

	// Reset back to pending for edit failure test.
	_ = f.pm.Unblock(ctx, f.resolver.UserPeer, targetUserID)

	// 3. Edit failure after successful Approve must keep approval and report refresh failure.
	f.port.editErr = errors.New("MESSAGE_NOT_MODIFIED")
	_ = f.engine.Dispatch(ctx, orchestration.CallbackRequest{
		QueryID: 113, ActorID: f.ownerID, Data: buttonData(v, "Approve"), Target: msgTarget,
	})
	if ok, _ := f.pm.IsApproved(ctx, targetUserID); !ok {
		t.Fatal("edit failure must not roll back successful approval")
	}
	if !strings.Contains(f.port.lastAnswer(), "failed to refresh log message") {
		t.Fatalf("expected refresh failure answer, got %q", f.port.lastAnswer())
	}

	// 4. Channel destination without Assistant resolver must fall back cleanly (handled=false, err=nil)
	// instead of using Userbot AccessHash and failing with CHANNEL_INVALID.
	f.feature.SetAssistantResolver(nil)
	handledFallback, fallbackErr := f.feature.DeliverActivity(ctx, f.dest, &core.PMPermitEvent{
		At: time.Now().UTC(), Action: "warn", State: "pending", UserID: 2099, MaxWarns: 3, Success: true,
	})
	if handledFallback || fallbackErr != nil {
		t.Fatalf("expected clean fallback (false, nil) when Assistant resolver unavailable, got (%v, %v)", handledFallback, fallbackErr)
	}
}
