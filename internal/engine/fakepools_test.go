// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/platform/vmpool"
)

// fakePools answers the scripts of the package vmpool for a fake host.
type fakePools struct {
	h *previewHost
	// dirs are the directories that the host has. For another path there is none.
	dirs map[string]*vmpool.Dir
	// mounts are the places of file systems, beside /.
	mounts map[string]bool
	// fstab are the directories of /etc/fstab.
	fstab []string
	// links are directories that are links, and where they lead to.
	links map[string]string
	// late is a directory that does not answer.
	late string
	// made are the directories of the scripts that make one.
	made []string
	// fail makes the next of them fail.
	fail bool
}

var (
	lookRe = regexp.MustCompile(`(?m)^(look|beside) '\\''([^']+)'\\'' \|\|`)
	makeRe = regexp.MustCompile(`(?m)^dir='([^']+)'$`)
	wantRe = regexp.MustCompile(`(?m)^if \[ "\$now" != '([^']+)' \]`)
)

func withPools(h *previewHost) *fakePools {
	f := &fakePools{h: h, dirs: map[string]*vmpool.Dir{}, mounts: map[string]bool{}}
	answerFirst(h, func(cmd string) (string, error, bool) {
		switch {
		case strings.HasPrefix(cmd, "# vm: look at the pools\n"):
			var b strings.Builder
			for _, m := range lookRe.FindAllStringSubmatch(cmd, -1) {
				if m[1] == "beside" {
					b.WriteString("beside " + m[2] + "\nis " + f.real(m[2]) + "\n")
					continue
				}
				b.WriteString("dir " + m[2] + "\n")
				if m[2] == f.late {
					return b.String() + "norca-late\n", nil, true
				}
				b.WriteString(f.look(m[2]))
			}
			return b.String() + "norca-end\n", nil, true
		case strings.HasPrefix(cmd, "# vm: make the directory of a pool\n"):
			h.record(cmd)
			h.mu.Lock()
			h.writes++
			h.mu.Unlock()
			dir, want := makeRe.FindStringSubmatch(cmd)[1], wantRe.FindStringSubmatch(cmd)[1]
			if f.fail || f.mountOf(dir) != want {
				f.fail = false
				return "the script failed\n", errors.New("exit status 1"), true
			}
			f.made = append(f.made, dir)
			d := f.dirs[dir]
			if d == nil {
				d = &vmpool.Dir{}
				f.dirs[dir] = d
			}
			d.Mode, d.Owner = vmpool.DirMode, "0:0"
			return "", nil, true
		}
		return "", nil, false
	})
	return f
}

func (f *fakePools) mountOf(dir string) string {
	best := "/"
	for m, there := range f.mounts {
		if there && vmpool.Under(dir, m) && len(m) > len(best) {
			best = m
		}
	}
	return best
}

func (f *fakePools) real(dir string) string {
	for link, to := range f.links {
		if vmpool.Under(dir, link) {
			return to + strings.TrimPrefix(dir, link)
		}
	}
	return dir
}

func (f *fakePools) look(dir string) string {
	res := fmt.Sprintf("real %s\nmount %s\n", f.real(dir), f.mountOf(dir))
	for _, m := range f.fstab {
		if vmpool.Under(dir, m) && !f.mounts[m] {
			res += "lost " + m + "\n"
		}
	}
	d := f.dirs[dir]
	if d == nil {
		return res
	}
	if d.Closed != "" {
		res += "closed " + d.Closed + "\n"
	}
	res += fmt.Sprintf("exists %o %s\n", d.Mode, d.Owner)
	if d.Pool {
		res += "pool\n"
	}
	if d.Empty {
		res += "empty\n"
	}
	if d.Newer {
		res += "newer\n"
	}
	if d.Has != "" {
		res += "has " + d.Has + "\n"
	}
	return res + fmt.Sprintf("vms %d\n", d.VMs)
}

// taken is what the VM driver does with the directory of a pool.
func (f *fakePools) taken(dir string, vms int) {
	d := f.dirs[dir]
	d.Pool, d.Empty, d.VMs = true, false, vms
}

// nothingLeft says that the plan has no change and no word on a pool.
func (c *readCluster) nothingLeft(t *testing.T) {
	t.Helper()
	for host, n := range planOf(t, c) {
		if got := counted(n); len(got) > 0 || n.Restart {
			t.Errorf("a plan after the apply: %s %v, restart %t", host, got, n.Restart)
		}
	}
	if says := c.says(t); strings.Contains(says, "vm.pools") {
		t.Errorf("a plan after the apply says %q", says)
	}
}

// newVMCluster has the VM host vm1 with the pool local, and a client that is no VM host.
func newVMCluster(t *testing.T, more string) (*readCluster, *fakePools) {
	t.Helper()
	fastHealthPolls(t)
	c := newReadCluster(t, vmPlan+more)
	for _, h := range c.hosts {
		agreeHost(h)
	}
	other := withPools(c.hosts[vmOther])
	t.Cleanup(func() {
		if len(other.made) > 0 {
			t.Errorf("the client without VMs got %v", other.made)
		}
	})
	return c, withPools(c.hosts[vmHost])
}
