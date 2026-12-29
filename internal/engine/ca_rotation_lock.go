// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/state"
)

// The lock of the cluster CA, certs/ca-rotation.lock. Every apply with TLS shares it with the
// applies of other regions, from its start to its end, also when there is no rotation. Who changes
// the step has it alone. So no apply gives nodes the CAs of a step that is over: at the next step
// but one those nodes would be cut off.

// caLockWait is how long an apply waits for the lock, and caLockPoll is the time between two tries.
var (
	caLockWait = 30 * time.Second
	caLockPoll = 100 * time.Millisecond
)

// lock takes the lock alone. Who changes the rotation takes it before it reads the state. The
// error of a lock that another run has is errFileLocked.
func (f caRotationFiles) lock() (unlock func(), err error) { return f.takeLock(false) }

func (f caRotationFiles) takeLock(shared bool) (unlock func(), err error) {
	if f.readOnly {
		return nil, state.ErrReadOnly // the lock is a file too
	}
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return nil, fmt.Errorf("failed to create %s: %w", f.dir, err)
	}
	path := filepath.Join(f.dir, "ca-rotation.lock")
	unlock, err = lockFile(path, shared)
	switch {
	case errors.Is(err, errFileLocked):
		return nil, fmt.Errorf("another run uses the CA of the cluster now, such as an apply, wait for its end: %s: %w", path, err)
	case err != nil:
		return nil, fmt.Errorf("the lock of the rotation of the cluster CA: %w. If the file belongs to another user, correct its rights. "+
			"If the directory is on a network drive without locks, move it to a local disk", err)
	}
	return unlock, nil
}

// waitLock is takeLock that waits for the end of another run, but not for longer than caLockWait.
// goOn is called before each wait, and ends it by false.
func (f caRotationFiles) waitLock(ctx context.Context, shared bool, goOn func(first bool) bool) (unlock func(), err error) {
	deadline := time.Now().Add(caLockWait)
	for first := true; ; first = false {
		unlock, err := f.takeLock(shared)
		if !errors.Is(err, errFileLocked) || !time.Now().Before(deadline) || !goOn(first) {
			return unlock, err
		}
		if err := sleep(ctx, caLockPoll); err != nil {
			return nil, fmt.Errorf("interrupted while another run uses the CA of the cluster: %w", err)
		}
	}
}

// onlyReading are the same files without any change.
func (f caRotationFiles) onlyReading() caRotationFiles {
	f.readOnly, f.disk = true, readOnlyCADisk{}
	return f
}

// unfinished says whether a change of the rotation stopped before its end. Only a run that has the
// lock alone can finish it. It says no when nobody can read the state, as every run stops then.
func (f caRotationFiles) unfinished() bool {
	f = f.onlyReading()
	rot, err := f.readEnded()
	if rot == nil || err != nil || rot.other {
		return false
	}
	return rot.NotBegun || rot.Done || f.settle(rot) != nil
}

// finish finishes a change that stopped.
func (f caRotationFiles) finish(ctx context.Context, goOn func(first bool) bool) error {
	unlock, err := f.waitLock(ctx, false, goOn)
	if err != nil {
		return err
	}
	defer unlock()
	_, err = f.read()
	return err
}

// caRotationFiles are the files of the rotation for this run.
func (r *Runner) caRotationFiles() caRotationFiles {
	f := newCARotationFiles(r.plan, r.secretStore(), r.reading != nil)
	if r.caDisk != nil && r.reading == nil {
		f.disk = r.caDisk
	}
	return f
}

// holdCA shares the lock of the CA until releaseCA. The rotation stays at its step then, and no
// change of it is half done. Without TLS it matters only while a rotation runs.
func (r *Runner) holdCA(ctx context.Context) error {
	files := r.caRotationFiles()
	if !r.plan.Security.TLSEnabled && files.none() {
		return nil
	}
	for {
		unlock, err := files.waitLock(ctx, true, r.waitsForCA)
		if err != nil && !errors.Is(err, errFileLocked) && ctx.Err() == nil && files.none() {
			r.printf("    [WARN] This apply runs without a lock, so nobody may begin a rotation of the cluster CA before its end: %v\n", err)
			return nil
		}
		if err != nil {
			return err
		}
		if !files.unfinished() {
			r.caUnlock = unlock
			return nil
		}
		unlock()
		if err := files.finish(ctx, r.waitsForCA); err != nil {
			return err
		}
	}
}

// waitsForCA says once that the run waits, and goes on with it.
func (r *Runner) waitsForCA(first bool) bool {
	if first {
		r.printf("    Another run uses the CA of the cluster now. Waiting for its end, for up to %s...\n", caLockWait)
	}
	return true
}

// releaseCA gives the lock back that the run has.
func (r *Runner) releaseCA() {
	if r.caUnlock != nil {
		r.caUnlock()
		r.caUnlock = nil
	}
}
