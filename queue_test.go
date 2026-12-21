package upstate

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestIdenticalErrorsFoldIntoOneItemWithCount(t *testing.T) {
	f := newFake(t)
	c := configure(t, f)
	for i := 0; i < 5; i++ {
		Notify(errors.New("same"), nil)
	}
	if c.queued() != 1 {
		t.Fatalf("queued = %d", c.queued())
	}
	_ = Flush(context.Background())
	items := f.errorsOf()
	if len(items) != 1 || items[0]["count"] != float64(5) {
		t.Fatalf("items = %v", items)
	}
}

func TestQueueDropsTheOldestWhenFullAndCountsIt(t *testing.T) {
	c := idleClient(t)
	// Distinct messages, and the per-minute cap lifted, to fill the queue.
	c.perMinute = 1 << 30
	for i := 0; i < maxQueue+25; i++ {
		c.enqueue(&errItem{Kind: "job", Class: "E", Message: fmt.Sprintf("m%d", i), At: "2026-12-19T10:00:00Z"}, c.epoch.Load())
	}
	if c.queued() != maxQueue {
		t.Fatalf("queued = %d, want %d", c.queued(), maxQueue)
	}
	first := c.take()
	if first.errors[0].Message != "m25" || first.dropped != 25 {
		t.Fatalf("first=%q dropped=%d: the oldest 25 must be dropped and counted", first.errors[0].Message, first.dropped)
	}
	if len(first.errors) != maxBatch {
		t.Fatalf("a batch carries at most %d errors, got %d", maxBatch, len(first.errors))
	}
}

func TestNewErrorsPastThePerMinuteCapAreDroppedButRepeatsStillCount(t *testing.T) {
	c := idleClient(t)
	for i := 0; i < maxPerMinute+10; i++ {
		c.enqueue(&errItem{Kind: "job", Class: "E", Message: fmt.Sprintf("m%d", i), At: "2026-12-19T10:00:00Z"}, c.epoch.Load())
	}
	if c.queued() != maxPerMinute {
		t.Fatalf("queued = %d", c.queued())
	}
	c.enqueue(&errItem{Kind: "job", Class: "E", Message: "m0", At: "2026-12-19T10:00:00Z"}, c.epoch.Load())
	b := c.take()
	if b.errors[0].Count != 2 || b.dropped != 10 {
		t.Fatalf("count=%d dropped=%d", b.errors[0].Count, b.dropped)
	}
}

func TestEnqueueNeverBlocks(t *testing.T) {
	f := newFake(t)
	c := configure(t, f)
	f.Close() // Upstate is gone; reporting must not slow the caller
	for i := 0; i < 1000; i++ {
		c.enqueue(&errItem{Kind: "job", Class: "E", Message: fmt.Sprint(i), At: "2026-12-19T10:00:00Z"}, c.epoch.Load())
	}
}

func TestNothingIsQueuedWhileOffOrWithoutAToken(t *testing.T) {
	f := newFake(t)
	c := configure(t, f, func(o *Options) { o.Errors = ErrorsOff })
	Notify(errors.New("x"), nil)
	if c.queued() != 0 {
		t.Fatal("queued while off")
	}
	t.Setenv("UPSTATE_HEALTH_TOKEN", "")
	c = configure(t, f, func(o *Options) { o.Token = "" })
	Notify(errors.New("x"), nil)
	if c.queued() != 0 {
		t.Fatal("queued without a token")
	}
	_ = Flush(context.Background())
	if len(f.received()) != 0 {
		t.Fatal("sent without a token")
	}
}
