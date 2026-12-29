// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"slices"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// stoppedSwitch is a ca_dir whose apply ended while it switched to the next link root:
// the state names the switch, and the files still have their places.
func stoppedSwitch(t *testing.T, vault *crypto.Vault) (plan *config.DeploymentPlan, api *fakeLinkCA, oldRoot, newRoot string, now time.Time) {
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
	return plan, api, first.RootFingerprint, prepared.Fingerprint, now
}

// The run that finishes the switch goes on with the new root: an apply, with and
// without a master key, and a pass of the daemon, which may not create a root.
func TestEnsureLinkCA_StoppedSwitch(t *testing.T) {
	for name, tt := range map[string]struct {
		vault bool
		opts  LinkCAOptions
	}{
		"apply":                   {false, LinkCAOptions{MayCreateRoot: true}},
		"apply with a master key": {true, LinkCAOptions{MayCreateRoot: true}},
		"daemon":                  {false, LinkCAOptions{}},
	} {
		t.Run(name, func(t *testing.T) {
			var vault *crypto.Vault
			if tt.vault {
				vault = testVault(t)
			}
			plan, api, oldRoot, newRoot, now := stoppedSwitch(t, vault)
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
	plan, _, oldRoot, newRoot, now := stoppedSwitch(t, nil)
	res, err := RotateLinkRoot(plan, nil, true, now)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(res.Replaced, oldRoot) || !slices.Contains(res.Replaced, newRoot) {
		t.Errorf("replaced %q, want %s and %s", res.Replaced, oldRoot, newRoot)
	}
}
