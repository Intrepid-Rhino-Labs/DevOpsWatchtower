//go:build darwin && cgo

package power

import (
	"context"
	"testing"
	"time"
)

// TestWatchRegistersAndStops checks IORegisterForSystemPower succeeds for an ordinary user and Watch
// returns when its context ends. A real sleep is checked by hand: close the lid (see build notes).
func TestWatchRegistersAndStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Watch(ctx, Handler{Sleep: func(context.Context) {}, Wake: func() {}}) }()
	time.Sleep(200 * time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("Watch returned before its context ended: %v", err)
	default:
	}
	if err := Watch(ctx, Handler{}); err == nil {
		t.Error("a second Watch was allowed")
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Watch did not stop")
	}
}

func TestWatchAgainAfterStop(t *testing.T) {
	for range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
		err := Watch(ctx, Handler{})
		cancel()
		if err != nil {
			t.Fatal(err)
		}
	}
}
