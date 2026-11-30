package telegram

import (
	"context"
	"errors"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/logging/zaplog"
	"github.com/inipew/goultroid/internal/tasks"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"strings"
	"sync"
	"testing"
	"time"
)

type l4dEntry struct {
	level  string
	fields map[string]string
}

type l4dLogger struct {
	mu      sync.Mutex
	entries []l4dEntry
}

func (l *l4dLogger) record(level string, fields []logging.Field) {
	m := make(map[string]string, len(fields))
	for _, f := range fields {
		rf := logging.RedactField(f)
		if rf.Kind == logging.KindString {
			m[rf.Key] = rf.Str
		}
	}
	l.mu.Lock()
	l.entries = append(l.entries, l4dEntry{level: level, fields: m})
	l.mu.Unlock()
}

func (l *l4dLogger) Debug(_ string, fields ...logging.Field) { l.record("debug", fields) }
func (l *l4dLogger) Info(_ string, fields ...logging.Field)  { l.record("info", fields) }
func (l *l4dLogger) Warn(_ string, fields ...logging.Field)  { l.record("warn", fields) }
func (l *l4dLogger) Error(_ string, fields ...logging.Field) { l.record("error", fields) }
func (l *l4dLogger) With(...logging.Field) logging.Logger    { return l }
func (l *l4dLogger) Named(string) logging.Logger             { return l }

type noopSleeper struct{}

func (noopSleeper) Sleep(context.Context, time.Duration) error { return nil }

func TestRPCExecutor_LogsFloodWaitAndPermanentFailureWithCorrelation(t *testing.T) {
	rec := &l4dLogger{}
	exec, err := NewRPCExecutor(RPCExecutorConfig{
		Logger:  rec,
		Sleeper: noopSleeper{},
		DefaultPolicy: RetryPolicy{
			MaxAttempts:        2,
			BaseDelay:          time.Millisecond,
			MaxDelay:           time.Millisecond,
			InlineFloodWaitMax: 5 * time.Second,
		},
	})
	if err != nil {
		t.Fatalf("NewRPCExecutor: %v", err)
	}

	ctx := logging.WithCorrelationID(context.Background(), "cid-rpc-1")

	// 1. Successful call must produce 0 logs.
	if err := exec.Do(ctx, RPCMeta{Method: "messages.sendMessage", Kind: RPCNonIdempotentMutation}, func(context.Context) error {
		return nil
	}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	rec.mu.Lock()
	if len(rec.entries) != 0 {
		t.Fatalf("expected 0 logs on success, got %d", len(rec.entries))
	}
	rec.mu.Unlock()

	// 2. FloodWait followed by success logs rpc_flood_wait with correlation_id.
	calls := 0
	if err := exec.Do(ctx, RPCMeta{Method: "messages.getHistory", Kind: RPCReadOnly}, func(context.Context) error {
		calls++
		if calls == 1 {
			return tgerr.New(420, "FLOOD_WAIT_1")
		}
		return nil
	}); err != nil {
		t.Fatalf("unexpected error after flood wait retry: %v", err)
	}

	// 3. Permanent error with secret in message logs rpc_failed redacted.
	_ = exec.Do(ctx, RPCMeta{Method: "auth.signIn", Kind: RPCNonIdempotentMutation}, func(context.Context) error {
		return errors.New("RPC_ERROR: token=super-secret-rpc-tok")
	})

	rec.mu.Lock()
	defer rec.mu.Unlock()
	var sawFloodWait, sawFailed bool
	for _, e := range rec.entries {
		if e.fields["correlation_id"] != "cid-rpc-1" {
			t.Errorf("expected correlation_id cid-rpc-1, got %q", e.fields["correlation_id"])
		}
		if e.fields["event"] == "rpc_flood_wait" {
			sawFloodWait = true
		}
		if e.fields["event"] == "rpc_failed" {
			sawFailed = true
			if strings.Contains(e.fields["error"], "super-secret-rpc-tok") {
				t.Errorf("rpc_failed leaked secret: %q", e.fields["error"])
			}
		}
	}
	if !sawFloodWait || !sawFailed {
		t.Fatalf("expected rpc_flood_wait and rpc_failed, got %+v", rec.entries)
	}
}

type denyLimiter struct{}

func (denyLimiter) Reserve(time.Time, []LimitKey, int) Reservation {
	return Reservation{Allowed: false, RetryAfter: 0}
}
func (denyLimiter) Penalize(time.Time, []LimitKey, time.Duration) {}

func TestRPCExecutor_LogsAllTerminalFailurePaths(t *testing.T) {
	rec := &l4dLogger{}
	exec, err := NewRPCExecutor(RPCExecutorConfig{
		Logger:  rec,
		Sleeper: noopSleeper{},
		DefaultPolicy: RetryPolicy{
			MaxAttempts: 2,
			BaseDelay:   time.Millisecond,
			MaxDelay:    time.Millisecond,
		},
	})
	if err != nil {
		t.Fatalf("NewRPCExecutor: %v", err)
	}

	ctx := logging.WithCorrelationID(context.Background(), "cid-rpc-term")

	// 1. Transient exhaustion
	_ = exec.Do(ctx, RPCMeta{Method: "messages.getDialogs", Kind: RPCReadOnly}, func(context.Context) error {
		return errors.New("connection reset by peer")
	})
	// 2. Non-idempotent transient ambiguous
	_ = exec.Do(ctx, RPCMeta{Method: "messages.sendMessage", Kind: RPCNonIdempotentMutation}, func(context.Context) error {
		return errors.New("connection reset by peer")
	})
	// 3. Stale peer without refresher
	_ = exec.Do(ctx, RPCMeta{Method: "messages.sendMessage", Kind: RPCReadOnly}, func(context.Context) error {
		return tgerr.New(400, "PEER_ID_INVALID")
	})

	// 4. Limiter denial
	denyExec, err := NewRPCExecutor(RPCExecutorConfig{
		Logger:  rec,
		Limiter: denyLimiter{},
	})
	if err != nil {
		t.Fatalf("NewRPCExecutor deny: %v", err)
	}
	_ = denyExec.Do(ctx, RPCMeta{Method: "messages.sendMessage", Kind: RPCReadOnly}, func(context.Context) error {
		return nil
	})

	rec.mu.Lock()
	defer rec.mu.Unlock()
	failedCount := 0
	for _, e := range rec.entries {
		if e.fields["event"] == "rpc_failed" {
			failedCount++
			if e.fields["correlation_id"] != "cid-rpc-term" {
				t.Errorf("expected correlation_id cid-rpc-term, got %q", e.fields["correlation_id"])
			}
		}
	}
	if failedCount < 4 {
		t.Fatalf("expected at least 4 rpc_failed terminal events, got %d (%+v)", failedCount, rec.entries)
	}
}

func BenchmarkRPCExecutor_DoSuccess(b *testing.B) {
	exec, err := NewRPCExecutor(RPCExecutorConfig{
		Logger: logging.Nop(),
	})
	if err != nil {
		b.Fatalf("NewRPCExecutor: %v", err)
	}
	ctx := logging.WithCorrelationID(context.Background(), "cid-bench-1")
	meta := RPCMeta{Method: "messages.sendMessage", Kind: RPCReadOnly}
	b.ReportAllocs()
	for b.Loop() {
		_ = exec.Do(ctx, meta, func(context.Context) error { return nil })
	}
}

type tgCaptureTicket struct {
	id   tasks.TaskID
	done chan struct{}
}

func (t *tgCaptureTicket) TaskID() tasks.TaskID   { return t.id }
func (t *tgCaptureTicket) State() tasks.TaskState { return tasks.StateCompleted }
func (t *tgCaptureTicket) Done() <-chan struct{}  { return t.done }
func (t *tgCaptureTicket) Result() (tasks.TaskResult, bool) {
	return tasks.TaskResult{TaskID: t.id, Outcome: tasks.OutcomeCompleted}, true
}
func (t *tgCaptureTicket) Wait(context.Context) (tasks.TaskResult, error) {
	return tasks.TaskResult{TaskID: t.id, Outcome: tasks.OutcomeCompleted}, nil
}

type tgCaptureTaskClient struct {
	submitCID   string
	orderingKey string
	done        chan struct{}
}

func (c *tgCaptureTaskClient) Submit(ctx context.Context, spec tasks.WorkSpec) (tasks.Ticket, error) {
	c.submitCID = logging.CorrelationID(ctx)
	c.orderingKey = spec.OrderingKey
	done := make(chan struct{})
	c.done = done
	go func() {
		defer close(done)
		if spec.Handler != nil {
			_ = spec.Handler(ctx)
		}
		if spec.OnComplete != nil {
			spec.OnComplete(tasks.TaskResult{TaskID: spec.ID, Outcome: tasks.OutcomeCompleted})
		}
	}()
	return &tgCaptureTicket{id: spec.ID, done: done}, nil
}
func (c *tgCaptureTaskClient) Cancel(id tasks.TaskID, cause tasks.Cause) (tasks.CancelReceipt, error) {
	return tasks.CancelReceipt{TaskID: id, Accepted: true, Reason: cause}, nil
}
func (c *tgCaptureTaskClient) CancelScope(tasks.ScopeIdentity, tasks.Cause) int { return 0 }
func (c *tgCaptureTaskClient) Snapshot(tasks.TaskID) (tasks.TaskSnapshot, bool) {
	return tasks.TaskSnapshot{}, false
}

func TestDispatcher_IngressLogsShareEarlyCorrelationID(t *testing.T) {
	obsCore, logs := observer.New(zapcore.DebugLevel)
	logger := zaplog.Wrap(zap.New(obsCore))

	router := core.NewRouter(".")
	router.Register(core.Command{
		Name:       "ping",
		Permission: core.PermissionEveryone,
		Handler:    func(*core.Context) error { return nil },
	})
	d := NewDispatcher(router, core.NewPermissions(100, nil), nil, logger)
	d.SetSelfID(100)

	// No Tasks configured -> dispatch will log peer_resolved (Debug) and command_admission_rejected (Warn).
	msg := &tg.Message{
		ID:      42,
		Out:     true,
		PeerID:  &tg.PeerUser{UserID: 100},
		Message: ".ping",
	}
	_ = d.dispatch(context.Background(), tg.Entities{}, msg)

	var peerCID, rejectCID string
	for _, entry := range logs.All() {
		fields := entry.ContextMap()
		ev, _ := fields["event"].(string)
		cid, _ := fields["correlation_id"].(string)
		switch ev {
		case "peer_resolved":
			peerCID = cid
		case "command_admission_rejected":
			rejectCID = cid
		}
	}
	if peerCID == "" {
		t.Fatalf("expected non-empty correlation_id on peer_resolved, logs=%v", logs.All())
	}
	if rejectCID != peerCID {
		t.Fatalf("expected peer_resolved (%q) and command_admission_rejected (%q) to share correlation_id", peerCID, rejectCID)
	}
}

func TestDispatcher_CorrelationContinuityToTaskEngineAndExecution(t *testing.T) {
	obsCore, logs := observer.New(zapcore.DebugLevel)
	logger := zaplog.Wrap(zap.New(obsCore))

	var handlerCID, handlerCtxCID string
	router := core.NewRouter(".")
	router.Register(core.Command{
		Name:       "ping",
		Permission: core.PermissionEveryone,
		Handler: func(ctx *core.Context) error {
			handlerCID = ctx.CorrelationID
			handlerCtxCID = logging.CorrelationID(ctx.Ctx)
			return nil
		},
	})
	d := NewDispatcher(router, core.NewPermissions(100, nil), nil, logger)
	d.SetSelfID(100)
	tc := &tgCaptureTaskClient{}
	d.SetTasks(tc)

	msg := &tg.Message{
		ID:      77,
		Out:     true,
		PeerID:  &tg.PeerUser{UserID: 100},
		Message: ".ping",
	}
	if err := d.dispatch(context.Background(), tg.Entities{}, msg); err != nil {
		t.Fatalf("dispatch error: %v", err)
	}
	<-tc.done

	var peerCID string
	for _, entry := range logs.All() {
		fields := entry.ContextMap()
		if ev, _ := fields["event"].(string); ev == "peer_resolved" {
			peerCID, _ = fields["correlation_id"].(string)
		}
	}
	if peerCID == "" {
		t.Fatal("expected non-empty peer_resolved correlation_id")
	}
	if tc.submitCID != peerCID {
		t.Fatalf("TaskEngine Submit correlation_id = %q, want %q", tc.submitCID, peerCID)
	}
	if handlerCID != peerCID || handlerCtxCID != peerCID {
		t.Fatalf("execution correlation_ids = (%q, %q), want %q", handlerCID, handlerCtxCID, peerCID)
	}
	if !strings.HasPrefix(tc.orderingKey, "msg:") {
		t.Fatalf("expected OrderingKey to preserve msg: prefix, got %q", tc.orderingKey)
	}
}
