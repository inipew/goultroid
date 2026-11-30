package downloader

import (
	"context"
	"strings"
	"testing"

	"github.com/inipew/goultroid/internal/logging"
	"github.com/inipew/goultroid/internal/logging/zaplog"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestDownloaderPlugin_SetLoggerNilAndCookieSnapshotFailureRedaction(t *testing.T) {
	scope := newTestCookieScope(t)
	currentKey := strings.Repeat("a", 64)
	store := newYouTubeCookieStore(scope, func(k string) string {
		if k == cookieSecretEnvVar {
			return currentKey
		}
		return ""
	})
	if err := store.SaveValidatedCookies(context.Background(), []byte("# Netscape HTTP Cookie File\n.youtube.com\tTRUE\t/\tTRUE\t2147483647\tSID\tSECRET_COOKIE_VAL\n")); err != nil {
		t.Fatalf("SaveValidatedCookies failed: %v", err)
	}
	// Rotate to a wrong key so LoadDecryptedCookies fails in production acquireYouTubeCookieSnapshot.
	currentKey = strings.Repeat("b", 64)

	obsCore, logs := observer.New(zapcore.WarnLevel)
	p := New()
	p.SetLogger(nil)
	if p.getLogger() == nil {
		t.Fatal("expected SetLogger(nil) to default to non-nil Nop logger")
	}
	p.SetLogger(zaplog.Wrap(zap.New(obsCore)))
	p.files = scope
	p.cookieStore = store

	ctx := logging.WithCorrelationID(context.Background(), "cid-dl-1")
	_, cleanup, err := p.acquireYouTubeCookieSnapshot(ctx)
	if cleanup != nil {
		cleanup()
	}
	if err == nil {
		t.Fatal("expected acquireYouTubeCookieSnapshot to fail with wrong key")
	}

	entries := logs.All()
	if len(entries) != 1 {
		t.Fatalf("expected 1 warning log entry, got %d", len(entries))
	}
	fields := entries[0].ContextMap()
	if got, _ := fields["component"].(string); got != "downloader" {
		t.Fatalf("expected component=downloader, got %q", got)
	}
	if got, _ := fields["operation"].(string); got != "cookies" {
		t.Fatalf("expected operation=cookies, got %q", got)
	}
	if got, _ := fields["event"].(string); got != "cookie_snapshot_load_failed" {
		t.Fatalf("expected event=cookie_snapshot_load_failed, got %q", got)
	}
	if got, _ := fields["correlation_id"].(string); got != "cid-dl-1" {
		t.Fatalf("expected correlation_id=cid-dl-1, got %q", got)
	}
	for k, v := range fields {
		if s, ok := v.(string); ok {
			for _, forbidden := range []string{"SECRET_COOKIE_VAL", strings.Repeat("a", 64), strings.Repeat("b", 64)} {
				if strings.Contains(s, forbidden) {
					t.Fatalf("field %s leaked %q in %q", k, forbidden, s)
				}
			}
		}
	}
}
