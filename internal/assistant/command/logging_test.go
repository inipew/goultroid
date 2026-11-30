package command_test

import (
	"context"
	"strings"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/assistant/command"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/execution"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/services/savedresponse"
	"github.com/inipew/goultroid/internal/tasks"
)

type captureCorrelationTaskClient struct {
	submitCID string
	inner     inlineTaskClient
}

func (c *captureCorrelationTaskClient) Submit(ctx context.Context, spec tasks.WorkSpec) (tasks.Ticket, error) {
	c.submitCID = logging.CorrelationID(ctx)
	return c.inner.Submit(ctx, spec)
}
func (c *captureCorrelationTaskClient) Cancel(id tasks.TaskID, cause tasks.Cause) (tasks.CancelReceipt, error) {
	return c.inner.Cancel(id, cause)
}
func (c *captureCorrelationTaskClient) CancelScope(scope tasks.ScopeIdentity, cause tasks.Cause) int {
	return c.inner.CancelScope(scope, cause)
}
func (c *captureCorrelationTaskClient) Snapshot(id tasks.TaskID) (tasks.TaskSnapshot, bool) {
	return c.inner.Snapshot(id)
}

func TestRouter_CanonicalTaskReceivesOpaqueCorrelationID(t *testing.T) {
	r := command.NewRouter(logging.Nop())
	coreRouter := core.NewRouter(".")
	const senderID int64 = 987654321

	var handlerCID string
	var handlerCtxCID string
	coreRouter.Register(core.Command{
		Name:       "cidprobe",
		Permission: core.PermissionEveryone,
		Invocation: core.InvocationPolicy{Assistant: core.InvocationAnyone},
		Surfaces:   execution.SurfaceAssistant,
		Handler: func(ctx *core.Context) error {
			handlerCID = ctx.CorrelationID
			handlerCtxCID = logging.CorrelationID(ctx.Ctx)
			return nil
		},
	})
	r.SetCoreRouter(coreRouter)
	r.SetOwner(senderID, nil)

	tc := &captureCorrelationTaskClient{}
	r.SetTasks(tc)

	err := r.DispatchMessageContext(context.Background(), senderID, &tg.InputPeerUser{UserID: senderID}, "/cidprobe", command.MessageContext{
		Chat:      core.Chat{ID: senderID, Type: "private"},
		MessageID: 1,
	}, nil)
	if err != nil {
		t.Fatalf("DispatchMessage error: %v", err)
	}
	if tc.submitCID == "" {
		t.Fatal("expected non-empty correlation_id in TaskEngine Submit context")
	}
	if strings.Contains(tc.submitCID, "987654321") {
		t.Fatalf("correlation_id must be opaque and never contain senderID, got %q", tc.submitCID)
	}
	if handlerCID != tc.submitCID {
		t.Fatalf("handler ctx.CorrelationID = %q, want %q", handlerCID, tc.submitCID)
	}
	if handlerCtxCID != tc.submitCID {
		t.Fatalf("handler logging.CorrelationID(ctx.Ctx) = %q, want %q", handlerCtxCID, tc.submitCID)
	}
}

func TestRouter_SavedResponseTaskReceivesOpaqueCorrelationID(t *testing.T) {
	bindings, _, _, _ := newSavedResponseCommandFixture(t, "cidsaved", savedresponse.NewHTML("ok"))
	delivery := savedresponse.NewResponseDelivery(savedresponse.NewService(nil))

	r := command.NewRouter(logging.Nop())
	r.SetSavedResponseBindings(bindings, delivery)
	tc := &captureCorrelationTaskClient{}
	r.SetTasks(tc)

	const senderID int64 = 987654321
	fake := &fakeInteraction{}
	err := dispatchTest(r, context.Background(), senderID, &tg.InputPeerUser{UserID: senderID}, "/cidsaved", fake)
	if err != nil {
		t.Fatalf("savedresponse dispatch error: %v", err)
	}
	if tc.submitCID == "" {
		t.Fatal("expected non-empty correlation_id in savedresponse TaskEngine Submit context")
	}
	if strings.Contains(tc.submitCID, "987654321") {
		t.Fatalf("savedresponse correlation_id must not contain senderID, got %q", tc.submitCID)
	}
}
