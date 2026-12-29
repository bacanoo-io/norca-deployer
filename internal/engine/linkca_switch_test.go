// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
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
