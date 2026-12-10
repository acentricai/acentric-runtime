package bus

import (
	"context"
	"testing"
	"time"
)

func TestMemoryBusFanOutAndUnsubscribe(t *testing.T) {
	ctx := context.Background()
	b := NewMemory()

	ch1, unsub1, err := b.Subscribe(ctx, "actor:1")
	if err != nil {
		t.Fatalf("Subscribe #1: %v", err)
	}
	ch2, unsub2, err := b.Subscribe(ctx, "actor:1")
	if err != nil {
		t.Fatalf("Subscribe #2: %v", err)
	}
	defer unsub2()

	if err := b.Publish(ctx, "actor:1", []byte("event-1")); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	for i, ch := range []<-chan []byte{ch1, ch2} {
		select {
		case got := <-ch:
			if string(got) != "event-1" {
				t.Fatalf("sub #%d got %q, want event-1", i+1, got)
			}
		case <-time.After(time.Second):
			t.Fatalf("sub #%d timed out waiting for event", i+1)
		}
	}

	// Unsubscribing closes the channel and is idempotent.
	unsub1()
	unsub1()
	if _, open := <-ch1; open {
		t.Fatal("expected ch1 to be closed after unsubscribe")
	}

	// Remaining subscriber still receives subsequent events.
	if err := b.Publish(ctx, "actor:1", []byte("event-2")); err != nil {
		t.Fatalf("Publish #2: %v", err)
	}
	select {
	case got := <-ch2:
		if string(got) != "event-2" {
			t.Fatalf("sub #2 got %q, want event-2", got)
		}
	case <-time.After(time.Second):
		t.Fatal("sub #2 timed out waiting for event-2")
	}
}
