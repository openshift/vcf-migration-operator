package vsphere

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestGetOrCreateCancellationWhileCacheIsLocked(t *testing.T) {
	if err := lockSessionCache(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { <-sessionGate }()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { _, err := GetOrCreate(ctx, Params{}); done <- err }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("GetOrCreate: got %v, want cancellation", err)
		}
	case <-time.After(time.Second):
		t.Fatal("GetOrCreate: cache wait ignored cancellation")
	}
}
