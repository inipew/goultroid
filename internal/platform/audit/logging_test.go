package audit

import (
	"context"
	"testing"

	"github.com/inipew/goultroid/internal/logging/zaplog"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestService_RecordEmitsAllowlistedTypedFields(t *testing.T) {
	obsCore, logs := observer.New(zapcore.InfoLevel)
	svc := NewService(zaplog.Wrap(zap.New(obsCore)), 8)

	err := svc.Record(context.Background(), AuditEvent{
		ActorID: 42,
		Action:  "secret_lookup",
		Target:  "BOT_TOKEN",
		Details: map[string]any{
			"found":          true,
			"secret_present": true,
			"owner_present":  true,
			"arg_count":      2,
			"raw_secret":     "should-be-dropped",
		},
	})
	if err != nil {
		t.Fatalf("Record failed: %v", err)
	}
	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("expected 1 log entry, got %d", len(entries))
	}
	fields := entries[0].ContextMap()
	if got, ok := fields["found"].(bool); !ok || !got {
		t.Fatalf("expected typed bool found=true, got %#v", fields["found"])
	}
	if got, ok := fields["value_present"].(bool); !ok || !got {
		t.Fatalf("expected typed bool value_present=true, got %#v", fields["value_present"])
	}
	if got, ok := fields["owner_present"].(bool); !ok || !got {
		t.Fatalf("expected typed bool owner_present=true, got %#v", fields["owner_present"])
	}
	if got, ok := fields["arg_count"].(int64); !ok || got != 2 {
		t.Fatalf("expected typed int arg_count=2, got %#v", fields["arg_count"])
	}
	if _, leaked := fields["raw_secret"]; leaked {
		t.Fatalf("unexpected non-allowlisted field raw_secret in %+v", fields)
	}

	recent := svc.Recent(1)
	if len(recent) != 1 {
		t.Fatalf("expected 1 retained audit event, got %d", len(recent))
	}
	if got, ok := recent[0].Details["secret_present"].(bool); !ok || !got {
		t.Fatalf("expected ring buffer Details[secret_present]=true, got %#v", recent[0].Details["secret_present"])
	}
	if got, ok := recent[0].Details["owner_present"].(bool); !ok || !got {
		t.Fatalf("expected ring buffer Details[owner_present]=true, got %#v", recent[0].Details["owner_present"])
	}
	if _, leaked := recent[0].Details["raw_secret"]; leaked {
		t.Fatalf("unexpected non-allowlisted field raw_secret in ring buffer: %+v", recent[0].Details)
	}
}
