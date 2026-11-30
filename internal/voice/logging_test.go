package voice_test

import (
	"context"
	"testing"

	"github.com/inipew/goultroid/internal/logging/zaplog"
	"github.com/inipew/goultroid/internal/voice"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestService_PlayOmitsExternalTitleFromLogs(t *testing.T) {
	obsCore, logs := observer.New(zapcore.InfoLevel)
	svc := voice.NewService(voice.NewMockBackend(), nil, nil, zaplog.Wrap(zap.New(obsCore)))
	defer svc.Stop(context.Background(), 777)

	_, _, err := svc.Play(context.Background(), 777, voice.Source{
		Title:     "Private Song Title?token=secret",
		SourceURL: "https://example.com/audio.mp3",
	})
	if err != nil {
		t.Fatalf("Play failed: %v", err)
	}

	entries := logs.All()
	if len(entries) == 0 {
		t.Fatal("expected at least 1 voice playback log entry")
	}
	for _, entry := range entries {
		fields := entry.ContextMap()
		if _, hasTitle := fields["title"]; hasTitle {
			t.Fatalf("voice log must not emit external title field: %+v", fields)
		}
	}
}
