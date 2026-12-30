// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// stoppedSwitch is a ca_dir whose apply ended while it switched to the next link root:
// the state names the switch, and the files still have their places, or only the key has
// its new one.
func stoppedSwitch(t *testing.T, vault *crypto.Vault, keyMoved bool) (plan *config.DeploymentPlan, api *fakeLinkCA, oldRoot, newRoot string, now time.Time) {
	t.Helper()
	plans, _ := rotationPlans(t, ", activation_delay: 1h", "eu")
	plan, api, now = plans[0], newFakeLinkCA(t, "eu"), time.Now()
	first, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Vault: vault, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := RotateLinkRoot(plan, vault, false, now)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := linkCADir(plan)
	if err := f.writeRotation(linkRotation{PreviousFingerprint: first.RootFingerprint, SwitchedAt: now, DropPreviousAt: now.Add(25 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if keyMoved {
		if err := os.Rename(f.nextKey, f.key); err != nil {
			t.Fatal(err)
		}
	}
	return plan, api, first.RootFingerprint, prepared.Fingerprint, now
}

// The run that finishes the switch goes on with the new root: an apply, with and
// without a master key, and a pass of the daemon, which may not create a root.
func TestEnsureLinkCA_StoppedSwitch(t *testing.T) {
	for name, tt := range map[string]struct {
		vault, keyMoved bool
		opts            LinkCAOptions
	}{
		"apply":                                  {false, false, LinkCAOptions{MayCreateRoot: true}},
		"apply with a master key":                {true, false, LinkCAOptions{MayCreateRoot: true}},
		"daemon":                                 {false, false, LinkCAOptions{}},
		"apply, key moved":                       {false, true, LinkCAOptions{MayCreateRoot: true}},
		"apply with a master key, key moved":     {true, true, LinkCAOptions{MayCreateRoot: true}},
		"daemon with a master key and key moved": {true, true, LinkCAOptions{}},
	} {
		t.Run(name, func(t *testing.T) {
			var vault *crypto.Vault
			if tt.vault {
				vault = testVault(t)
			}
			plan, api, oldRoot, newRoot, now := stoppedSwitch(t, vault, tt.keyMoved)
			tt.opts.Vault, tt.opts.Now = vault, now
			res, err := EnsureLinkCA(t.Context(), plan, api, tt.opts)
			if err != nil {
				t.Fatal(err)
			}
			root, _, previous := api.roots()
			if res.RootFingerprint != newRoot || !res.Installed || root != newRoot || previous != oldRoot {
				t.Errorf("root %s, previous %s of the region, got %+v, want the root %s after %s", root, previous, res, newRoot, oldRoot)
			}
		})
	}
}

// A replacement at once names both roots as replaced: a region can use the one before
// the switch, and one that moved already the one after it.
func TestRotateLinkRoot_StoppedSwitch(t *testing.T) {
	for _, keyMoved := range []bool{false, true} {
		plan, _, oldRoot, newRoot, now := stoppedSwitch(t, nil, keyMoved)
		res, err := RotateLinkRoot(plan, nil, true, now)
		if err != nil {
			t.Fatalf("key moved %v: %v", keyMoved, err)
		}
		if !slices.Contains(res.Replaced, oldRoot) || !slices.Contains(res.Replaced, newRoot) {
			t.Errorf("key moved %v: replaced %q, want %s and %s", keyMoved, res.Replaced, oldRoot, newRoot)
		}
	}
}

// stoppedReplacement is a ca_dir whose pki rotate-link-root --immediately ended after some
// of its steps, beside a next root or without one.
func stoppedReplacement(t *testing.T, vault *crypto.Vault, withNext bool, steps int) (plan *config.DeploymentPlan, api *fakeLinkCA, replaced []string, newRoot string) {
	t.Helper()
	plans, _ := rotationPlans(t, "", "eu")
	plan, api = plans[0], newFakeLinkCA(t, "eu")
	opts := LinkCAOptions{MayCreateRoot: true, Vault: vault}
	first, err := EnsureLinkCA(t.Context(), plan, api, opts)
	if err != nil {
		t.Fatal(err)
	}
	replaced = []string{first.RootFingerprint}
	if withNext {
		next, err := RotateLinkRoot(plan, vault, false, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := EnsureLinkCA(t.Context(), plan, api, opts); err != nil { // the region trusts it
			t.Fatal(err)
		}
		replaced = append(replaced, next.Fingerprint)
	}
	f, _ := linkCADir(plan)
	created, err := createLinkRoot(f.newCert, f.newKey, vault, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range f.replacement(replaced)[:steps] {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	return plan, api, replaced, created.fingerprint
}

// wantReplaced holds that ca_dir has the root with its key and nothing of an earlier one.
func wantReplaced(t *testing.T, plan *config.DeploymentPlan, vault *crypto.Vault, want string) {
	t.Helper()
	f, _ := linkCADir(plan)
	root, err := readLinkRoot(f.cert, f.key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := root.key(vault); err != nil || root.fingerprint != want {
		t.Errorf("root %s, want %s, key: %v", root.fingerprint, want, err)
	}
	for _, path := range []string{f.newCert, f.newKey, f.nextCert, f.nextKey} {
		if !noLocalFile(path) {
			t.Errorf("%s is still there", path)
		}
	}
}

// A replacement at once that stopped after its state was written is finished by the next
// run, wherever it stopped: the old root can be in the hands of somebody else. The command
// itself makes one more root. A stop before that leaves all as it was.
func TestLinkRoot_StoppedReplacement(t *testing.T) {
	for _, withNext := range []bool{false, true} {
		for steps := range len(linkCADirFiles{}.replacement(nil)) + 1 {
			for name, tt := range map[string]struct {
				vault bool
				opts  LinkCAOptions
			}{
				"apply":                   {false, LinkCAOptions{MayCreateRoot: true}},
				"apply with a master key": {true, LinkCAOptions{MayCreateRoot: true}},
				"daemon":                  {true, LinkCAOptions{}},
			} {
				t.Run(fmt.Sprintf("%s after %d steps, next root %v", name, steps, withNext), func(t *testing.T) {
					var vault *crypto.Vault
					if tt.vault {
						vault = testVault(t)
					}
					plan, api, replaced, newRoot := stoppedReplacement(t, vault, withNext, steps)
					tt.opts.Vault = vault
					res, err := EnsureLinkCA(t.Context(), plan, api, tt.opts)
					if err != nil {
						t.Fatal(err)
					}
					if steps == 0 {
						if root, _, _ := api.roots(); root != replaced[0] || res.Changed() {
							t.Errorf("root %s of the region, got %+v, want no change", root, res)
						}
						return
					}
					wantReplaced(t, plan, vault, newRoot)
					wantRoots(t, api, newRoot, "", "")
					if !res.Installed || res.Reason != linkReasonReplace || res.RootFingerprint != newRoot {
						t.Errorf("got %+v", res)
					}
					// ca_dir belongs to the plans of all regions.
					done := steps == 5 || steps >= 3 && !withNext
					if res.CADirChanged == done {
						t.Errorf("changed ca_dir %v, want %v", res.CADirChanged, !done)
					}
				})
			}
			t.Run(fmt.Sprintf("the command after %d steps, next root %v", steps, withNext), func(t *testing.T) {
				plan, api, replaced, newRoot := stoppedReplacement(t, nil, withNext, steps)
				if steps > 0 {
					replaced = append(replaced, newRoot)
				}
				res, err := RotateLinkRoot(plan, nil, true, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				slices.Sort(replaced)
				slices.Sort(res.Replaced)
				if !slices.Equal(res.Replaced, replaced) {
					t.Errorf("replaced %q, want %q", res.Replaced, replaced)
				}
				wantReplaced(t, plan, nil, res.Fingerprint)
				if _, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true}); err != nil {
					t.Fatal(err)
				}
				wantRoots(t, api, res.Fingerprint, "", "")
			})
		}
	}
}

// Without the key of the new root nothing is moved, and an apply does not go on with the
// old one in silence. The command makes another new root.
func TestLinkRoot_StoppedReplacementWithoutKey(t *testing.T) {
	for _, steps := range []int{1, 2} {
		plan, api, _, _ := stoppedReplacement(t, testVault(t), true, steps)
		f, _ := linkCADir(plan)
		before := dirTree(t, f.dir)
		_, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true})
		if err == nil || !strings.Contains(err.Error(), "no master key is available") || !strings.Contains(err.Error(), "run that command again") {
			t.Errorf("after %d steps: %v", steps, err)
		}
		if after := dirTree(t, f.dir); !maps.Equal(after, before) {
			t.Errorf("after %d steps: ca_dir had %q and has %q", steps, before, after)
		}
		res, err := RotateLinkRoot(plan, nil, true, time.Now())
		if err != nil {
			t.Fatalf("after %d steps: %v", steps, err)
		}
		wantReplaced(t, plan, nil, res.Fingerprint)
	}
}

// A plan names what an apply finishes, and where it stops, and leaves ca_dir as it is.
func TestLinkRoot_PlanOfAStoppedReplacement(t *testing.T) {
	for steps := 1; steps < 5; steps++ {
		vault := testVault(t)
		plan, api, _, _ := stoppedReplacement(t, vault, true, steps)
		f, _ := linkCADir(plan)
		before := dirTree(t, f.dir)
		_, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{ReportOnly: true, Plan: true, Vault: vault})
		if !errors.Is(err, errUnfinishedReplacement) {
			t.Errorf("after %d steps: %v", steps, err)
		}
		_, err = EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{ReportOnly: true, Plan: true})
		if err == nil || !strings.Contains(err.Error(), "no master key is available") {
			t.Errorf("after %d steps, without the master key: %v", steps, err)
		}
		if after := dirTree(t, f.dir); !maps.Equal(after, before) {
			t.Errorf("after %d steps: ca_dir had %q and has %q", steps, before, after)
		}
	}
}

// gitops run in plan-only mode leaves ca_dir as it is too, also when an earlier run stopped in the
// middle of a change of the root, and it says what an apply finishes.
func TestLinkRoot_ReportOfAStoppedChange(t *testing.T) {
	report := func(name string, plan *config.DeploymentPlan, api *fakeLinkCA, vault *crypto.Vault, want string) {
		t.Helper()
		f, _ := linkCADir(plan)
		before, calls := dirTree(t, f.dir), api.callCount()
		res, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{ReportOnly: true, Vault: vault})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if res.Changed() || res.CADirChanged {
			t.Errorf("%s: %+v", name, res)
		}
		mustContain(t, res.RotationDue, want)
		if s := res.String(); !strings.Contains(s, "plan-only, nothing done") || strings.Contains(s, "0001") {
			t.Errorf("%s: String() = %q", name, s)
		}
		sameCalls(t, api.callsSince(calls), statusOnly)
		if after := dirTree(t, f.dir); !maps.Equal(after, before) {
			t.Errorf("%s: ca_dir had %q and has %q", name, before, after)
		}
	}
	for _, keyMoved := range []bool{false, true} {
		vault := testVault(t)
		plan, api, _, _, _ := stoppedSwitch(t, vault, keyMoved)
		report("a switch", plan, api, vault, errUnfinishedSwitch.Error())
		api.dropIntermediate()
		report("a switch, no intermediate", plan, api, vault, errUnfinishedSwitch.Error())
	}
	for steps := 1; steps < 5; steps++ {
		vault := testVault(t)
		plan, api, _, _ := stoppedReplacement(t, vault, true, steps)
		report("a replacement", plan, api, vault, errUnfinishedReplacement.Error())
	}
}

// A next root whose key is not the one of the root, or cannot be read, stays as it is.
func TestEnsureLinkCA_NextRootWithoutKey(t *testing.T) {
	for name, tt := range map[string]struct {
		vault bool
		set   func(t *testing.T, f linkCADirFiles)
		want  string
	}{
		"another key": {false, func(t *testing.T, f linkCADirFiles) {
			t.Helper()
			writeFiles(t, f.dir, map[string]string{config.LinkRootKeyFile: "no key"})
		}, "is not the key of its certificate"},
		"no master key": {true, func(*testing.T, linkCADirFiles) {}, "no master key is available"},
		"no switch": {false, func(t *testing.T, f linkCADirFiles) {
			t.Helper()
			if err := f.writeRotation(linkRotation{}); err != nil {
				t.Fatal(err)
			}
		}, "restore the key"},
	} {
		t.Run(name, func(t *testing.T) {
			var vault *crypto.Vault
			if tt.vault {
				vault = testVault(t)
			}
			plan, api, _, _, now := stoppedSwitch(t, vault, true)
			f, _ := linkCADir(plan)
			tt.set(t, f)
			before := readBytes(t, f.cert)
			_, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Now: now})
			if err == nil || !strings.Contains(err.Error(), "is there but not its key "+f.nextKey+": restore the key") || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
			if !bytes.Equal(before, readBytes(t, f.cert)) || noLocalFile(f.nextCert) {
				t.Error("the files of the link root changed")
			}
		})
	}
}
