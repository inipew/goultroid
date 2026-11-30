package client

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/inipew/goultroid/internal/logging"
)

func TestAssistantClientStopTimeoutCanBeRetried(t *testing.T) {
	done := make(chan struct{})
	c := &AssistantClient{
		logger:    logging.Nop(),
		lifecycle: NewLifecycle(),
		runDone:   done,
		cancel:    func() {},
	}
	c.lifecycle.SetState(StateRunning)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := c.Stop(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Stop() error = %v, want context deadline exceeded", err)
	}
	if got := c.lifecycle.State(); got != StateStopping {
		t.Fatalf("state after timed-out Stop() = %v, want stopping", got)
	}

	result := make(chan error, 1)
	go func() { result <- c.Stop(context.Background()) }()
	select {
	case err := <-result:
		t.Fatalf("retry returned before client stopped: %v", err)
	case <-time.After(10 * time.Millisecond):
	}

	c.lifecycle.SetState(StateStopped)
	close(done)
	if err := <-result; err != nil {
		t.Fatalf("retried Stop() error = %v", err)
	}
}

func TestAssistantClientStartWaitsForFailedRunToExit(t *testing.T) {
	previousDone := make(chan struct{})
	c := NewAssistantClient(1234, "hash", "test-token", logging.Nop())
	c.mu.Lock()
	c.runDone = previousDone
	c.mu.Unlock()
	c.lifecycle.SetState(StateFailed)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := make(chan error, 1)
	go func() { started <- c.Start(ctx) }()

	select {
	case err := <-started:
		t.Fatalf("Start returned before failed run exited: %v", err)
	case <-time.After(20 * time.Millisecond):
	}

	close(previousDone)
	if err := <-started; err != nil {
		t.Fatalf("Start after failed run exit: %v", err)
	}
	cancel()
	if err := c.Stop(context.Background()); err != nil {
		t.Fatalf("Stop after restart: %v", err)
	}
}

func TestAssistantClientStartRejectsStoppingState(t *testing.T) {
	c := NewAssistantClient(1234, "hash", "test-token", logging.Nop())
	c.lifecycle.SetState(StateStopping)
	if err := c.Start(context.Background()); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("Start error = %v, want ErrAlreadyRunning", err)
	}
}

func TestAssistantClientStartDoesNotWaitForTelegramReadiness(t *testing.T) {
	c := NewAssistantClient(1234, "hash", "test-token", logging.Nop())
	ctx, cancel := context.WithCancel(context.Background())

	startedAt := time.Now()
	if err := c.Start(ctx); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	if elapsed := time.Since(startedAt); elapsed > 100*time.Millisecond {
		t.Fatalf("Start() blocked for Telegram readiness: %v", elapsed)
	}
	cancel()
	if err := c.Stop(context.Background()); err != nil {
		t.Fatalf("Stop() error = %v", err)
	}
}

func TestAssistantClientStartRejectsCanceledContext(t *testing.T) {
	c := NewAssistantClient(1234, "hash", "test-token", logging.Nop())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := c.Start(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Start() error = %v, want context canceled", err)
	}
	if got := c.State(); got != StateNew {
		t.Fatalf("state after canceled Start() = %v, want new", got)
	}
}

func TestAssistantClientQuiesceStopsAdmissionWithoutStoppingTransport(t *testing.T) {
	c := &AssistantClient{
		logger:    logging.Nop(),
		lifecycle: NewLifecycle(),
		runDone:   make(chan struct{}),
		cancel:    func() { t.Fatal("Quiesce cancelled Assistant transport") },
	}
	c.lifecycle.SetState(StateRunning)

	if err := c.Quiesce(context.Background()); err != nil {
		t.Fatalf("Quiesce() error=%v", err)
	}
	if !c.IsShuttingDown() {
		t.Fatal("Quiesce did not close update admission")
	}
	if got := c.State(); got != StateRunning {
		t.Fatalf("state after Quiesce=%v, want running transport", got)
	}
}

func TestAssistantClientQuiesceHonorsCanceledContext(t *testing.T) {
	c := NewAssistantClient(1234, "hash", "test-token", logging.Nop())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := c.Quiesce(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Quiesce(canceled) error=%v, want context canceled", err)
	}
	if c.IsShuttingDown() {
		t.Fatal("canceled Quiesce unexpectedly changed admission state")
	}
}

func TestAssistantClientSetDC(t *testing.T) {
	c := NewAssistantClient(1234, "hash", "test-token", logging.Nop())
	if c.dc != 0 {
		t.Fatalf("expected default dc 0, got %d", c.dc)
	}
	c.SetDC(5)
	if c.dc != 5 {
		t.Fatalf("expected dc 5, got %d", c.dc)
	}
}
