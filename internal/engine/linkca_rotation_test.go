// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca/norca/api/mtls/linkca"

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
