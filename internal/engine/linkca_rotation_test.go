// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// rotationPlans writes a plan for each region, each in a directory of its
// own, with an AUTO_GENERATE link root in the ca_dir they share and the
// rotation settings extra (YAML keys of region_links); it returns the plans
// and ca_dir.
func rotationPlans(t *testing.T, extra string, regions ...string) ([]*config.DeploymentPlan, string) {
	t.Helper()
	base := t.TempDir()
	var plans []*config.DeploymentPlan
	for _, region := range regions {
		dir := filepath.Join(base, region)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		links := "{ca: AUTO_GENERATE, ca_dir: ../link-ca" + extra + "}"
		yaml := "metadata: {name: prod, region: " + region + "}\nrelease: {version: v0.2.0}\nsecurity:\n  region_links: " +
			links + "\ninventory:\n  masters:\n    - {host: 10.0.0.1, hostname: s1}\n"
		path := filepath.Join(dir, "plan.yaml")
		if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		plans = append(plans, loadPlanFile(t, path))
	}
	return plans, filepath.Join(base, "link-ca")
}

// roots returns the root, the next root and the previous root of the
// region.
func (f *fakeLinkCA) roots() (root, next, previous string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fingerprint, f.next, f.previous
}

func wantRoots(t *testing.T, f *fakeLinkCA, root, next, previous string) {
	t.Helper()
	gotRoot, gotNext, gotPrevious := f.roots()
	if gotRoot != root || gotNext != next || gotPrevious != previous {
		t.Fatalf("region %s: root %q next %q previous %q, want %q %q %q", f.region, gotRoot, gotNext, gotPrevious,
			root, next, previous)
	}
}

func readRotationFile(t *testing.T, caDir string) linkRotation {
	t.Helper()
	var rot linkRotation
	data, err := os.ReadFile(filepath.Join(caDir, config.LinkRotationFile))
	if errors.Is(err, fs.ErrNotExist) {
		return rot
	}
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &rot); err != nil {
		t.Fatal(err)
	}
	return rot
}

func fileFingerprint(t *testing.T, path string) string {
	t.Helper()
	fp, err := linkca.RootFingerprint(readBytes(t, path))
	if err != nil {
		t.Fatal(err)
	}
	return fp
}

func mustContain(t *testing.T, lines []string, want string) {
	t.Helper()
	for _, l := range lines {
		if strings.Contains(l, want) {
			return
		}
	}
	t.Fatalf("no line has %q:\n%s", want, strings.Join(lines, "\n"))
}

// A rotation in two steps across two regions that share ca_dir: the next
// root is prepared and trusted, the first pass after the activation switches
// ca_dir and the region, a region that missed the trust trusts the root
// before it switches, and the previous root leaves ca_dir and the link
// bundles once a day and the grace have passed after the switch.
func TestLinkRotation_TwoSteps(t *testing.T) {
	plans, caDir := rotationPlans(t, ", activation_delay: 2h, previous_root_grace: 30m", "eu", "us")
	eu, us := newFakeLinkCA(t, "eu"), newFakeLinkCA(t, "us")
	// The passes run at times up to a day and more later; the fake servers
	// check the intermediates against the clock, so the rotation starts in
	// the past.
	now := time.Now().Add(-30 * time.Hour)
	daemon := func(plan *config.DeploymentPlan, api *fakeLinkCA, at time.Time) LinkCAResult {
		t.Helper()
		res, err := EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{Now: at})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	if _, err := EnsureLinkCA(t.Context(), plans[0], eu, LinkCAOptions{MayCreateRoot: true, Now: now}); err != nil {
		t.Fatal(err)
	}
	daemon(plans[1], us, now)
	oldRoot := fileFingerprint(t, filepath.Join(caDir, config.LinkRootCertFile))
	wantRoots(t, us, oldRoot, "", "")

	prepared, err := RotateLinkRoot(plans[0], nil, false, now)
	if err != nil {
		t.Fatal(err)
	}
	newRoot := prepared.Fingerprint
	if want := now.Add(2 * time.Hour); !prepared.ActivateAt.Equal(want.UTC()) {
		t.Fatalf("activates at %s, want %s", prepared.ActivateAt, want)
	}
	if _, err := RotateLinkRoot(plans[0], nil, false, now); err == nil || !strings.Contains(err.Error(), "prepared already") {
		t.Fatalf("a second rotation: %v", err)
	}

	// Before the activation eu trusts the next root; us has no pass.
	res := daemon(plans[0], eu, now.Add(time.Minute))
	mustContain(t, res.Rotation, "trusts the next link root "+newRoot)
	if res.Installed {
		t.Fatalf("installed before the activation: %+v", res)
	}
	wantRoots(t, eu, oldRoot, newRoot, "")
	n := eu.callCount()
	if res = daemon(plans[0], eu, now.Add(2*time.Minute)); res.Changed() {
		t.Fatalf("a second pass changed %+v", res)
	}
	sameCalls(t, eu.callsSince(n), statusOnly)

	// After the activation the first pass switches ca_dir and eu.
	switchAt := now.Add(2*time.Hour + time.Minute)
	res = daemon(plans[0], eu, switchAt)
	mustContain(t, res.Rotation, "became the root of ca_dir")
	mustContain(t, res.Rotation, "region switched to the link root "+newRoot)
	if !res.Installed || res.Reason != linkReasonSwitch || !res.CADirChanged || !strings.Contains(res.Warnings(), "commit it") {
		t.Fatalf("switch: %+v", res)
	}
	wantRoots(t, eu, newRoot, "", oldRoot)
	if got := fileFingerprint(t, filepath.Join(caDir, config.LinkRootCertFile)); got != newRoot {
		t.Fatalf("ca_dir root %s, want %s", got, newRoot)
	}
	for _, name := range []string{config.LinkNextRootCertFile, config.LinkNextRootKeyFile} {
		if _, err := os.Stat(filepath.Join(caDir, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s is still there: %v", name, err)
		}
	}
	dropAt := switchAt.Add(linkca.MaxLeafLifetime + 30*time.Minute)
	if rot := readRotationFile(t, caDir); rot.PreviousFingerprint != oldRoot || !rot.DropPreviousAt.Equal(dropAt.UTC()) {
		t.Fatalf("rotation %+v, want the previous root %s until %s", rot, oldRoot, dropAt)
	}
	if _, err := RotateLinkRoot(plans[0], nil, false, switchAt); err == nil || !strings.Contains(err.Error(), "stays trusted until") {
		t.Fatalf("a rotation while the previous root is trusted: %v", err)
	}

	// us missed the trust: it trusts the root, then switches.
	n = us.callCount()
	res = daemon(plans[1], us, switchAt.Add(time.Minute))
	sameCalls(t, us.callsSince(n), []string{"GET " + linkStatusPath, "PUT " + linkTrustPath, "PUT " + linkRequestPath,
		"PUT " + linkInstallPath, "GET " + linkStatusPath})
	if !res.Installed || res.CADirChanged {
		t.Fatalf("us switch: %+v", res)
	}
	wantRoots(t, us, newRoot, "", oldRoot)

	// The previous root stays until the drop time.
	n = eu.callCount()
	if res = daemon(plans[0], eu, dropAt.Add(-time.Minute)); res.Changed() {
		t.Fatalf("before the drop: %+v", res)
	}
	sameCalls(t, eu.callsSince(n), statusOnly)
	res = daemon(plans[0], eu, dropAt)
	mustContain(t, res.Rotation, "is no longer trusted")
	mustContain(t, res.Rotation, "left the link bundle")
	wantRoots(t, eu, newRoot, "", "")
	if _, err := os.Stat(filepath.Join(caDir, config.LinkRotationFile)); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("the rotation file is still there: %v", err)
	}
	res = daemon(plans[1], us, dropAt.Add(time.Minute))
	mustContain(t, res.Rotation, "left the link bundle")
	wantRoots(t, us, newRoot, "", "")
}

// A region that had no run from the preparation of the next root until the previous one left ca_dir:
// nothing on this machine proves its root any more, so the step refuses it and changes nothing. The
// error has the way out, and with it the next run switches the region.
func TestLinkRotation_RegionAfterThePreviousRootWent(t *testing.T) {
	plans, caDir := rotationPlans(t, ", activation_delay: 1h, previous_root_grace: 30m", "eu", "us")
	eu, us := newFakeLinkCA(t, "eu"), newFakeLinkCA(t, "us")
	// In the past, as the fake servers check the intermediates against the clock.
	now := time.Now().Add(-30 * time.Hour)
	run := func(plan *config.DeploymentPlan, api *fakeLinkCA, at time.Time) (LinkCAResult, error) {
		return EnsureLinkCA(t.Context(), plan, api, LinkCAOptions{MayCreateRoot: true, Now: at})
	}
	must := func(_ LinkCAResult, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(run(plans[0], eu, now))
	must(run(plans[1], us, now))
	oldRoot, _, _ := us.roots()
	prepared, err := RotateLinkRoot(plans[0], nil, false, now)
	if err != nil {
		t.Fatal(err)
	}
	switchAt := now.Add(2 * time.Hour)
	must(run(plans[0], eu, switchAt))
	dropped := switchAt.Add(linkca.MaxLeafLifetime + time.Hour)
	must(run(plans[0], eu, dropped))

	n := us.callCount()
	_, err = run(plans[1], us, dropped)
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{oldRoot, prepared.Fingerprint, "nothing was changed", "norca mtls link-ca trust " + filepath.Join(caDir, config.LinkRootCertFile)} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error has no %q:\n%v", want, err)
		}
	}
	sameCalls(t, us.callsSince(n), statusOnly)
	wantRoots(t, us, oldRoot, "", "")

	// The way out: norca mtls link-ca trust.
	if err := (linkCAClient{api: us, region: "us"}).trust(t.Context(), linkCATrust{NextRootPEM: string(readBytes(t, filepath.Join(caDir, config.LinkRootCertFile)))}); err != nil {
		t.Fatal(err)
	}
	must(run(plans[1], us, dropped))
	if root, _, _ := us.roots(); root != prepared.Fingerprint {
		t.Fatalf("root %s, want %s", root, prepared.Fingerprint)
	}
}

// A root with less than a third of its lifetime left gets its next root on
// a daemon pass, activated after the default delay of 30 days; a plan that
// asks for less left waits.
func TestLinkRotation_PreparesWhenRootNearsEnd(t *testing.T) {
	now := time.Now()
	for _, tt := range []struct {
		name    string
		extra   string
		prepare bool
	}{
		{"default, a third", "", true},
		{"20 percent", ", rotate_root_percent_left: 20", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plans, caDir := rotationPlans(t, tt.extra, "eu")
			// A root of ten years with three years left.
			writeRoot(t, caDir, now.AddDate(-7, 0, 0))
			api := newFakeLinkCA(t, "eu")
			res, err := EnsureLinkCA(t.Context(), plans[0], api, LinkCAOptions{Now: now})
			if err != nil {
				t.Fatal(err)
			}
			rot := readRotationFile(t, caDir)
			if !tt.prepare {
				if len(res.Rotation) != 0 || rot.NextFingerprint != "" {
					t.Fatalf("prepared: %+v", res)
				}
				return
			}
			mustContain(t, res.Rotation, "next link root prepared")
			mustContain(t, res.Rotation, "trusts the next link root")
			if want := now.Add(config.DefaultLinkActivationDelay).UTC(); !rot.ActivateAt.Equal(want) {
				t.Fatalf("activates at %s, want %s", rot.ActivateAt, want)
			}
			root, next, _ := api.roots()
			if next != rot.NextFingerprint || root == next {
				t.Fatalf("servers: root %s next %s, rotation %+v", root, next, rot)
			}
		})
	}
}

// encryptKey encrypts a key file of ca_dir, as an apply does that has a master key.
func encryptKey(t *testing.T, path string, vault *crypto.Vault) {
	t.Helper()
	enc, err := vault.Encrypt(string(readBytes(t, path)))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(enc+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// dirFiles are the files of ca_dir.
func dirFiles(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, e := range entries {
		files[e.Name()] = string(readBytes(t, filepath.Join(dir, e.Name())))
	}
	return files
}

// The key of the next root is as safe as the one of the root: a run that cannot read an
// encrypted key makes no next root, whose key it would write in the clear, or encrypt
// with another master key. It says that one is due, and goes on.
func TestLinkRotation_NextRootNeedsTheMasterKey(t *testing.T) {
	now := time.Now()
	right := testVault(t)
	for _, tt := range []struct {
		name  string
		vault *crypto.Vault
		apply bool
		want  string // why there is no next root
	}{
		{"no master key", nil, false, "no master key is available (--secret-key, --secret-key-file or NORCA_DEPLOYER_SECRET_KEY)"},
		{"another master key", testVault(t), false, "can't be decrypted with the master key of this run"},
		{"apply without one", nil, true, "no master key is available"},
		{"apply with another one", testVault(t), true, "can't be decrypted with the master key of this run"},
		{"the master key", right, false, ""},
		{"apply with the master key", right, true, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plans, caDir := rotationPlans(t, "", "eu")
			// A root of ten years with three years left.
			writeRoot(t, caDir, now.AddDate(-7, 0, 0))
			encryptKey(t, filepath.Join(caDir, config.LinkRootKeyFile), right)
			api := newFakeLinkCA(t, "eu")
			// The region has its intermediate, so that nothing else needs the key.
			if _, err := EnsureLinkCA(t.Context(), plans[0], api, LinkCAOptions{Now: now.AddDate(-1, 0, 0), Vault: right}); err != nil {
				t.Fatal(err)
			}
			before, n := dirFiles(t, caDir), api.callCount()

			res, err := EnsureLinkCA(t.Context(), plans[0], api, LinkCAOptions{Now: now, Vault: tt.vault, MayCreateRoot: tt.apply})
			if tt.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				mustContain(t, res.Rotation, "next link root prepared")
				key := string(readBytes(t, filepath.Join(caDir, config.LinkNextRootKeyFile)))
				if _, err := right.Decrypt(strings.TrimSpace(key)); err != nil || res.Warnings() == "" || strings.Contains(res.Warnings(), "UNENCRYPTED") {
					t.Errorf("the next key: %v, warnings %q", err, res.Warnings())
				}
				return
			}
			if after := dirFiles(t, caDir); !maps.Equal(before, after) {
				t.Errorf("the files of ca_dir changed: %v", slices.Sorted(maps.Keys(after)))
			}
			sameCalls(t, api.callsSince(n), statusOnly)
			if tt.apply {
				// It stops at the key of the root, as it does without a rotation.
				if err == nil || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("err %v, want %q", err, tt.want)
				}
				return
			}
			if err != nil || res.Changed() {
				t.Fatalf("result %+v, err %v", res, err)
			}
			// The daemon says it once, with the warnings that stay.
			for name, text := range map[string]string{"String": res.String(), "SteadyWarnings": res.SteadyWarnings()} {
				if !strings.Contains(text, "[WARN] Link root rotation: a next link root is due") || !strings.Contains(text, tt.want) {
					t.Errorf("%s: %q, want %q", name, text, tt.want)
				}
			}
		})
	}
}

// A run that cannot read the key of the next root does not make it the root: nothing could be
// signed with it. It says until when the present root is good, and goes on.
func TestLinkRotation_SwitchNeedsTheMasterKey(t *testing.T) {
	now := time.Now().AddDate(0, 0, -40)
	right, other := testVault(t), testVault(t)
	const noKey, wrongKey = "no master key is available", "can't be decrypted with the master key of this run"
	for _, tt := range []struct {
		name    string
		nextKey *crypto.Vault // the master key of the next root
		opts    LinkCAOptions
		fails   bool // it needs the key of the root for itself
		want    string
	}{
		{"a daemon without the master key", right, LinkCAOptions{}, false, noKey},
		{"a daemon with another one", right, LinkCAOptions{Vault: other}, false, wrongKey},
		{"an apply without the master key", right, LinkCAOptions{MayCreateRoot: true}, true, noKey},
		{"an apply that can read only the key of the root", other, LinkCAOptions{MayCreateRoot: true, Vault: right}, false, wrongKey},
		{"a plan without the master key", right, LinkCAOptions{ReportOnly: true, Plan: true}, true, noKey},
		{"a plan that can read only the key of the root", other, LinkCAOptions{ReportOnly: true, Plan: true, Vault: right}, false, wrongKey},
	} {
		t.Run(tt.name, func(t *testing.T) {
			plans, caDir := rotationPlans(t, "", "eu")
			writeRoot(t, caDir, now.AddDate(-1, 0, 0))
			api := newFakeLinkCA(t, "eu")
			if _, err := RotateLinkRoot(plans[0], nil, false, now); err != nil {
				t.Fatal(err)
			}
			if _, err := EnsureLinkCA(t.Context(), plans[0], api, LinkCAOptions{Now: now}); err != nil { // the region trusts the next root
				t.Fatal(err)
			}
			encryptKey(t, filepath.Join(caDir, config.LinkRootKeyFile), right)
			encryptKey(t, filepath.Join(caDir, config.LinkNextRootKeyFile), tt.nextKey)
			root, next, _ := api.roots()
			before, n := dirFiles(t, caDir), api.callCount()

			tt.opts.Now = now.AddDate(0, 0, 30)
			res, err := EnsureLinkCA(t.Context(), plans[0], api, tt.opts)
			if after := dirFiles(t, caDir); !maps.Equal(before, after) {
				t.Errorf("the files of ca_dir changed: %v", slices.Sorted(maps.Keys(after)))
			}
			sameCalls(t, api.callsSince(n), statusOnly)
			wantRoots(t, api, root, next, "")
			if tt.fails {
				if err == nil || !strings.Contains(err.Error(), config.LinkRootKeyFile) || !strings.Contains(err.Error(), tt.want) {
					t.Errorf("err %v, want %q", err, tt.want)
				}
				return
			}
			if err != nil || res.Changed() || len(res.RotationDue) != 0 {
				t.Fatalf("result %+v, err %v", res, err)
			}
			until := "is valid until " + now.AddDate(9, 0, 0).UTC().Format(time.DateOnly)
			for name, text := range map[string]string{"String": res.String(), "SteadyWarnings": res.SteadyWarnings()} {
				if !strings.Contains(text, "[WARN] Link root rotation: the switch to the next link root is due") || !strings.Contains(text, tt.want) || !strings.Contains(text, until) {
					t.Errorf("%s: %q, want %q and %q", name, text, tt.want, until)
				}
			}
			if tt.nextKey == right {
				res, err := EnsureLinkCA(t.Context(), plans[0], api, LinkCAOptions{Now: tt.opts.Now, Vault: right})
				if err != nil || res.SwitchWaits != "" {
					t.Fatalf("with the key: %+v, err %v", res, err)
				}
				wantRoots(t, api, next, "", root)
			}
		})
	}
}

// A next root with a damaged key does not become the root either, and no master key helps: this is
// an error.
func TestLinkRotation_SwitchWithADamagedKey(t *testing.T) {
	now := time.Now().AddDate(0, 0, -40)
	plans, caDir := rotationPlans(t, "", "eu")
	writeRoot(t, caDir, now)
	api := newFakeLinkCA(t, "eu")
	if _, err := RotateLinkRoot(plans[0], nil, false, now); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureLinkCA(t.Context(), plans[0], api, LinkCAOptions{Now: now}); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, caDir, map[string]string{config.LinkNextRootKeyFile: "no key"})
	before := dirFiles(t, caDir)
	for _, opts := range []LinkCAOptions{{}, {MayCreateRoot: true}, {ReportOnly: true, Plan: true}} {
		opts.Now = now.AddDate(0, 0, 30)
		if res, err := EnsureLinkCA(t.Context(), plans[0], api, opts); err == nil || !strings.Contains(err.Error(), "is not the key of its certificate") {
			t.Errorf("%+v: %+v, err %v", opts, res, err)
		}
		if !maps.Equal(before, dirFiles(t, caDir)) {
			t.Fatalf("%+v changed ca_dir", opts)
		}
	}
}

// A region whose servers still use the root that ca_dir has left: other regions
// trust it only for a while. Without the key of the new root it stays with the old one and says so.
func TestLinkRotation_RegionSwitchNeedsTheMasterKey(t *testing.T) {
	now, vault := time.Now().Add(-60*time.Hour), testVault(t)
	plans, caDir := rotationPlans(t, ", activation_delay: 2h, previous_root_grace: 30m", "eu", "us")
	eu, us := newFakeLinkCA(t, "eu"), newFakeLinkCA(t, "us")
	run := func(region int, v *crypto.Vault, at time.Time) (LinkCAResult, error) {
		t.Helper()
		return EnsureLinkCA(t.Context(), plans[region], []*fakeLinkCA{eu, us}[region], LinkCAOptions{Now: at, Vault: v})
	}
	must := func(region int, v *crypto.Vault, at time.Time) LinkCAResult {
		t.Helper()
		res, err := run(region, v, at)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	writeRoot(t, caDir, now.AddDate(-1, 0, 0))
	encryptKey(t, filepath.Join(caDir, config.LinkRootKeyFile), vault)
	must(0, vault, now)
	must(1, vault, now)
	if _, err := RotateLinkRoot(plans[0], vault, false, now); err != nil {
		t.Fatal(err)
	}
	must(0, nil, now)
	switched := now.Add(2 * time.Hour)
	must(0, vault, switched) // eu and ca_dir switch
	root, _, _ := us.roots()
	next, _, _ := eu.roots()

	// us has not seen the next root before.
	res := must(1, nil, switched)
	drop := switched.Add(linkca.MaxLeafLifetime + 30*time.Minute).UTC().Format(time.RFC3339)
	if !strings.Contains(res.SteadyWarnings(), "no master key is available") || !strings.Contains(res.SteadyWarnings(), "the other regions trust it until "+drop) || res.Installed {
		t.Errorf("%+v, want %s", res, drop)
	}
	wantRoots(t, us, root, next, "")
	after := switched.Add(linkca.MaxLeafLifetime + time.Hour)
	res = must(1, nil, after)
	if !strings.Contains(res.SteadyWarnings(), "the other regions no longer trust it") {
		t.Errorf("%+v", res)
	}
	wantRoots(t, us, root, next, "")

	// A new intermediate needs the key in any case.
	if res, err := run(1, nil, now.AddDate(1, 11, 0)); err == nil || !strings.Contains(err.Error(), "no master key is available") {
		t.Errorf("%+v, err %v", res, err)
	}
	// A damaged key is an error too: no master key helps.
	key := string(readBytes(t, filepath.Join(caDir, config.LinkRootKeyFile)))
	writeFiles(t, caDir, map[string]string{config.LinkRootKeyFile: "no key"})
	if res, err := run(1, nil, after); err == nil || !strings.Contains(err.Error(), "is not the key of its certificate") {
		t.Errorf("%+v, err %v", res, err)
	}
	writeFiles(t, caDir, map[string]string{config.LinkRootKeyFile: key})
	must(1, vault, after)
	if got, _, _ := us.roots(); got != next {
		t.Errorf("us has the root %s, want %s", got, next)
	}
	// A root that was replaced at once is not good for a while.
	if _, err := RotateLinkRoot(plans[0], vault, true, after); err != nil {
		t.Fatal(err)
	}
	if res, err := run(1, nil, after); err == nil || !strings.Contains(err.Error(), "no master key is available") {
		t.Errorf("%+v, err %v", res, err)
	}
}

// Keys in the clear of an earlier run are encrypted by the first apply that has a master
// key, that of the next root as well. The other runs say where they are.
func TestLinkRotation_NextKeyIsEncryptedInPlace(t *testing.T) {
	now := time.Now()
	vault := testVault(t)
	for _, encrypted := range []bool{false, true} { // the key of the root
		t.Run(fmt.Sprintf("root key encrypted %t", encrypted), func(t *testing.T) {
			plans, caDir := rotationPlans(t, "", "eu")
			rootKey, nextKey := filepath.Join(caDir, config.LinkRootKeyFile), filepath.Join(caDir, config.LinkNextRootKeyFile)
			writeRoot(t, caDir, now)
			if _, err := RotateLinkRoot(plans[0], nil, false, now); err != nil {
				t.Fatal(err)
			}
			want := []string{rootKey, nextKey}
			if encrypted {
				encryptKey(t, rootKey, vault)
				want = want[1:]
			}
			api := newFakeLinkCA(t, "eu")
			before := dirFiles(t, caDir)
			res, err := EnsureLinkCA(t.Context(), plans[0], api, LinkCAOptions{Now: now, Vault: vault})
			if err != nil {
				t.Fatal(err)
			}
			if !maps.Equal(before, dirFiles(t, caDir)) {
				t.Error("a run that may not create the root changed ca_dir")
			}
			if !slices.Equal(res.KeysInTheClear, want) || len(res.KeysEncrypted) != 0 {
				t.Errorf("a daemon run: %+v", res)
			}
			for _, path := range want {
				if !strings.Contains(res.SteadyWarnings(), path) {
					t.Errorf("no %s in %q", path, res.SteadyWarnings())
				}
			}

			if encrypted {
				// Another master key than the one of the root encrypts nothing.
				if _, err := EnsureLinkCA(t.Context(), plans[0], api, LinkCAOptions{Now: now, Vault: testVault(t), MayCreateRoot: true}); err == nil {
					t.Error("an apply with another master key had no error")
				}
				if !maps.Equal(before, dirFiles(t, caDir)) {
					t.Error("an apply with another master key changed ca_dir")
				}
			}

			res, err = EnsureLinkCA(t.Context(), plans[0], api, LinkCAOptions{Now: now, Vault: vault, MayCreateRoot: true})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(res.KeysEncrypted, want) || len(res.KeysInTheClear) != 0 || !res.Changed() {
				t.Errorf("an apply: %+v", res)
			}
			for _, path := range want {
				if !strings.Contains(res.String(), "link root key "+path+" encrypted with the master key") ||
					!strings.Contains(res.Warnings(), path+" is now encrypted with the master key of this run") {
					t.Errorf("no word of %s in %q", path, res)
				}
			}
			for path, cert := range map[string]string{rootKey: config.LinkRootCertFile, nextKey: config.LinkNextRootCertFile} {
				root, err := readLinkRoot(filepath.Join(caDir, cert), path)
				if err == nil {
					_, err = root.key(vault)
				}
				if data := readBytes(t, path); err != nil || !strings.HasPrefix(string(data), crypto.EncryptedPrefix) {
					t.Errorf("%s: %v", path, err)
				}
			}

			if res, err = EnsureLinkCA(t.Context(), plans[0], api, LinkCAOptions{Now: now, Vault: vault, MayCreateRoot: true}); err != nil || res.Changed() || res.Warnings() != "" {
				t.Errorf("the apply after it: %+v, err %v", res, err)
			}
		})
	}
}

// A run that only reports writes nothing and calls nothing but the status:
// it names the steps that are due.
func TestLinkRotation_ReportOnly(t *testing.T) {
	plans, caDir := rotationPlans(t, ", activation_delay: 1h", "eu")
	api := newFakeLinkCA(t, "eu")
	now := time.Now()
	if _, err := EnsureLinkCA(t.Context(), plans[0], api, LinkCAOptions{MayCreateRoot: true, Now: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := RotateLinkRoot(plans[0], nil, false, now); err != nil {
		t.Fatal(err)
	}
	before := readRotationFile(t, caDir)
	for _, tt := range []struct {
		at   time.Time
		want string
	}{
		{now.Add(time.Minute), "must trust the next link root"},
		{now.Add(2 * time.Hour), "becomes the root"},
	} {
		n := api.callCount()
		res, err := EnsureLinkCA(t.Context(), plans[0], api, LinkCAOptions{ReportOnly: true, Now: tt.at})
		if err != nil {
			t.Fatal(err)
		}
		sameCalls(t, api.callsSince(n), statusOnly)
		mustContain(t, res.RotationDue, tt.want)
		if !strings.Contains(res.String(), "[DUE] Link root rotation") || res.Changed() {
			t.Fatalf("result %+v", res)
		}
		if after := readRotationFile(t, caDir); after.NextFingerprint != before.NextFingerprint || after.PreviousFingerprint != "" {
			t.Fatalf("the rotation changed: %+v", after)
		}
	}
}

// The one-step rotation replaces the root in ca_dir at once and gives up a
// prepared next root; each region then installs an intermediate of the new
// root with ReplaceRoot, which leaves the new root alone in its bundle.
func TestLinkRotation_Immediately(t *testing.T) {
	plans, caDir := rotationPlans(t, "", "eu", "us")
	eu, us := newFakeLinkCA(t, "eu"), newFakeLinkCA(t, "us")
	now := time.Now()
	if _, err := EnsureLinkCA(t.Context(), plans[0], eu, LinkCAOptions{MayCreateRoot: true, Now: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureLinkCA(t.Context(), plans[1], us, LinkCAOptions{Now: now}); err != nil {
		t.Fatal(err)
	}
	oldRoot := fileFingerprint(t, filepath.Join(caDir, config.LinkRootCertFile))
	prepared, err := RotateLinkRoot(plans[0], nil, false, now)
	if err != nil {
		t.Fatal(err)
	}
	// eu trusts the prepared root; it is given up.
	if _, err := EnsureLinkCA(t.Context(), plans[0], eu, LinkCAOptions{Now: now}); err != nil {
		t.Fatal(err)
	}

	vault := testVault(t)
	replaced, err := RotateLinkRoot(plans[0], vault, true, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(replaced.Replaced) != 2 || replaced.Replaced[0] != oldRoot || replaced.Replaced[1] != prepared.Fingerprint {
		t.Fatalf("replaced %v, want %s and %s", replaced.Replaced, oldRoot, prepared.Fingerprint)
	}
	if got := fileFingerprint(t, filepath.Join(caDir, config.LinkRootCertFile)); got != replaced.Fingerprint {
		t.Fatalf("ca_dir root %s, want %s", got, replaced.Fingerprint)
	}
	for _, name := range []string{config.LinkNextRootCertFile, config.LinkNextRootKeyFile, "link-root-new.pem", "link-root-new.key"} {
		if _, err := os.Stat(filepath.Join(caDir, name)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s is still there: %v", name, err)
		}
	}
	if !strings.HasPrefix(string(readBytes(t, filepath.Join(caDir, config.LinkRootKeyFile))), "!enc:") {
		t.Fatal("the new root key is not encrypted with the master key")
	}

	for _, region := range []struct {
		plan *config.DeploymentPlan
		api  *fakeLinkCA
	}{{plans[0], eu}, {plans[1], us}} {
		res, err := EnsureLinkCA(t.Context(), region.plan, region.api, LinkCAOptions{Vault: vault, Now: now.Add(2 * time.Minute)})
		if err != nil {
			t.Fatal(err)
		}
		if !res.Installed || res.Reason != linkReasonReplace {
			t.Fatalf("region %s: %+v", region.api.region, res)
		}
		mustContain(t, res.Rotation, "moved to the link root "+replaced.Fingerprint+" at once")
		wantRoots(t, region.api, replaced.Fingerprint, "", "")
	}
}

// A switch that wrote its state and stopped before it moved the files is
// finished by the next run; files that do not agree with the state are an
// error that names them.
func TestLinkRotation_HalfWaySwitch(t *testing.T) {
	plans, caDir := rotationPlans(t, ", activation_delay: 1h", "eu")
	api := newFakeLinkCA(t, "eu")
	now := time.Now()
	if _, err := EnsureLinkCA(t.Context(), plans[0], api, LinkCAOptions{MayCreateRoot: true, Now: now}); err != nil {
		t.Fatal(err)
	}
	oldRoot := fileFingerprint(t, filepath.Join(caDir, config.LinkRootCertFile))
	prepared, err := RotateLinkRoot(plans[0], nil, false, now)
	if err != nil {
		t.Fatal(err)
	}
	f, _ := linkCADir(plans[0])
	if err := f.writeRotation(linkRotation{PreviousFingerprint: oldRoot, SwitchedAt: now, DropPreviousAt: now.Add(25 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	root, err := readLinkRoot(f.cert, f.key)
	if err != nil {
		t.Fatal(err)
	}
	if _, next, err := f.readRotation(root, nil); err != nil || next != nil {
		t.Fatalf("next %v, err %v", next, err)
	}
	if got := fileFingerprint(t, f.cert); got != prepared.Fingerprint {
		t.Fatalf("ca_dir root %s, want the next root %s", got, prepared.Fingerprint)
	}

	// A rotation that names a next root that is not there.
	if err := f.writeRotation(linkRotation{NextFingerprint: "abcd", ActivateAt: now}); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureLinkCA(t.Context(), plans[0], api, LinkCAOptions{Now: now}); err == nil ||
		!strings.Contains(err.Error(), config.LinkNextRootCertFile) {
		t.Fatalf("got %v, want an error naming %s", err, config.LinkNextRootCertFile)
	}
}

// pki rotate-link-root refuses a plan whose root it does not keep, and a
// ca_dir without a root.
func TestRotateLinkRoot_Refused(t *testing.T) {
	files, _ := linkPlan(t, "../root/link.pem,../root/link.key")
	if _, err := RotateLinkRoot(files, nil, false, time.Now()); err == nil || !strings.Contains(err.Error(), "rotates only") {
		t.Fatalf("files of a root: %v", err)
	}
	plans, _ := rotationPlans(t, "", "eu")
	if _, err := RotateLinkRoot(plans[0], nil, true, time.Now()); err == nil || !strings.Contains(err.Error(), "no link root to rotate") {
		t.Fatalf("no root: %v", err)
	}
}

// pki rotate-link-root makes no next root whose key is less safe than the one of the root.
// A replacement at once works without the master key, as it is the way out when that is lost.
func TestRotateLinkRoot_WithoutTheMasterKey(t *testing.T) {
	plans, caDir := rotationPlans(t, "", "eu")
	writeRoot(t, caDir, time.Now())
	encryptKey(t, filepath.Join(caDir, config.LinkRootKeyFile), testVault(t))
	before := dirFiles(t, caDir)
	for want, vault := range map[string]*crypto.Vault{"no master key is available": nil, "can't be decrypted with the master key": testVault(t)} {
		_, err := RotateLinkRoot(plans[0], vault, false, time.Now())
		if err == nil || !strings.Contains(err.Error(), want) || !strings.Contains(err.Error(), "--immediately") {
			t.Errorf("err %v, want %q", err, want)
		}
		if !maps.Equal(before, dirFiles(t, caDir)) {
			t.Error("the files of ca_dir changed")
		}
	}
	if _, err := RotateLinkRoot(plans[0], nil, true, time.Now()); err != nil {
		t.Errorf("at once: %v", err)
	}
}
