package admin

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/logging/zaplog"
	moderationSvc "github.com/inipew/goultroid/internal/services/moderation"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type failingMuteAdminService struct {
	mockService
	err error
}

func (s *failingMuteAdminService) MuteUser(context.Context, tg.InputPeerClass, tg.InputPeerClass, int) error {
	return s.err
}

func TestAdminModeration_RedactsErrorThroughLoggingFacade(t *testing.T) {
	obsCore, logs := observer.New(zapcore.WarnLevel)
	logger := zaplog.Wrap(zap.New(obsCore))

	repo := &p7iWarningRepo{}
	svc := moderationSvc.NewService(repo, &failingMuteAdminService{
		err: errors.New("rpc failed via https://user:adminpw@example.com/hook?token=admin-secret-tok"),
	}, logger)

	peer := &tg.InputPeerChannel{ChannelID: 1, AccessHash: 2}
	userPeer := &tg.InputPeerUser{UserID: 2, AccessHash: 3}
	_, err := svc.Warn(context.Background(), peer, userPeer, 1, 2, "spam", 99, 1, moderationSvc.ActionMute)
	if err == nil {
		t.Fatal("expected WarnUser enforcement error")
	}

	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("expected 1 warning log entry, got %d", len(entries))
	}
	fields := entries[0].ContextMap()
	if got, _ := fields["component"].(string); got != "moderation" {
		t.Fatalf("expected component=moderation, got %q", got)
	}
	for k, v := range fields {
		if s, ok := v.(string); ok {
			for _, forbidden := range []string{"admin-secret-tok", "adminpw"} {
				if strings.Contains(s, forbidden) {
					t.Fatalf("field %s leaked %q in %q", k, forbidden, s)
				}
			}
		}
	}
}
