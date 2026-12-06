// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform/packages"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// driverFiles are the files that prove the drivers of section 4.1 of the
// design, per family: the RBD backend of libvirt and the RBD block driver of
// QEMU (amd64; driverFilesOf gives them for the node).
var driverFiles = map[host.Family][]string{
	host.FamilyDebian: {
		"/usr/lib/x86_64-linux-gnu/libvirt/storage-backend/libvirt_storage_backend_rbd.so",
		"/usr/lib/x86_64-linux-gnu/qemu/block-rbd.so",
	},
	host.FamilyRHEL: {
		"/usr/lib64/libvirt/storage-backend/libvirt_storage_backend_rbd.so",
		"/usr/lib64/qemu-kvm/block-rbd.so",
	},
	host.FamilyAlpine: {
		"/usr/lib/libvirt/storage-backend/libvirt_storage_backend_rbd.so",
		"/usr/lib/qemu/block-rbd.so",
	},
}

// driverFilesOf returns driverFiles of the node's family for its
// architecture: on arm64 Debian has the multiarch directory
// aarch64-linux-gnu; the RHEL family and Alpine use the same paths.
func driverFilesOf(f *host.Facts) []string {
	files := slices.Clone(driverFiles[f.Family])
	if f.Arch == "arm64" {
		for i, file := range files {
			files[i] = strings.Replace(file, "/x86_64-linux-gnu/", "/aarch64-linux-gnu/", 1)
		}
	}
	return files
}

// missingRepository takes away the repository a part of the table comes
// from (Ubuntu universe, Alpine community; on the RHEL family CRB is
// disabled and the block runs without enable_crb), and returns the repository named in the error,
// the command that fails while libvirt is not installed, and the undo.
func missingRepository(t *testing.T, f *host.Facts, c *config.LibvirtConfig) (repo, notInstalled string, undo func()) {
	t.Helper()
	edit := func(file string, re *regexp.Regexp, repl string) func() {
		data, err := os.ReadFile(file)
		if os.IsNotExist(err) {
			return func() {}
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, re.ReplaceAll(data, []byte(repl)), 0o644); err != nil {
			t.Fatal(err)
		}
		return func() {
			if err := os.WriteFile(file, data, 0o644); err != nil {
				t.Error(err)
			}
		}
	}
	switch {
	case f.OSID == "ubuntu":
		universe := regexp.MustCompile(`\buniverse\b`)
		u1 := edit("/etc/apt/sources.list", universe, "")
		u2 := edit("/etc/apt/sources.list.d/ubuntu.sources", universe, "")
		return "universe", "dpkg -s libvirt0", func() { u1(); u2() }
	case f.Family == host.FamilyRHEL:
		// Some images enable CRB (almalinux:10): it is disabled here, and
		// the CRB step of the first run enables it again.
		crb := regexp.MustCompile(`(?m)(^\[crb\][^\[]*?^enabled[ \t]*=[ \t]*)1`)
		repoFiles, err := filepath.Glob("/etc/yum.repos.d/*.repo")
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range repoFiles {
			edit(file, crb, "${1}0")
		}
		c.EnableCRB = false
		return "CRB", "rpm -q libvirt-libs", func() { c.EnableCRB = true }
	case f.Family == host.FamilyAlpine:
		u := edit("/etc/apk/repositories", regexp.MustCompile(`(?m)^(.*/community)$`), "#$1")
		return "community", "apk info -e libvirt-libs", u
	}
	return "", "", func() {}
}

// The package steps of the libvirt block run for real on this machine:
// NORCA_TEST_LIBVIRT=1 in a container of a supported distribution as root,
// with its distribution repositories reachable. The block has daemon and
// rbd, and development with enable_crb on the RHEL family. A missing
// repository stops the step before anything is installed; then the
// packages are installed, the files of the drivers and the units of the
// profile are present, and a second run changes nothing. The units are not
// started: a container has no init.
func TestLibvirtPackagesOnThisSystem(t *testing.T) {
	if os.Getenv("NORCA_TEST_LIBVIRT") != "1" {
		t.Skip("NORCA_TEST_LIBVIRT is not set (a container of a supported distribution as root)")
	}
	conn := connector.NewLocalConnector(t.Context())
	f, _, err := host.Probe(conn, &config.NodeConfig{Host: "local", Platform: "linux"})
	if err != nil {
		t.Fatal(err)
	}
	// A container runs no init system: the family's.
	f.Init = host.InitSystemd
	if f.Family == host.FamilyAlpine {
		f.Init = host.InitOpenRC
	}
	p, err := ProfileFor(f)
	if err != nil {
		t.Fatal(err)
	}
	var mgr packages.Manager
	switch f.PackageManager {
	case config.PackageManagerApt:
		mgr = packages.Apt{}
	case config.PackageManagerDnf:
		mgr = packages.Dnf{}
	case config.PackageManagerApk:
		mgr = packages.Apk{}
	default:
		t.Skipf("no package manager of the block: %q", f.PackageManager)
	}
	c := &config.LibvirtConfig{RBD: true}
	if f.Family == host.FamilyRHEL {
		c.Development, c.EnableCRB = true, true
	}
	plan := &config.DeploymentPlan{Libvirt: c}

	var out bytes.Buffer
	ex := &step.Executor{Conn: conn, Host: "local", Out: &out}
	// apply runs what the engine runs for the block without host_packages:
	// CRB, then the table in the install transaction with its candidates.
	apply := func(t *testing.T) (bool, error) {
		t.Helper()
		out.Reset()
		var steps []step.Step
		if f.Family == host.FamilyRHEL && c.Development && c.EnableCRB {
			steps = append(steps, CRBStep(f))
		}
		sel := &packages.Selection{}
		var cands []packages.Candidate
		var added []string
		for _, pk := range Packages(f, OptionsOf(c)) {
			sel.Packages = append(sel.Packages, config.HostPackage{Name: pk.Name})
			cands = append(cands, packages.Candidate{Name: pk.Name, Repository: pk.Repository})
			added = append(added, pk.Name)
		}
		ps, err := mgr.Steps(sel, packages.Context{Plan: plan, Arch: f.Arch, Candidates: cands, Added: added})
		if err != nil {
			t.Fatal(err)
		}
		changed, _, err := ex.RunAll(t.Context(), append(steps, ps...))
		return changed, err
	}
	sh := func(cmd string) (string, error) {
		b, err := exec.Command("sh", "-c", cmd).CombinedOutput()
		return string(b), err
	}

	if repo, notInstalled, undo := missingRepository(t, f, c); repo != "" {
		t.Run("missing "+repo+" installs nothing", func(t *testing.T) {
			defer undo()
			_, err := apply(t)
			if err == nil || !strings.Contains(err.Error(), "enable the "+repo+" repository") {
				t.Fatalf("without %s: %v\n%s", repo, err, out.String())
			}
			t.Logf("refused: %v", err)
			if o, err := sh(notInstalled); err == nil {
				t.Fatalf("%s succeeds: something was installed:\n%s", notInstalled, o)
			}
		})
	}

	// The package database: on apt the install step runs every time with
	// the cache refresh and reports no change by itself, so a change is
	// read from the installed packages.
	installed := func(t *testing.T) string {
		t.Helper()
		o, err := sh(map[host.Family]string{
			host.FamilyDebian: `dpkg-query -W -f '${Package} ${Version} ${Status}\n'`,
			host.FamilyRHEL:   `rpm -qa --qf '%{NAME}-%{EPOCH}:%{VERSION}-%{RELEASE}.%{ARCH}\n'`,
			host.FamilyAlpine: "apk info -v",
		}[f.Family] + " | sort")
		if err != nil {
			t.Fatalf("the installed packages: %v\n%s", err, o)
		}
		return o
	}

	// A package of the table that is installed only as a dependency of
	// another one before the first run: the run marks it as installed by
	// hand (apt-mark manual, dnf mark, an entry in /etc/apk/world), so the
	// removal of the other package leaves it.
	dep := map[host.Family]struct{ install, isDep, marked string }{
		host.FamilyDebian: {
			"apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends libvirt-clients",
			"apt-mark showauto libvirt0 | grep -qx libvirt0",
			`[ -z "$(apt-mark showauto libvirt0)" ]`,
		},
		host.FamilyRHEL: {
			"dnf install -y -q libvirt-client",
			"dnf -q --disablerepo='*' repoquery --installed --qf '%{reason}\\n' libvirt-libs | grep -qix dependency",
			"dnf -q --disablerepo='*' repoquery --installed --qf '%{reason}\\n' libvirt-libs | grep -qix user",
		},
		host.FamilyAlpine: {
			"apk add -q libvirt-client",
			"! grep -qx libvirt-libs /etc/apk/world",
			"grep -qx libvirt-libs /etc/apk/world",
		},
	}[f.Family]
	if o, err := sh(dep.install + " && " + dep.isDep); err != nil {
		t.Fatalf("a table package installed as a dependency only: %v\n%s", err, o)
	}

	before := installed(t)
	t.Run("first run installs", func(t *testing.T) {
		if _, err := apply(t); err != nil {
			t.Fatalf("%v\n%s", err, out.String())
		}
		t.Logf("first run:\n%s", out.String())
		if installed(t) == before {
			t.Fatal("nothing was installed")
		}
	})
	if t.Failed() {
		return
	}

	t.Run("a dependency of the table marked as installed by hand", func(t *testing.T) {
		if o, err := sh(dep.marked); err != nil {
			t.Fatalf("%s: %v\n%s\n%s", dep.marked, err, o, out.String())
		}
	})

	// Right after the first: a newer candidate that appears in between
	// would be taken on apt (section 10 of the design).
	t.Run("second run changes nothing", func(t *testing.T) {
		before := installed(t)
		changed, err := apply(t)
		if err != nil || changed {
			t.Fatalf("changed %t, %v\n%s", changed, err, out.String())
		}
		if after := installed(t); after != before {
			t.Fatalf("the packages changed:\n%s", out.String())
		}
		t.Logf("second run:\n%s", out.String())
	})

	t.Run("driver files", func(t *testing.T) {
		files := append([]string{p.QEMUBinary}, driverFilesOf(f)...)
		if c.Development {
			files = append(files, "/usr/include/libvirt/libvirt.h")
		}
		for _, file := range files {
			if _, err := os.Stat(file); err != nil {
				t.Errorf("%s: %v", file, err)
			}
		}
	})

	t.Run("units of the profile", func(t *testing.T) {
		exists := func(name string) bool {
			if p.OpenRC {
				_, err := os.Stat("/etc/init.d/" + name)
				return err == nil
			}
			for _, dir := range []string{"/usr/lib/systemd/system/", "/lib/systemd/system/"} {
				if _, err := os.Stat(dir + name); err == nil {
					return true
				}
			}
			return false
		}
		units := append(append([]string{}, p.Sockets...), p.Services...)
		if p.TLSUnit != "" {
			units = append(units, p.TLSUnit)
		}
		for _, u := range units {
			if !exists(u) {
				t.Errorf("unit %s is missing", u)
			}
		}
		t.Logf("%s present: %t", p.GuestsUnit, exists(p.GuestsUnit))
	})

	t.Run("versions", func(t *testing.T) {
		for _, cmd := range []string{p.DaemonVersionCmd, p.QEMUBinary + " --version"} {
			o, err := sh(cmd)
			if err != nil {
				t.Errorf("%s: %v\n%s", cmd, err, o)
				continue
			}
			t.Logf("%s: %s", cmd, strings.TrimSpace(strings.SplitN(o, "\n", 2)[0]))
		}
	})
}
