package settings

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/logging/zaplog"
	"github.com/inipew/goultroid/internal/settings"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

type failingResolveSettingsDB struct {
	*mockSettingsDB
	err error
}

func (m *failingResolveSettingsDB) GetEffectiveSetting(context.Context, string, string, int64, int64) (*settings.SettingItem, error) {
	return nil, m.err
}

func TestSettingsPlugin_SetLoggerNilAndProductionPathRedactsSensitiveError(t *testing.T) {
	db := &failingResolveSettingsDB{
		mockSettingsDB: newMockSettingsDB(),
		err:            errors.New("db error for https://user:setpw@example.com/cfg?token=SECRET_SETTING_VALUE"),
	}
	svc := settings.NewService(db, nil, nil)

	obsCore, logs := observer.New(zapcore.DebugLevel)
	p := New(svc)
	p.SetLogger(nil)
	if p.logger == nil {
		t.Fatal("expected SetLogger(nil) to default to non-nil Nop logger")
	}
	p.SetLogger(zaplog.Wrap(zap.New(obsCore)))

	ctx := logging.WithCorrelationID(context.Background(), "cid-settings-1")
	cmdCtx := &core.Context{
		Ctx:      ctx,
		Sender:   &core.User{ID: 100},
		Chat:     &core.Chat{ID: 100, Type: "private"},
		PeerID:   &tg.InputPeerUser{UserID: 100, AccessHash: 1},
		Telegram: core.TelegramCapabilities{MessageActions: &core.MockTelegramServicer{}},
	}
	if err := p.handleSettingsCommand(cmdCtx); err != nil {
		t.Fatalf("handleSettingsCommand error: %v", err)
	}

	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("expected 1 debug log entry, got %d", len(entries))
	}
	fields := entries[0].ContextMap()
	if got, _ := fields["component"].(string); got != "settings" {
		t.Fatalf("expected component=settings, got %q", got)
	}
	if got, _ := fields["operation"].(string); got != "menu" {
		t.Fatalf("expected operation=menu, got %q", got)
	}
	if got, _ := fields["event"].(string); got != "resolve_inline_pref_failed" {
		t.Fatalf("expected event=resolve_inline_pref_failed, got %q", got)
	}
	if got, _ := fields["correlation_id"].(string); got != "cid-settings-1" {
		t.Fatalf("expected correlation_id=cid-settings-1, got %q", got)
	}
	for k, v := range fields {
		if s, ok := v.(string); ok {
			for _, forbidden := range []string{"SECRET_SETTING_VALUE", "setpw"} {
				if strings.Contains(s, forbidden) {
					t.Fatalf("field %s leaked %q in %q", k, forbidden, s)
				}
			}
		}
	}
}
