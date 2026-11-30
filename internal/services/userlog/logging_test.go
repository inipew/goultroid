package userlog

import (
	"context"
	"errors"
	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/logging/zaplog"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
	"strings"
	"testing"
)

type failingUserlogRepo struct {
	getDestErr    error
	getSettingErr error
}

func (r *failingUserlogRepo) InitSchema(context.Context) error { return nil }
func (r *failingUserlogRepo) GetUserLogSetting(_ context.Context, key string) (string, error) {
	if key == SettingLogDestination || key == SettingLogChatID {
		if r.getDestErr != nil {
			return "", r.getDestErr
		}
		if key == SettingLogDestination {
			return `{"type":"chat","id":123,"access_hash":456}`, nil
		}
		return "", nil
	}
	return "", r.getSettingErr
}
func (r *failingUserlogRepo) SetUserLogSetting(context.Context, string, string) error { return nil }

type failingUserlogSender struct {
	err error
}

func (s *failingUserlogSender) SendMessage(context.Context, tg.InputPeerClass, string) (*tg.Message, error) {
	return nil, s.err
}

func TestService_NilLoggerDefaultsToNop(t *testing.T) {
	svc := NewService(&failingUserlogRepo{getDestErr: errors.New("boom")}, nil, nil)
	if svc.logger == nil {
		t.Fatal("expected nil logger to normalize to logging.Nop()")
	}
	if err := svc.sendToLogChat(context.Background(), "hello"); err == nil {
		t.Fatal("expected destination error")
	}
}

func TestService_DeliveryFailureCorrelationPreservation(t *testing.T) {
	obsCore, logs := observer.New(zapcore.WarnLevel)
	svc := NewService(
		&failingUserlogRepo{},
		&failingUserlogSender{err: errors.New("rpc timeout")},
		zaplog.Wrap(zap.New(obsCore)),
	)

	// 1. Context with CID -> correlation_id emitted verbatim.
	ctxWithCID := logging.WithCorrelationID(context.Background(), "cid-ulog-deliv-1")
	_ = svc.sendToLogChat(ctxWithCID, "test")

	// 2. Context without CID -> correlation_id omitted (no synthetic CID).
	_ = svc.sendToLogChat(context.Background(), "test")

	entries := logs.All()
	if len(entries) != 2 {
		t.Fatalf("expected 2 warning log entries, got %d", len(entries))
	}

	f1 := entries[0].ContextMap()
	if got, _ := f1["component"].(string); got != "userlog" {
		t.Fatalf("expected component=userlog, got %q", got)
	}
	if got, _ := f1["operation"].(string); got != "delivery" {
		t.Fatalf("expected operation=delivery, got %q", got)
	}
	if got, _ := f1["event"].(string); got != "delivery_failed" {
		t.Fatalf("expected event=delivery_failed, got %q", got)
	}
	if got, _ := f1["correlation_id"].(string); got != "cid-ulog-deliv-1" {
		t.Fatalf("expected correlation_id=cid-ulog-deliv-1, got %q", got)
	}

	f2 := entries[1].ContextMap()
	if _, hasCID := f2["correlation_id"]; hasCID {
		t.Fatalf("expected no synthetic correlation_id when caller ctx lacks CID, got %v", f2["correlation_id"])
	}
}

func TestService_SettingLookupFailureCorrelationPreservation(t *testing.T) {
	obsCore, logs := observer.New(zapcore.ErrorLevel)
	svc := NewService(
		&failingUserlogRepo{getSettingErr: errors.New("sqlite busy")},
		nil,
		zaplog.Wrap(zap.New(obsCore)),
	)

	// 1. Context with CID -> correlation_id emitted verbatim.
	ctxWithCID := logging.WithCorrelationID(context.Background(), "cid-ulog-set-1")
	_ = svc.LogMention(ctxWithCID, "chat", "alice", 10, "hi")

	// 2. Context without CID -> correlation_id omitted.
	_ = svc.LogMention(context.Background(), "chat", "alice", 10, "hi")

	entries := logs.All()
	if len(entries) != 2 {
		t.Fatalf("expected 2 error log entries, got %d", len(entries))
	}

	f1 := entries[0].ContextMap()
	if got, _ := f1["component"].(string); got != "userlog" {
		t.Fatalf("expected component=userlog, got %q", got)
	}
	if got, _ := f1["operation"].(string); got != "mention" {
		t.Fatalf("expected operation=mention, got %q", got)
	}
	if got, _ := f1["event"].(string); got != "setting_lookup_failed" {
		t.Fatalf("expected event=setting_lookup_failed, got %q", got)
	}
	if got, _ := f1["error_code"].(string); got != "setting_lookup_failed" {
		t.Fatalf("expected error_code=setting_lookup_failed, got %q", got)
	}
	if got, _ := f1["correlation_id"].(string); got != "cid-ulog-set-1" {
		t.Fatalf("expected correlation_id=cid-ulog-set-1, got %q", got)
	}

	f2 := entries[1].ContextMap()
	if _, hasCID := f2["correlation_id"]; hasCID {
		t.Fatalf("expected no synthetic correlation_id when caller ctx lacks CID, got %v", f2["correlation_id"])
	}
}

type r2MockRepo struct {
	settings map[string]string
}

func (r *r2MockRepo) InitSchema(context.Context) error { return nil }

func (r *r2MockRepo) GetUserLogSetting(_ context.Context, key string) (string, error) {
	return r.settings[key], nil
}

func (r *r2MockRepo) SetUserLogSetting(_ context.Context, key, val string) error {
	r.settings[key] = val
	return nil
}

type r2MockSender struct {
	sent []string
}

func (s *r2MockSender) SendMessage(_ context.Context, _ tg.InputPeerClass, text string) (*tg.Message, error) {
	s.sent = append(s.sent, text)
	return &tg.Message{ID: len(s.sent)}, nil
}

func TestUserLog_RedactsSecretsInPMMentionAndActions(t *testing.T) {
	repo := &r2MockRepo{
		settings: map[string]string{
			SettingLogDestination: `{"id":12345,"type":"chat"}`,
		},
	}
	sender := &r2MockSender{}
	svc := NewService(repo, sender, logging.Nop())

	ctx := context.Background()
	if err := svc.LogPM(ctx, "Alice", 10, `my token=secret123 and https://user:pw@example.com/p?api_key=abc`); err != nil {
		t.Fatalf("LogPM: %v", err)
	}
	if err := svc.LogMention(ctx, "Group", "Bob", 20, `Bearer my-jwt-token password="my secret"`); err != nil {
		t.Fatalf("LogMention: %v", err)
	}
	if err := svc.LogActionDetailed(ctx, "ban", 30, "Eve", 1, "Group", `x-api-key=leak1`, false, `https://example.com/?token=leak2`); err != nil {
		t.Fatalf("LogActionDetailed: %v", err)
	}

	if len(sender.sent) != 3 {
		t.Fatalf("expected 3 messages sent, got %d", len(sender.sent))
	}
	joined := strings.Join(sender.sent, "\n")
	for _, bad := range []string{"secret123", "pw", "abc", "my-jwt-token", "my secret", "leak1", "leak2"} {
		if strings.Contains(joined, bad) {
			t.Errorf("UserLog output leaked %q in:\n%s", bad, joined)
		}
	}
}

func TestUserLog_PreservesNormalProseAndEscapesHTML(t *testing.T) {
	repo := &r2MockRepo{
		settings: map[string]string{
			SettingLogDestination: `{"id":12345,"type":"chat"}`,
		},
	}
	sender := &r2MockSender{}
	svc := NewService(repo, sender, logging.Nop())

	prose := "please check the token guide & password policy <script>alert(1)</script> for key details"
	if err := svc.LogPM(context.Background(), "Alice", 10, prose); err != nil {
		t.Fatalf("LogPM: %v", err)
	}
	if len(sender.sent) != 1 {
		t.Fatalf("expected 1 message, got %d", len(sender.sent))
	}
	out := sender.sent[0]
	for _, keep := range []string{"token guide", "password policy", "key details"} {
		if !strings.Contains(out, keep) {
			t.Errorf("normal prose %q was falsely redacted in %q", keep, out)
		}
	}
	if strings.Contains(out, "<script>") {
		t.Errorf("raw HTML tag was not escaped in %q", out)
	}
}
