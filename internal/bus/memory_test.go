package bus

import (
	"context"
	"sync"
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

	// Remaining subscriber still receives subsequent events; other topics stay isolated.
	if err := b.Publish(ctx, "actor:other", []byte("wrong-topic")); err != nil {
		t.Fatalf("Publish other: %v", err)
	}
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

	// Slow consumer (unread buffer > 64) must never block Publish.
	for i := 0; i < 100; i++ {
		if err := b.Publish(ctx, "actor:1", []byte("burst")); err != nil {
			t.Fatalf("Publish burst %d: %v", i, err)
		}
	}
}

func TestMemoryBusConcurrentPublishAndUnsubscribe(t *testing.T) {
	ctx := context.Background()
	b := NewMemory()

	var wg sync.WaitGroup
	// Concurrent publishers hammering the same topic while subscribers rapidly connect & disconnect.
	for p := 0; p < 4; p++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				_ = b.Publish(ctx, "actor:hot", []byte("tick"))
			}
		}()
	}
	for s := 0; s < 8; s++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				ch, unsub, err := b.Subscribe(ctx, "actor:hot")
				if err != nil {
					t.Errorf("Subscribe: %v", err)
					return
				}
				select {
				case <-ch:
				default:
				}
				unsub()
			}
		}()
	}
	wg.Wait()
}
