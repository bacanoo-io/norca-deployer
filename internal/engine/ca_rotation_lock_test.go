// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
)

// shortCALock makes the wait for the lock of the CA short.
func shortCALock(t *testing.T, wait time.Duration) {
	t.Helper()
	oldWait, oldPoll := caLockWait, caLockPoll
	caLockWait, caLockPoll = wait, time.Millisecond
	t.Cleanup(func() { caLockWait, caLockPoll = oldWait, oldPoll })
}

func (c *rotationCase) held(t *testing.T, shared bool) (unlock func()) {
	t.Helper()
	unlock, err := c.files().takeLock(shared)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unlock)
	return unlock
}

// holder is a run at the start of its apply. The text is what it prints.
func (c *rotationCase) holder() (*Runner, *strings.Builder) {
	r, out := storeRunner(c.plan, c.vault), &strings.Builder{}
	r.Out = out
	return r, out
}

// The applies of two regions work side by side, and nobody changes the step beside an apply.
func TestLockFile_Shared(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caTrust)
	first, second := c.held(t, true), c.held(t, true)
	if _, err := c.files().lock(); !errors.Is(err, errFileLocked) || !strings.Contains(err.Error(), "apply") {
		t.Errorf("alone, beside two applies: %v", err)
	}
	first()
	if _, err := c.files().lock(); !errors.Is(err, errFileLocked) {
		t.Errorf("alone, beside one apply: %v", err)
	}
	second()
	c.held(t, false)
	if _, err := c.files().takeLock(true); !errors.Is(err, errFileLocked) {
		t.Errorf("an apply beside a change: %v", err)
	}
}

// An apply shares the lock with and without a rotation. So one that began before rotate-ca keeps
// a rotation from beginning.
func TestHoldCA(t *testing.T) {
	for _, step := range []caStep{"", caPrepared, caIssue} {
		c := newRotationCase(t, nil, false)
		if step != "" {
			c.at(t, step)
		}
		r, _ := c.holder()
		if err := r.holdCA(t.Context()); err != nil {
			t.Fatal(err)
		}
		c.held(t, true)()
		if _, err := c.files().lock(); !errors.Is(err, errFileLocked) {
			t.Errorf("%q: the step can change during an apply: %v", step, err)
		}
		if _, err := RotateCA(c.plan, nil, RotateCAOptions{}, time.Now()); !errors.Is(err, errFileLocked) {
			t.Errorf("%q: rotate-ca during an apply: %v", step, err)
		}
		r.releaseCA()
		r.releaseCA() // nothing is left to give back
		c.held(t, false)
	}
}

// Without TLS and without a rotation nothing is locked and nothing is written.
func TestHoldCA_WithoutTLS(t *testing.T) {
	c := newRotationCase(t, nil, false)
	c.plan.Security.TLSEnabled = false
	before := dirTree(t, c.plan.BaseDir())
	r, _ := c.holder()
	if err := r.holdCA(t.Context()); err != nil || r.caUnlock != nil {
		t.Errorf("it holds the lock %t, %v", r.caUnlock != nil, err)
	}
	sameTree(t, before, dirTree(t, c.plan.BaseDir()))

	c = newRotationCase(t, nil, false).at(t, caTrust)
	c.plan.Security.TLSEnabled = false
	r, _ = c.holder()
	if err := r.holdCA(t.Context()); err != nil || r.caUnlock == nil {
		t.Errorf("during a rotation: it holds the lock %t, %v", r.caUnlock != nil, err)
	}
	r.releaseCA()
}

// A change of the step is short, so an apply waits for its end. It does not wait for ever, and
// Ctrl+C ends the wait.
func TestHoldCA_Waits(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caTrust)
	shortCALock(t, time.Minute)
	unlock := c.held(t, false)
	r, out := c.holder()
	r.Out = writerFunc(func(p []byte) (int, error) {
		unlock() // the other run ends when this one says that it waits
		return out.Write(p)
	})
	if err := r.holdCA(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "Waiting") {
		t.Errorf("it says %q", got)
	}
	r.releaseCA()

	c.held(t, false)
	ctx, cancel := context.WithCancel(t.Context())
	r.Out = writerFunc(func(p []byte) (int, error) {
		cancel()
		return len(p), nil
	})
	if err := r.holdCA(ctx); !errors.Is(err, context.Canceled) || r.caUnlock != nil {
		t.Errorf("Ctrl+C: %v", err)
	}
	shortCALock(t, 200*time.Millisecond) // time for several tries
	r.Out = out
	if err := r.holdCA(t.Context()); !errors.Is(err, errFileLocked) || r.caUnlock != nil {
		t.Errorf("a lock that is never free: %v", err)
	}
	if got := out.String(); strings.Count(got, "\n") != 2 { // one line for this wait too
		t.Errorf("it says %q", got)
	}
}

type writerFunc func(p []byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// noLocks makes the lock impossible, as a network drive without locks does.
func (c *rotationCase) noLocks(t *testing.T) {
	t.Helper()
	path := c.path("certs/ca-rotation.lock")
	if err := os.RemoveAll(path); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(path, 0o700); err != nil {
		t.Fatal(err)
	}
}

// On a disk without locks an apply works as before, but no rotation can go on there.
func TestHoldCA_WithoutLocks(t *testing.T) {
	c := newRotationCase(t, nil, false)
	c.noLocks(t)
	r, out := c.holder()
	if err := r.holdCA(t.Context()); err != nil || r.caUnlock != nil {
		t.Fatalf("without a rotation: %v", err)
	}
	for _, w := range []string{"[WARN]", "without a lock", "rotation", "local disk"} {
		if !strings.Contains(out.String(), w) {
			t.Errorf("%q\nwants %q", out, w)
		}
	}
	c = newRotationCase(t, nil, false).at(t, caTrust)
	c.noLocks(t)
	r, _ = c.holder()
	if err := r.holdCA(t.Context()); err == nil || errors.Is(err, errFileLocked) || !strings.Contains(err.Error(), "local disk") {
		t.Errorf("during a rotation: %v", err)
	}
}

// An apply finishes a change that stopped, alone. Beside another apply that is not possible, and
// an apply that went on would read the files of two steps.
func TestHoldCA_FinishesAChange(t *testing.T) {
	shortCALock(t, 5*time.Millisecond)
	for name, change := range map[string]struct {
		from caStep
		do   func(f caRotationFiles, rot *caRotation) error
	}{
		"a step": {caTrust, func(f caRotationFiles, rot *caRotation) error { return f.advance(rot, caIssue) }},
		"an end": {caDrop, caRotationFiles.end},
	} {
		c := newRotationCase(t, nil, false).at(t, change.from)
		f := c.files()
		f.disk = &stoppingDisk{f.disk, 1}
		if err := change.do(f, c.rot); !errors.Is(err, errStopped) {
			t.Fatalf("%s: %v", name, err)
		}
		if !c.files().unfinished() {
			t.Fatalf("%s: nothing is left to finish", name)
		}
		other := c.held(t, true)
		r, _ := c.holder()
		if err := r.holdCA(t.Context()); !errors.Is(err, errFileLocked) || r.caUnlock != nil {
			t.Errorf("%s, beside another apply: %v", name, err)
		}
		other()
		if err := r.holdCA(t.Context()); err != nil || r.caUnlock == nil {
			t.Fatalf("%s: %v", name, err)
		}
		if c.files().unfinished() {
			t.Errorf("%s: the change is not finished", name)
		}
		r.releaseCA()
	}
}

// A state that nobody can read is the error of the run that reads it, and no reason to wait.
func TestHoldCA_BrokenState(t *testing.T) {
	c := newRotationCase(t, nil, false).at(t, caTrust)
	writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/ca-rotation.json": "{"})
	r, out := c.holder()
	if err := r.holdCA(t.Context()); err != nil || out.Len() > 0 {
		t.Fatalf("%q, %v", out, err)
	}
	defer r.releaseCA()
	if err := r.loadPKI(); err == nil {
		t.Error("the broken state is no error")
	}
}

// Without a master key there is nothing to do with a key in plain text. An apply of another region
// can read it now, so nobody writes it again.
func TestLoadPKI_PlainKeyStays(t *testing.T) {
	for _, step := range []caStep{"", caIssue} {
		c := newRotationCase(t, nil, false)
		if step != "" {
			c.at(t, step)
		}
		key := c.path("certs/norca-ca-key.pem")
		text := readFile(t, key) + "\n\n" // a run that writes the key drops them
		writeFiles(t, c.plan.BaseDir(), map[string]string{"certs/norca-ca-key.pem": text})
		c.loaded(t)
		if readFile(t, key) != text {
			t.Errorf("%q: the key file was written again", step)
		}
		c.vault = testVault(t)
		c.loaded(t)
		if !strings.HasPrefix(readFile(t, key), crypto.EncryptedPrefix) {
			t.Errorf("%q: the key file is not encrypted with the master key", step)
		}
	}
}
