// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"

	"github.com/bacanoo-io/norca-deployer/internal/platform/programs"
)

// resolvePrograms finds the files of the programs of a node on this machine:
// it downloads them, or reads the local ones, and compares their digests. The
// resolver keeps the results, so a second call costs nothing.
func (r *Runner) resolvePrograms(t *target) error {
	t.programs = nil
	goos := "linux"
	if t.isWindows() {
		goos = "windows"
	}
	for _, p := range r.plan.ProgramsOf(t.node, t.isMaster) {
		c := *p
		if c.Auth != nil {
			auth := *c.Auth
			if err := r.resolveSecrets(&auth.Password); err != nil {
				return fmt.Errorf("programs[%s].auth.password: %w", c.Name, err)
			}
			c.Auth = &auth
		}
		f, err := r.artifacts.Program(r.abortCtx(), &c, goos, t.node.Arch, t.libc())
		if err != nil {
			return err
		}
		t.programs = append(t.programs, programs.Program{Name: c.Name, Path: f.Path, SHA256: f.SHA256})
	}
	return nil
}

// syncPrograms gives a node its programs and deletes those of an earlier
// plan. A node that is not in the list of installed nodes is recorded there
// before its first program, without the restart marker: no program needs the
// agent restarted.
func (r *Runner) syncPrograms(t *target) error {
	_, err := programs.Sync(r.abortCtx(), t.conn, programs.Spec{
		Host:     t.node.Host,
		Windows:  t.isWindows(),
		Dir:      t.paths.ProgramsDir,
		Others:   r.plan.DirsBesidePrograms(t.node),
		Programs: t.programs,
		Out:      r.out(),
		Begin:    func() error { return r.recordInstalling(t) },
	})
	return err
}
