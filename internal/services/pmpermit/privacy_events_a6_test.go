package pmpermit

import (
	"context"
	"testing"
	"time"

	"github.com/inipew/goultroid/internal/core"
	"github.com/inipew/goultroid/internal/logging"
)

func TestA6PMPermitEventRedactsReasonsAndTelegramErrors(t *testing.T) {
	bus := core.NewEventBus()
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer bus.Close()
	svc := NewService(nil, nil, 1001, nil, logging.Nop())
	svc.SetEventBus(bus)

	received := make(chan *core.PMPermitEvent, 4)
	unsubscribe := bus.Subscribe(core.EventTypePMPermit, func(event core.Event) {
		if action, ok := event.(*core.PMPermitEvent); ok {
			received <- action
		}
	})
	defer unsubscribe()

	const privateData = "private-telegram-token-never-publish"
	for _, tc := range []struct {
		action     string
		reason     string
		errorText  string
		wantReason string
		wantError  string
	}{
		{action: "block", reason: privateData, errorText: privateData, wantReason: "blocked", wantError: "operation_failed"},
		{action: "approve", reason: privateData, wantReason: "approved"},
		{action: "warn", reason: privateData, wantReason: "warning"},
	} {
		svc.publishEvent(tc.action, 500, privateData, 2, tc.reason, tc.errorText == "", tc.errorText)
		select {
		case event := <-received:
			if event.Action != tc.action || event.UserID != 500 || event.WarnCount != 2 {
				t.Fatalf("lost non-sensitive context: %+v", event)
			}
			if event.Reason != tc.wantReason || event.Error != tc.wantError || event.TargetName != "" {
				t.Fatalf("event contains sensitive data or wrong diagnostic: %+v", event)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("event %s not delivered to active subscriber", tc.action)
		}
	}
}

func TestPMPermitEvent_StateAndMaxWarnsContract(t *testing.T) {
	bus := core.NewEventBus()
	if err := bus.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer bus.Close()

	received := make(chan *core.PMPermitEvent, 4)
	unsubscribe := bus.Subscribe(core.EventTypePMPermit, func(event core.Event) {
		if evt, ok := event.(*core.PMPermitEvent); ok {
			received <- evt
		}
	})
	defer unsubscribe()

	svc := NewService(nil, nil, 100, nil, logging.Nop())
	svc.SetMaxWarns(4)
	svc.SetEventBus(bus)

	svc.publishEvent("warn", 700, "secret name", 2, "warning 2/4", true, "")
	svc.publishEvent("block", 700, "secret name", 4, "exceeded pm warning threshold", true, "")

	e1 := <-received
	if e1.State != "pending" || e1.MaxWarns != 4 || e1.WarnCount != 2 || e1.TargetName != "" {
		t.Fatalf("unexpected warn event: %+v", e1)
	}
	e2 := <-received
	if e2.State != "blocked" || e2.MaxWarns != 4 || e2.Reason != "warning_threshold" || e2.TargetName != "" {
		t.Fatalf("unexpected threshold block event: %+v", e2)
	}
}
