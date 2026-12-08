// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/host"
)

func facts(id, ver string) *host.Facts {
	f := &host.Facts{OSID: id, OSVersion: ver, Arch: "amd64", Init: host.InitSystemd}
	switch id {
	case "debian", "ubuntu":
		f.Family = host.FamilyDebian
	case "alpine":
		f.Family, f.Init = host.FamilyAlpine, host.InitOpenRC
	case "sles":
		f.Family = "suse"
	default:
		f.Family = host.FamilyRHEL
	}
	return f
}

func names(ps []Package) []string {
	var out []string
	for _, p := range ps {
		out = append(out, p.Name)
	}
	return out
}

func repos(ps []Package) map[string]string {
	m := map[string]string{}
	for _, p := range ps {
		m[p.Name] = p.Repository
	}
	return m
}

var all = Options{Daemon: true, RBD: true, Development: true}

func TestPackagesDebian(t *testing.T) {
	want := []string{"libvirt0", "libvirt-daemon-system", "qemu-system-x86", "qemu-utils", "ovmf",
		"libvirt-daemon-driver-storage-rbd", "qemu-block-extra", "libvirt-dev"}
	if got := names(Packages(facts("debian", "12"), all)); !slices.Equal(got, want) {
		t.Fatalf("debian 12: %v", got)
	}
	if got := names(Packages(facts("debian", "13"), all)); !slices.Contains(got, "libvirt-daemon-lock") || len(got) != len(want)+1 {
		t.Fatalf("debian 13: %v", got)
	}
}

func TestPackagesUbuntuUniverse(t *testing.T) {
	for n, r := range repos(Packages(facts("ubuntu", "24.04"), all)) {
		want := "main"
		if n == "libvirt-daemon-driver-storage-rbd" || n == "libvirt-dev" {
			want = "universe"
		}
		if r != want {
			t.Errorf("%s: %s, want %s", n, r, want)
		}
	}
}

func TestPackagesRHEL(t *testing.T) {
	want := []string{"libvirt-libs", "libvirt-daemon-driver-qemu", "libvirt-daemon-driver-storage-core",
		"libvirt-daemon-driver-secret", "libvirt-daemon-driver-network", "libvirt-daemon-driver-nodedev",
		"libvirt-daemon-proxy", "libvirt-daemon-log", "libvirt-daemon-lock", "libvirt-daemon-common",
		"libvirt-client", "qemu-kvm-core", "qemu-img", "edk2-ovmf", "libvirt-daemon-driver-storage-rbd", "qemu-kvm-block-rbd"}
	got := names(Packages(facts("rocky", "9.9"), Options{Daemon: true, RBD: true}))
	if !slices.Equal(got, want) {
		t.Fatalf("rocky 9: %v", got)
	}
	for _, n := range got {
		if n == "libvirt-daemon-kvm" || n == "libvirt-daemon-config-network" {
			t.Errorf("unexpected %s", n)
		}
	}
	if r := repos(Packages(facts("rocky", "9.9"), all))["libvirt-devel"]; r != "CRB" {
		t.Errorf("libvirt-devel: %q", r)
	}
}

func TestPackagesAlpine(t *testing.T) {
	want := []string{"libvirt-libs", "libvirt", "libvirt-daemon", "libvirt-daemon-openrc", "libvirt-qemu",
		"libvirt-client", "qemu-system-x86_64", "qemu-img", "ovmf", "qemu-block-rbd"}
	ps := Packages(facts("alpine", "3.22"), Options{Daemon: true, RBD: true})
	if got := names(ps); !slices.Equal(got, want) {
		t.Fatalf("alpine: %v", got)
	}
	for _, p := range ps {
		if p.Repository != "community" {
			t.Errorf("%s: %s", p.Name, p.Repository)
		}
	}
}

func TestPackagesLibraryOnly(t *testing.T) {
	for id, lib := range map[string]string{"debian": "libvirt0", "rocky": "libvirt-libs", "alpine": "libvirt-libs"} {
		if got := names(Packages(facts(id, "13"), Options{})); !slices.Equal(got, []string{lib}) {
			t.Errorf("%s: %v", id, got)
		}
	}
}

func TestNoCephDevPackages(t *testing.T) {
	re := regexp.MustCompile(`^(librbd-dev|librbd-devel|ceph-dev|ceph-common)$`)
	for _, id := range []string{"debian", "ubuntu", "rocky", "alpine"} {
		for _, arch := range []string{"amd64", "arm64"} {
			for i := range 8 {
				f := facts(id, "13")
				f.Arch = arch
				o := Options{Daemon: i&1 != 0, RBD: i&2 != 0, Development: i&4 != 0}
				for _, p := range Packages(f, o) {
					if re.MatchString(p.Name) {
						t.Errorf("%s %v: %s", id, o, p.Name)
					}
				}
			}
		}
	}
}

func TestProfileUnits(t *testing.T) {
	p, err := ProfileFor(facts("debian", "12"))
	if err != nil {
		t.Fatal(err)
	}
	if p.Modular || p.TLSUnit != "libvirtd-tls.socket" || p.ServerConf != "/etc/libvirt/libvirtd.conf" ||
		p.QEMUGroup != "libvirt-qemu" || p.QEMUBinary != "/usr/bin/qemu-system-x86_64" ||
		!slices.Equal(p.Sockets, []string{"libvirtd.socket", "libvirtd-ro.socket", "virtlogd.socket", "virtlockd.socket"}) ||
		!slices.Equal(p.Services, []string{"libvirtd.service"}) {
		t.Errorf("debian: %+v", p)
	}
	p, err = ProfileFor(facts("rocky", "9.9"))
	if err != nil {
		t.Fatal(err)
	}
	if !p.Modular || p.TLSUnit != "virtproxyd-tls.socket" || p.ServerConf != "/etc/libvirt/virtproxyd.conf" ||
		p.QEMUGroup != "qemu" || p.QEMUBinary != "/usr/libexec/qemu-kvm" ||
		!slices.Equal(p.Sockets, []string{"virtqemud.socket", "virtqemud-ro.socket", "virtqemud-admin.socket",
			"virtstoraged.socket", "virtsecretd.socket", "virtnetworkd.socket", "virtnodedevd.socket",
			"virtproxyd.socket", "virtlogd.socket", "virtlockd.socket"}) ||
		!slices.Equal(p.Services, []string{"virtqemud.service"}) {
		t.Errorf("rocky: %+v", p)
	}
	p, err = ProfileFor(facts("alpine", "3.22"))
	if err != nil {
		t.Fatal(err)
	}
	if !p.OpenRC || !slices.Equal(p.Services, []string{"libvirtd", "virtlogd"}) ||
		p.ServerConf != "/etc/libvirt/libvirtd.conf" || p.QEMUGroup != "qemu" {
		t.Errorf("alpine: %+v", p)
	}
}

func TestProfileRefusals(t *testing.T) {
	_, err := ProfileFor(facts("debian", "11"))
	if err == nil || !strings.Contains(err.Error(), "Debian 11 is not supported for libvirt") {
		t.Errorf("debian 11: %v", err)
	}
	for _, f := range []*host.Facts{facts("ubuntu", "20.04"), facts("rhel", "8.9"), facts("alpine", "3.21"), facts("sles", "15")} {
		if _, err := ProfileFor(f); err == nil {
			t.Errorf("%s %s: no error", f.OSID, f.OSVersion)
		}
	}
	d := facts("debian", "12")
	d.Init = host.InitOpenRC
	if _, err := ProfileFor(d); err == nil {
		t.Error("debian openrc: no error")
	}
	a := facts("debian", "12")
	a.Arch = "arm"
	if _, err := ProfileFor(a); err == nil {
		t.Error("arm: no error")
	}
	a.Arch = "arm64"
	if _, err := ProfileFor(a); err != nil {
		t.Errorf("arm64: %v", err)
	}
	if ArchWarning(a) != "libvirt on arm64 is not tested" || ArchWarning(facts("debian", "12")) != "" {
		t.Error("ArchWarning")
	}
	if UntestedWarning(facts("fedora", "41")) != "libvirt: Fedora/CentOS Stream are not tested" ||
		UntestedWarning(facts("centos", "10")) == "" || UntestedWarning(facts("rocky", "9.9")) != "" {
		t.Error("UntestedWarning")
	}
}

func TestShippedDefaults(t *testing.T) {
	has := func(ds []Default, d Default) bool { return slices.Contains(ds, d) }
	p, _ := ProfileFor(facts("debian", "12"))
	ds := ShippedDefaults(p)
	for _, d := range []Default{
		{"/etc/libvirt/qemu.conf", "migration_port_min", "49152", false},
		{"/etc/libvirt/qemu.conf", "migrate_tls_force", "0", false},
		{p.ServerConf, "tls_allowed_dn_list", "", false},
	} {
		if !has(ds, d) {
			t.Errorf("missing %+v", d)
		}
	}
	for _, id := range []string{"debian", "rocky", "alpine"} {
		p, _ := ProfileFor(facts(id, "13"))
		if id == "rocky" {
			p, _ = ProfileFor(facts(id, "9.9"))
		}
		if id == "alpine" {
			p, _ = ProfileFor(facts(id, "3.22"))
		}
		ds := ShippedDefaults(p)
		for _, k := range []string{"tls_allowed_dn_list", "migrate_tls_x509_cert_dir", "migrate_tls_x509_verify",
			"migrate_tls_force", "migration_address", "migration_host", "migration_port_min", "migration_port_max"} {
			if !slices.ContainsFunc(ds, func(d Default) bool { return d.Key == k }) {
				t.Errorf("%s: no %s", id, k)
			}
		}
		if id == "alpine" {
			for _, d := range []Default{{p.ServerConf, "listen_tls", "1", false}, {p.ServerConf, "listen_tcp", "0", false},
				{"/etc/conf.d/libvirtd", "LIBVIRTD_OPTS", "", false}} {
				if !has(ds, d) {
					t.Errorf("alpine missing %+v", d)
				}
			}
		}
	}
}

// Ubuntu 26.04 ships virtlockd in libvirt-daemon-lock, which only a
// Recommends of libvirt-daemon pulls, and apt installs without them; 24.04
// has it in libvirt-daemon-system, and no such package (doc/errors.md 6.3).
func TestPackagesUbuntuDaemonLock(t *testing.T) {
	for version, want := range map[string]bool{"22.04": false, "24.04": false, "26.04": true, "26.10": true} {
		got := Packages(facts("ubuntu", version), all)
		if has := slices.Contains(names(got), "libvirt-daemon-lock"); has != want {
			t.Errorf("ubuntu %s: libvirt-daemon-lock %t, want %t", version, has, want)
		}
		if r := repos(got)["libvirt-daemon-lock"]; want && r != "main" {
			t.Errorf("ubuntu %s: libvirt-daemon-lock from %q, want main", version, r)
		}
	}
}

// libvirt-daemon-lock is a package of Debian from 13 and of Ubuntu from
// 26.04: a derivative of the Debian family numbers its own releases
// (Linux Mint 22 is of Ubuntu 24.04), and its version says nothing of it.
func TestPackagesDaemonLockOfADerivative(t *testing.T) {
	for _, id := range []string{"linuxmint", "pop", "elementary", "kali"} {
		f := facts(id, "22")
		f.Family = host.FamilyDebian
		pkgs := Packages(f, all)
		i := slices.IndexFunc(pkgs, func(p Package) bool { return p.Name == "libvirt-daemon-lock" })
		if i < 0 || !pkgs[i].Optional {
			t.Errorf("%s 22: libvirt-daemon-lock not optional: %+v", id, pkgs)
		}
	}
	for _, f := range []*host.Facts{facts("debian", "13"), facts("ubuntu", "26.04")} {
		for _, p := range Packages(f, all) {
			if p.Optional {
				t.Errorf("%s %s: optional %s", f.OSID, f.OSVersion, p.Name)
			}
		}
	}
}

// Debian testing and sid have no VERSION_ID: the release is not known, and
// libvirt-daemon-lock is optional, installed when the repositories have
// it, as on a derivative. Debian 12 and Ubuntu 24.04 still get none.
func TestPackagesDaemonLockOfAnUnknownRelease(t *testing.T) {
	for _, id := range []string{"debian", "ubuntu"} {
		pkgs := Packages(facts(id, ""), all)
		i := slices.IndexFunc(pkgs, func(p Package) bool { return p.Name == "libvirt-daemon-lock" })
		if i < 0 || !pkgs[i].Optional {
			t.Errorf("%s without a version: libvirt-daemon-lock not optional: %+v", id, pkgs)
		}
	}
	for _, f := range []*host.Facts{facts("debian", "12"), facts("ubuntu", "24.04")} {
		if slices.Contains(names(Packages(f, all)), "libvirt-daemon-lock") {
			t.Errorf("%s %s: libvirt-daemon-lock", f.OSID, f.OSVersion)
		}
	}
}
