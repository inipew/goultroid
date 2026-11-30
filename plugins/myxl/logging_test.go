package myxl

import (
	"strings"
	"testing"
	"time"

	"github.com/inipew/goultroid/internal/logging/zaplog"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestMyXLPlugin_SetLoggerNilAndMaintenanceLogsNeverLeakSecrets(t *testing.T) {
	obsCore, logs := observer.New(zapcore.InfoLevel)
	p := New(nil, nil)
	p.SetLogger(nil)
	if p.getLogger() == nil {
		t.Fatal("expected SetLogger(nil) to default to non-nil Nop logger")
	}
	p.SetLogger(zaplog.Wrap(zap.New(obsCore)))

	p.logMaintenanceStarted("scheduler")
	p.logMaintenanceFinished(&MaintenanceRunSummary{
		ID:                99,
		Status:            RunStatusPartialFailure,
		Duration:          150 * time.Millisecond,
		TotalAccounts:     1,
		RefreshedCount:    0,
		FailedCount:       1,
		SkippedCount:      0,
		AlreadyFreshCount: 0,
	}, []AccountMaintenanceOutcome{
		{
			MSISDN: "081234567890",
			Status: StatusAuthenticationRejected,
			Detail: "OTP=999888 access_token=tok-abc refresh_token=ref-xyz",
		},
	}, nil)

	entries := logs.All()
	if len(entries) != 2 {
		t.Fatalf("expected 2 maintenance log entries, got %d", len(entries))
	}
	for _, entry := range entries {
		fields := entry.ContextMap()
		if got, _ := fields["component"].(string); got != "myxl" {
			t.Fatalf("expected component=myxl, got %q", got)
		}
		for k, v := range fields {
			if s, ok := v.(string); ok {
				for _, forbidden := range []string{"081234567890", "999888", "tok-abc", "ref-xyz"} {
					if strings.Contains(s, forbidden) {
						t.Fatalf("field %s leaked %q in %q", k, forbidden, s)
					}
				}
			}
		}
	}
}
