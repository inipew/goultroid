package afk

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/logging/zaplog"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type failingSendAFKService struct {
	mockService
	err error
}

func (s *failingSendAFKService) SendMessage(context.Context, tg.InputPeerClass, string) (*tg.Message, error) {
	return nil, s.err
}

func TestAFKPlugin_SetLoggerNilAndRedactsCorrelationLogs(t *testing.T) {
	obsCore, logs := observer.New(zapcore.DebugLevel)
	p := New(nil, 100, func() core.TelegramServicer {
		return &failingSendAFKService{err: errors.New("send failed to https://user:pw@example.com/p?token=afk-secret-tok")}
	})
	p.SetLogger(nil)
	if p.getLogger() == nil {
		t.Fatal("expected SetLogger(nil) to default to non-nil Nop logger")
	}
	p.SetLogger(zaplog.Wrap(zap.New(obsCore)))
	p.state.Store(&afkState{isAFK: true, reason: "SECRET_AFK_REASON_TEXT", since: time.Now().Add(-time.Minute)})
	p.autoReply.Store(true)

	ctx := logging.WithCorrelationID(context.Background(), "cid-afk-1")
	msg := &tg.Message{
		ID:      10,
		Out:     false,
		PeerID:  &tg.PeerUser{UserID: 200},
		FromID:  &tg.PeerUser{UserID: 200},
		Message: "SECRET_USER_BODY_MESSAGE",
	}
	entities := tg.Entities{
		Users: map[int64]*tg.User{
			200: {ID: 200, AccessHash: 12345},
		},
	}
	if err := handleMessageEvent(p, ctx, entities, msg, false, ""); err != nil {
		t.Fatalf("handleMessageEvent error: %v", err)
	}

	entries := logs.All()
	if len(entries) == 0 {
		t.Fatal("expected at least 1 AFK warning log entry")
	}
	for _, entry := range entries {
		fields := entry.ContextMap()
		if got, _ := fields["component"].(string); got != "afk" {
			t.Fatalf("expected component=afk, got %q", got)
		}
		if got, _ := fields["correlation_id"].(string); got != "cid-afk-1" {
			t.Fatalf("expected correlation_id=cid-afk-1, got %q", got)
		}
		for k, v := range fields {
			if s, ok := v.(string); ok {
				for _, forbidden := range []string{"SECRET_USER_BODY_MESSAGE", "SECRET_AFK_REASON_TEXT", "afk-secret-tok", "pw"} {
					if strings.Contains(s, forbidden) {
						t.Fatalf("field %s leaked %q in %q", k, forbidden, s)
					}
				}
			}
		}
	}
}
