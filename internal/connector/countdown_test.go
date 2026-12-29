// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// A limit has the time after a pause that it had before.
func TestCountdown_StandsStill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start, over := time.Now(), make(chan time.Duration, 1)
		c := NewCountdown(10 * time.Second)
		c.start(func() { over <- time.Since(start) })
		for range 2 {
			time.Sleep(4 * time.Second)
			for range 2 { // again changes nothing
				if !c.pause() {
					t.Error("it is not over")
				}
			}
			time.Sleep(time.Minute)
			c.resume()
			c.resume()
		}
		if took := <-over; took != 2*time.Minute+10*time.Second {
			t.Errorf("it was over after %s", took)
		}
		if c.pause() {
			t.Error("it is over")
		}
		c.resume()
		time.Sleep(time.Hour)
		if len(over) != 0 {
			t.Error("it was over twice")
		}
		if !(*Countdown)(nil).pause() {
			t.Error("no limit is never over")
		}
		(*Countdown)(nil).resume()

		// One that was stopped while it stood still does not start again.
		c = NewCountdown(time.Second)
		c.start(func() { over <- 0 })
		c.pause()
		c.stop()
		c.resume()
		time.Sleep(time.Hour)
		if len(over) != 0 {
			t.Error("it goes on after its stop")
		}
	})
}

// The limit of a connection does not run while open lets it stand still.
func TestLimited_StandsStill(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tt := range []struct {
			name  string
			after time.Duration // how long open takes beside the pause
			want  error
		}{{"in time", 999 * time.Millisecond, nil}, {"too long", 1001 * time.Millisecond, errNoAnswer}} {
			limit := NewCountdown(time.Second)
			conn, err := Limited(t.Context(), limit, func() (Connector, error) {
				limit.pause()
				time.Sleep(time.Minute)
				limit.resume()
				time.Sleep(tt.after)
				return &FakeConnector{}, nil
			})
			if !errors.Is(err, tt.want) || (conn != nil) != (tt.want == nil) {
				t.Errorf("%s: %v, %v", tt.name, conn, err)
			}
			time.Sleep(time.Minute)
		}
	})
}
