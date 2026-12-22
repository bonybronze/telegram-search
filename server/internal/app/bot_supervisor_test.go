package app

import (
	"context"
	"testing"
	"time"
)

func TestRunRecoveredContainsPanic(t *testing.T) {
	if !runRecovered("test", func() { panic("user data must not escape") }) {
		t.Fatal("panic should be contained and reported to the supervisor")
	}
	if runRecovered("test", func() {}) {
		t.Fatal("normal worker iteration must not be marked as panic")
	}
}

func TestSupervisorBackoffStopsOnCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if supervisorBackoff(ctx, 30*time.Second) {
		t.Fatal("cancelled supervisor must stop without sleeping")
	}
	if time.Since(start) > 250*time.Millisecond {
		t.Fatal("cancelled supervisor waited instead of returning promptly")
	}
}
