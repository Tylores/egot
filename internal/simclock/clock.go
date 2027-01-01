// Package simclock provides a thread-safe clock that defaults to wall-clock time
// (time.Now) and can be deterministically set, advanced, or reset for accelerated
// co-simulation runs (e.g., 24-hour Day-Ahead or 5-minute EIM loops).
package simclock

import (
	"math"
	"sync"
	"time"
)

// Clock provides current time in either wall-clock mode (default) or simulated mode.
type Clock struct {
	mu        sync.RWMutex
	simulated bool
	current   time.Time
}

// New creates a new Clock defaulting to real wall-clock time.
func New() *Clock {
	return &Clock{}
}

// Now returns the current time: wall-clock UTC time when not simulated,
// or the pinned simulated time when Set/Advance has been called.
func (c *Clock) Now() time.Time {
	now, _ := c.Snapshot()
	return now
}

func (c *Clock) Snapshot() (time.Time, bool) {
	if c == nil {
		return time.Now().UTC(), false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if !c.simulated {
		return time.Now().UTC(), false
	}
	return c.current, true
}

// Unix returns the current Unix epoch timestamp in seconds.
func (c *Clock) Unix() int64 {
	return c.Now().Unix()
}

// IsSimulated reports whether the clock is currently overridden with simulated time.
func (c *Clock) IsSimulated() bool {
	if c == nil {
		return false
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.simulated
}

// Set pins the clock to t (normalized to UTC) and enables simulated mode.
func (c *Clock) Set(t time.Time) time.Time {
	if c == nil || t.Unix() < 0 {
		return c.Now()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.simulated = true
	c.current = t.UTC()
	return c.current
}

// SetUnix pins the clock to the given Unix epoch seconds and enables simulated mode.
func (c *Clock) SetUnix(epochSeconds int64) time.Time {
	return c.Set(time.Unix(epochSeconds, 0).UTC())
}

// Advance moves the simulated clock forward (or backward) by d.
// If the clock is currently in wall-clock mode, it captures time.Now().UTC()
// as the base before adding d and switches to simulated mode.
func (c *Clock) Advance(d time.Duration) time.Time {
	if c == nil {
		return c.Now()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	base := c.nowLocked()
	next := base.Add(d)
	if next.Unix() < 0 {
		return base
	}
	c.current, c.simulated = next, true
	return next
}

func (c *Clock) nowLocked() time.Time {
	if !c.simulated {
		return time.Now().UTC()
	}
	return c.current
}

// AdvanceSeconds avoids conversion to time.Duration for long simulations.
func (c *Clock) AdvanceSeconds(seconds int64) bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	base := c.nowLocked()
	epoch := base.Unix()
	if seconds < -epoch || seconds > math.MaxInt64-epoch {
		return false
	}
	c.current = time.Unix(epoch+seconds, int64(base.Nanosecond())).UTC()
	c.simulated = true
	return true
}

// Reset clears the simulated override and returns the clock to real wall-clock time.
func (c *Clock) Reset() time.Time {
	if c == nil {
		return c.Now()
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.simulated = false
	c.current = time.Time{}
	return time.Now().UTC()
}
