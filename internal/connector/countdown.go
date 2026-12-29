// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"sync"
	"time"
)

// Countdown is a time limit that can stand still, which a timer and context.WithTimeout cannot.
// The limit of a machine stands still while its login waits for the SSH agent. A nil Countdown
// is no limit.
type Countdown struct {
	total time.Duration

	mu    sync.Mutex
	timer *time.Timer // nil before the start
	left  time.Duration
	since time.Time // when the timer started
	still bool
}

// NewCountdown returns a limit that has not started. It is for one use.
func NewCountdown(d time.Duration) *Countdown { return &Countdown{total: d, left: d} }

// start runs over, in a goroutine, when the time is over.
func (c *Countdown) start(over func()) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.since = time.Now()
	c.timer = time.AfterFunc(c.left, over)
}

// pause makes the limit stand still until resume. It returns false when the limit was over
// before, or stopped, and that stays so.
func (c *Countdown) pause() bool {
	if c == nil {
		return true
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.timer == nil || c.still {
		return true
	}

	if !c.timer.Stop() {
		return false
	}

	c.still = true
	c.left -= time.Since(c.since)

	return true
}

func (c *Countdown) resume() {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.still {
		c.still = false
		c.since = time.Now()
		c.timer.Reset(c.left)
	}
}

// stop ends the limit without over.
func (c *Countdown) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.still = false
	c.timer.Stop()
}
