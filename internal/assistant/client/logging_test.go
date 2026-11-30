package client

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/assistant/command"
	assistantdeeplink "github.com/inipew/goultroid/internal/assistant/deeplink"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/logging/zaplog"
	"github.com/inipew/goultroid/internal/tasks"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type failingDeepLinkTicket struct {
	id  tasks.TaskID
	res tasks.TaskResult
}

func (t *failingDeepLinkTicket) TaskID() tasks.TaskID   { return t.id }
func (t *failingDeepLinkTicket) State() tasks.TaskState { return tasks.StateFailed }
func (t *failingDeepLinkTicket) Done() <-chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}
func (t *failingDeepLinkTicket) Result() (tasks.TaskResult, bool)               { return t.res, true }
func (t *failingDeepLinkTicket) Wait(context.Context) (tasks.TaskResult, error) { return t.res, nil }

type failingDeepLinkTaskClient struct{}

func (c *failingDeepLinkTaskClient) Submit(_ context.Context, spec tasks.WorkSpec) (tasks.Ticket, error) {
	return &failingDeepLinkTicket{
		id: spec.ID,
		res: tasks.TaskResult{
			TaskID:  spec.ID,
			Outcome: tasks.OutcomeFailed,
			Failure: tasks.FailureInfo{
				Code:    "handler_failed",
				Message: "SECRET_RAW_TASK_FAILURE_PAYLOAD",
			},
		},
	}, nil
}
func (c *failingDeepLinkTaskClient) Cancel(id tasks.TaskID, cause tasks.Cause) (tasks.CancelReceipt, error) {
	return tasks.CancelReceipt{TaskID: id, Accepted: true, Reason: cause}, nil
}
func (c *failingDeepLinkTaskClient) CancelScope(tasks.ScopeIdentity, tasks.Cause) int { return 0 }
func (c *failingDeepLinkTaskClient) Snapshot(tasks.TaskID) (tasks.TaskSnapshot, bool) {
	return tasks.TaskSnapshot{}, false
}

func TestDispatchDeepLink_NeverLogsRawFailureMessage(t *testing.T) {
	obsCore, logs := observer.New(zapcore.WarnLevel)
	c := NewAssistantClient(1, "hash", "token", zaplog.Wrap(zap.New(obsCore)))
	router := newStartDeepLinkRouter(t, &startDeepLinkProvider{
		scope: tasks.ScopeIdentity{Owner: "plugin:test", Generation: 1},
	})
	token, err := router.Issue(context.Background(), assistantdeeplink.IssueRequest{
		Kind: "test", Payload: "opaque", ActorID: 55, SingleUse: true, TTL: time.Hour,
	})
	if err != nil {
		t.Fatalf("Issue deep-link token: %v", err)
	}
	c.SetDeepLinkRouter(router)
	c.SetTasks(&failingDeepLinkTaskClient{})

	ctx := logging.WithCorrelationID(context.Background(), "cid-deeplink-1")
	_ = c.dispatchDeepLink(&command.Context{
		Ctx:      ctx,
		Peer:     &tg.InputPeerUser{UserID: 55},
		SenderID: 55,
	}, token.ID)

	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("expected 1 warning log entry, got %d: %+v", len(entries), entries)
	}
	fields := entries[0].ContextMap()
	if got, _ := fields["failure_code"].(string); got != "handler_failed" {
		t.Fatalf("expected failure_code=handler_failed, got %q", got)
	}
	if got, _ := fields["outcome"].(string); got != string(tasks.OutcomeFailed) {
		t.Fatalf("expected outcome=%q, got %q", tasks.OutcomeFailed, got)
	}
	if got, _ := fields["correlation_id"].(string); got != "cid-deeplink-1" {
		t.Fatalf("expected correlation_id=cid-deeplink-1, got %q", got)
	}
	if _, hasRaw := fields["failure"]; hasRaw {
		t.Fatalf("unexpected raw failure field in %+v", fields)
	}
	for k, v := range fields {
		if s, ok := v.(string); ok && strings.Contains(s, "SECRET_RAW_TASK_FAILURE_PAYLOAD") {
			t.Fatalf("field %s leaked raw failure message: %q", k, s)
		}
	}
}
