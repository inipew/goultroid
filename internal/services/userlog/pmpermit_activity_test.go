package userlog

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
)

var _ MessageEditor = (core.TelegramServicer)(nil)

type mockEditableSender struct {
	mu       sync.Mutex
	nextID   int
	sent     []string
	edited   []string
	editErr  error
	sendErr  error
	editIDs  []int
	lastPeer tg.InputPeerClass
}

func (m *mockEditableSender) SendMessage(_ context.Context, peer tg.InputPeerClass, text string) (*tg.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastPeer = peer
	if m.sendErr != nil {
		return nil, m.sendErr
	}
	m.nextID++
	m.sent = append(m.sent, text)
	return &tg.Message{ID: m.nextID}, nil
}

func (m *mockEditableSender) EditMessage(_ context.Context, peer tg.InputPeerClass, msgID int, text string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.lastPeer = peer
	if m.editErr != nil {
		return m.editErr
	}
	m.editIDs = append(m.editIDs, msgID)
	m.edited = append(m.edited, text)
	return nil
}

func TestFormatPMPermitActivity_StatesAndEscaping(t *testing.T) {
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)

	pending := FormatPMPermitActivity(&core.PMPermitEvent{
		At:         now,
		Action:     "warn",
		State:      "pending",
		UserID:     4242,
		TargetName: "<script>alert(1)</script>",
		Username:   "@alice_dev",
		WarnCount:  2,
		MaxWarns:   4,
		Reason:     "warning",
		Success:    true,
	})
	for _, want := range []string{
		"<b>PMPermit</b> — <b>PENDING</b>",
		"&lt;script&gt;alert(1)&lt;/script&gt;",
		"@alice_dev",
		"<code>4242</code>",
		"<code>2 / 4</code> (2 remaining)",
		"warning issued",
		"<b>Outcome:</b> OK",
		"2026-11-30T15:00:00Z",
	} {
		if !strings.Contains(pending, want) {
			t.Fatalf("pending output missing %q:\n%s", want, pending)
		}
	}

	approved := FormatPMPermitActivity(&core.PMPermitEvent{
		At:      now,
		Action:  "approve",
		State:   "approved",
		UserID:  9001,
		Reason:  "approved",
		Success: true,
	})
	if !strings.Contains(approved, "<b>PMPermit</b> — <b>APPROVED</b>") || !strings.Contains(approved, "<b>User ID:</b> <code>9001</code>") {
		t.Fatalf("unexpected approved output:\n%s", approved)
	}

	blocked := FormatPMPermitActivity(&core.PMPermitEvent{
		At:        now,
		Action:    "block",
		State:     "blocked",
		UserID:    9002,
		WarnCount: 4,
		MaxWarns:  4,
		Reason:    "warning_threshold",
		Success:   true,
	})
	if !strings.Contains(blocked, "<b>PMPermit</b> — <b>BLOCKED</b>") || !strings.Contains(blocked, "warning threshold reached") {
		t.Fatalf("unexpected blocked output:\n%s", blocked)
	}

	failedWarn := FormatPMPermitActivity(&core.PMPermitEvent{
		At:        now,
		Action:    "warn",
		State:     "pending",
		UserID:    9003,
		WarnCount: 1,
		MaxWarns:  4,
		Reason:    "warning",
		Success:   false,
		Error:     "operation_failed",
	})
	if !strings.Contains(failedWarn, "<b>PMPermit</b> — <b>PENDING</b>") || !strings.Contains(failedWarn, "<b>Outcome:</b> Failed (<code>operation_failed</code>)") {
		t.Fatalf("unexpected failed warn output:\n%s", failedWarn)
	}
}

type memoryUserlogRepo struct {
	mu       sync.Mutex
	settings map[string]string
}

func newMemoryUserlogRepo() *memoryUserlogRepo {
	return &memoryUserlogRepo{settings: make(map[string]string)}
}

func (r *memoryUserlogRepo) InitSchema(context.Context) error { return nil }
func (r *memoryUserlogRepo) GetUserLogSetting(_ context.Context, key string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.settings[key], nil
}
func (r *memoryUserlogRepo) SetUserLogSetting(_ context.Context, key, val string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settings[key] = val
	return nil
}

func TestLogPMPermitActivity_EditAndFallbackAndBoundedTracker(t *testing.T) {
	repo := newMemoryUserlogRepo()
	sender := &mockEditableSender{}
	svc := NewService(repo, sender, logging.Nop())

	ctx := context.Background()
	// Unconfigured destination: must no-op without error.
	if err := svc.LogPMPermitActivity(ctx, &core.PMPermitEvent{Action: "warn", UserID: 101, Success: true}); err != nil {
		t.Fatalf("expected nil on unconfigured dest, got %v", err)
	}
	if len(sender.sent) != 0 {
		t.Fatalf("expected 0 sends when unconfigured, got %d", len(sender.sent))
	}

	if err := svc.SetLogChat(ctx, -100777); err != nil {
		t.Fatal(err)
	}

	// First event -> SendMessage (msgID = 1).
	if err := svc.LogPMPermitActivity(ctx, &core.PMPermitEvent{
		Action: "warn", State: "pending", UserID: 101, WarnCount: 1, MaxWarns: 3, Success: true,
	}); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 1 || len(sender.edited) != 0 {
		t.Fatalf("expected 1 send and 0 edits, got %d/%d", len(sender.sent), len(sender.edited))
	}

	// Second event for same user -> EditMessage(1).
	if err := svc.LogPMPermitActivity(ctx, &core.PMPermitEvent{
		Action: "approve", State: "approved", UserID: 101, Success: true,
	}); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 1 || len(sender.edited) != 1 || sender.editIDs[0] != 1 {
		t.Fatalf("expected edit on msgID=1, got sent=%d edited=%d ids=%v", len(sender.sent), len(sender.edited), sender.editIDs)
	}

	// Simulate deleted/uneditable message -> fallback to SendMessage (msgID = 2).
	sender.editErr = errors.New("MESSAGE_ID_INVALID")
	if err := svc.LogPMPermitActivity(ctx, &core.PMPermitEvent{
		Action: "disapprove", State: "pending", UserID: 101, Success: true,
	}); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 2 {
		t.Fatalf("expected fallback SendMessage after edit failure, got %d sends", len(sender.sent))
	}

	// Actions disabled -> no-op.
	if err := repo.SetUserLogSetting(ctx, SettingActionsEnable, "false"); err != nil {
		t.Fatal(err)
	}
	if err := svc.LogPMPermitActivity(ctx, &core.PMPermitEvent{
		Action: "block", State: "blocked", UserID: 101, Success: true,
	}); err != nil {
		t.Fatal(err)
	}
	if len(sender.sent) != 2 {
		t.Fatalf("expected no send when actions disabled, got %d", len(sender.sent))
	}

	// Bounded tracker eviction check.
	tracker := newPMLogTracker(2)
	tracker.set(1, 777, 10)
	tracker.set(2, 777, 20)
	tracker.set(3, 777, 30)
	if _, ok := tracker.get(1, 777); ok {
		t.Fatal("expected oldest entry userID=1 to be evicted at capacity=2")
	}
	if id, ok := tracker.get(3, 777); !ok || id != 30 {
		t.Fatalf("expected userID=3 -> 30, got %d (%v)", id, ok)
	}
}
