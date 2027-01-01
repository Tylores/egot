package simclock

import (
	"sync"
	"testing"
	"time"
)

func TestClock_WallClockDefaultAndReset(t *testing.T) {
	c := New()
	if c.IsSimulated() {
		t.Fatal("expected new clock to default to wall-clock mode")
	}
	before := time.Now().UTC().Add(-2 * time.Second)
	got := c.Now()
	after := time.Now().UTC().Add(2 * time.Second)
	if got.Before(before) || got.After(after) {
		t.Fatalf("wall-clock Now() = %v, expected within [%v, %v]", got, before, after)
	}

	// Override to a fixed historical epoch, verify deterministic time, then reset.
	fixed := int64(1700000000)
	c.SetUnix(fixed)
	if !c.IsSimulated() {
		t.Fatal("expected IsSimulated() == true after SetUnix")
	}
	if c.Unix() != fixed {
		t.Fatalf("Unix() = %d, want %d", c.Unix(), fixed)
	}

	c.Reset()
	if c.IsSimulated() {
		t.Fatal("expected IsSimulated() == false after Reset")
	}
	if diff := time.Since(c.Now()); diff > 2*time.Second || diff < -2*time.Second {
		t.Fatalf("expected wall clock after Reset, diff = %v", diff)
	}
}

func TestClock_DeterministicAdvance(t *testing.T) {
	c := New()
	start := int64(1700000000)
	c.SetUnix(start)

	// Simulate 288 x 5-minute steps = 24 hours.
	for i := 0; i < 288; i++ {
		c.Advance(5 * time.Minute)
	}
	want := start + 24*3600
	if c.Unix() != want {
		t.Fatalf("Unix() after 24h advance = %d, want %d", c.Unix(), want)
	}
}

func TestClock_ConcurrentAccess(t *testing.T) {
	c := New()
	c.SetUnix(1700000000)

	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			c.Advance(time.Second)
		}()
		go func() {
			defer wg.Done()
			_ = c.Unix()
			_ = c.IsSimulated()
		}()
	}
	wg.Wait()

	if c.Unix() != 1700000050 {
		t.Fatalf("expected Unix() == 1700000050 after 50x1s advances, got %d", c.Unix())
	}
}

func TestSnapshotAndInvalidUpdates(t *testing.T) {
	var nilClock *Clock
	nilClock.Reset()
	nilClock.SetUnix(42)
	nilClock.Advance(time.Second)
	if nilClock.AdvanceSeconds(1) || nilClock.IsSimulated() {
		t.Fatal("nil clock changed")
	}
	c := New()
	c.SetUnix(42)
	c.SetUnix(-1)
	c.Advance(-43 * time.Second)
	if c.AdvanceSeconds(-43) || c.AdvanceSeconds(1<<63-1) {
		t.Fatal("accepted timestamp outside int64 range")
	}
	if now, sim := c.Snapshot(); !sim || now.Unix() != 42 {
		t.Fatalf("clock changed to %v sim=%v", now, sim)
	}
	if !c.AdvanceSeconds(10000000000) || c.Unix() != 10000000042 {
		t.Fatal("large advance overflowed time.Duration")
	}
}
