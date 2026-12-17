// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// The maintenance of the daemon (the link CA of region links) runs when it
// starts and then every interval until its context ends. What it did is
// logged, a pass with nothing to report is not, and a failure is logged as
// one.
func TestRunMaintenance(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		logger := NewRingLogger(10)
		var calls atomic.Int32
		maintain := func(context.Context) (string, error) {
			switch calls.Add(1) {
			case 1:
				return "intermediate installed", nil
			case 2:
				return "", errors.New("the servers answered HTTP 500")
			}
			return "", nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			runMaintenance(ctx, logger, maintain, time.Hour)
			close(done)
		}()

		synctest.Wait()
		entries := logger.All()
		if calls.Load() != 1 || len(entries) != 1 {
			t.Fatalf("at the start: %d calls, entries %+v", calls.Load(), entries)
		}
		if e := entries[0]; e.Phase != PhaseMaintain || e.Details != "intermediate installed" || e.Error != "" {
			t.Fatalf("entry %+v", e)
		}

		time.Sleep(time.Hour)
		synctest.Wait()
		entries = logger.All()
		if calls.Load() != 2 || len(entries) != 2 {
			t.Fatalf("after an hour: %d calls, entries %+v", calls.Load(), entries)
		}
		if e := entries[1]; e.Phase != "FAILED" || e.Trigger != triggerMaintenance || !strings.Contains(e.Error, "HTTP 500") {
			t.Fatalf("entry %+v", e)
		}

		time.Sleep(time.Hour)
		synctest.Wait()
		if calls.Load() != 3 || len(logger.All()) != 2 {
			t.Fatalf("a pass with nothing to report: %d calls, entries %+v", calls.Load(), logger.All())
		}

		cancel()
		<-done
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		if calls.Load() != 3 {
			t.Fatalf("%d calls after the end", calls.Load())
		}
	})
}

// Shutdown ends the maintenance of the daemon and waits for it.
func TestDaemonShutdownStopsMaintenance(t *testing.T) {
	var (
		mu      sync.Mutex
		seen    context.Context
		started = make(chan struct{})
	)
	d := NewDaemon(DaemonConfig{
		ListenAddr: "127.0.0.1:0",
		Maintain: func(ctx context.Context) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			if seen == nil {
				seen = ctx
				close(started)
			}
			return "", nil
		},
	})
	d.startMaintenance()
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := d.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if seen.Err() == nil {
		t.Fatal("the context of the maintenance is not done after Shutdown")
	}
}
