// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/host"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Options are the package-relevant switches of the libvirt block.
type Options struct {
	Daemon, RBD, Development bool
}

// OptionsOf returns the options of a block.
func OptionsOf(c *config.LibvirtConfig) Options {
	return Options{Daemon: c.DaemonOn(), RBD: c.RBD, Development: c.Development}
}

// Profile is what differs between the families: the daemon model, the units
// and the files.
type Profile struct {
	Family host.Family
	// Modular is the RHEL family's set of per-driver daemons.
	Modular bool
	// QEMUUser is the user of the QEMU processes where the deployer has to set
	// it (QEMUUserKeys), "" where the package does. QEMUGroup is their group;
	// QEMUBinary the binary.
	QEMUUser, QEMUGroup, QEMUBinary string
	// ServerConf is the file with the TLS keys of the server.
	ServerConf string
	// DaemonVersionCmd prints the version of the daemon.
	DaemonVersionCmd string
	// Sockets and Services are the units the deployer enables and starts
	// (Services: OpenRC services on Alpine).
	Sockets, Services []string
	// TLSUnit is the TLS listener socket; ServerService the service that
	// reads ServerConf; GuestsUnit the libvirt-guests unit or service.
	TLSUnit, ServerService, GuestsUnit string
	OpenRC                             bool
	arch                               string
}

// Package is a package with the repository it comes from, for the errors.
// An optional package is installed only when the repositories of the node
// have it: a package a release of a derivative may lack.
type Package struct {
	Name, Repository string
	Optional         bool
}

// Default is a key of a configuration file the deployer manages. Shipped is
// the built-in value; Active is false when the file ships it commented out.
type Default struct {
	File, Key, Shipped string
	Active             bool
}

const qemuConf = "/etc/libvirt/qemu.conf"

type version struct{ major, minor int }

func parseVersion(s string) (version, bool) {
	maj, min, _ := strings.Cut(s, ".")
	a, err := strconv.Atoi(maj)
	if err != nil {
		return version{}, false
	}
	var b int
	if min != "" {
		min, _, _ = strings.Cut(min, ".")
		if b, err = strconv.Atoi(min); err != nil {
			return version{}, false
		}
	}
	return version{a, b}, true
}

func (v version) less(w version) bool {
	return v.major < w.major || v.major == w.major && v.minor < w.minor
}

// monolithicSystemd sets the units and files of the monolithic libvirtd
// under systemd: the daemon of Debian and Ubuntu, and of a node of the RHEL
// family whose operator enabled libvirtd.service.
func (p *Profile) monolithicSystemd() {
	p.Modular = false
	p.ServerConf, p.DaemonVersionCmd = "/etc/libvirt/libvirtd.conf", "libvirtd --version"
	p.Sockets = []string{"libvirtd.socket", "libvirtd-ro.socket", "virtlogd.socket", "virtlockd.socket"}
	p.Services = []string{"libvirtd.service"}
	p.TLSUnit, p.ServerService = "libvirtd-tls.socket", "libvirtd.service"
}

// ProfileFor returns the profile of a node, or why libvirt is not prepared
// on it.
func ProfileFor(f *host.Facts) (*Profile, error) {
	var minName, minVer string
	var p Profile
	switch {
	case f.Family == host.FamilyDebian && f.Init == host.InitSystemd:
		p = Profile{Family: host.FamilyDebian, QEMUGroup: "libvirt-qemu", QEMUBinary: "/usr/bin/qemu-system-x86_64",
			GuestsUnit: "libvirt-guests.service"}
		p.monolithicSystemd()
		minName, minVer = "Debian", "12"
		if f.OSID == "ubuntu" {
			minName, minVer = "Ubuntu", "22.04"
		}
	case f.Family == host.FamilyRHEL && f.Init == host.InitSystemd:
		p = Profile{Family: host.FamilyRHEL, Modular: true, QEMUGroup: "qemu", QEMUBinary: "/usr/libexec/qemu-kvm",
			ServerConf: "/etc/libvirt/virtproxyd.conf", DaemonVersionCmd: "virtqemud --version",
			Sockets: []string{"virtqemud.socket", "virtqemud-ro.socket", "virtqemud-admin.socket", "virtstoraged.socket",
				"virtsecretd.socket", "virtnetworkd.socket", "virtnodedevd.socket", "virtproxyd.socket",
				"virtlogd.socket", "virtlockd.socket"},
			Services: []string{"virtqemud.service"}, TLSUnit: "virtproxyd-tls.socket",
			ServerService: "virtproxyd.service", GuestsUnit: "libvirt-guests.service"}
		minName, minVer = "RHEL", "9"
	case f.Family == host.FamilyAlpine && f.Init == host.InitOpenRC:
		p = Profile{Family: host.FamilyAlpine, OpenRC: true, QEMUUser: "qemu", QEMUGroup: "qemu", QEMUBinary: "/usr/bin/qemu-system-x86_64",
			ServerConf: "/etc/libvirt/libvirtd.conf", DaemonVersionCmd: "libvirtd --version",
			Services: []string{"libvirtd", "virtlogd"}, ServerService: "libvirtd", GuestsUnit: "libvirt-guests"}
		minName, minVer = "Alpine", "3.22"
	default:
		return nil, fmt.Errorf("libvirt: %s/%s is not supported", f.Family, f.Init)
	}
	if v, ok := parseVersion(f.OSVersion); ok {
		min, _ := parseVersion(minVer)
		if v.less(min) {
			name := minName
			if f.OSID != "" && f.Family == host.FamilyRHEL {
				name = f.OSID
			}
			return nil, fmt.Errorf("%s %s is not supported for libvirt: it needs %s %s or newer", name, f.OSVersion, minName, minVer)
		}
	}
	switch f.Arch {
	case "amd64":
	case "arm64":
		p.arch = "arm64"
		if p.Family == host.FamilyRHEL {
			p.QEMUBinary = "/usr/libexec/qemu-kvm"
		} else {
			p.QEMUBinary = "/usr/bin/qemu-system-aarch64"
		}
	default:
		return nil, fmt.Errorf("libvirt: the architecture %q is not supported (amd64, arm64)", f.Arch)
	}
	return &p, nil
}

// ArchWarning is the warning of an architecture that is accepted untested.
func ArchWarning(f *host.Facts) string {
	if f.Arch == "arm64" {
		return "libvirt on arm64 is not tested"
	}
	return ""
}

// UntestedWarning is the warning of a distribution that is detected as a
// supported family and not tested.
func UntestedWarning(f *host.Facts) string {
	if f.OSID == "fedora" || f.OSID == "centos" {
		return "libvirt: Fedora/CentOS Stream are not tested"
	}
	return ""
}

func pk(repo string, names ...string) []Package {
	out := make([]Package, len(names))
	for i, n := range names {
		out[i] = Package{Name: n, Repository: repo}
	}
	return out
}

// Packages returns the packages of the options on a node, library first. It
// holds no Ceph library or development package: the RBD drivers pull what
// they need.
func Packages(f *host.Facts, o Options) []Package {
	arm := f.Arch == "arm64"
	var out []Package
	switch f.Family {
	case host.FamilyDebian:
		ubuntu := f.OSID == "ubuntu"
		universe := func(names ...string) []Package {
			if ubuntu {
				return pk("universe", names...)
			}
			return pk("main", names...)
		}
		out = pk("main", "libvirt0")
		if o.Daemon {
			qemu := "qemu-system-x86"
			if arm {
				qemu = "qemu-system-arm"
			}
			out = append(out, pk("main", "libvirt-daemon-system")...)
			// virtlockd is a package of its own from Debian 13 and Ubuntu
			// 26.04, which only a Recommends pulls; 24.04 still has it in
			// libvirt-daemon-system (25.04 and 25.10 are not known). A
			// derivative numbers its own releases (Linux Mint 22 is of
			// Ubuntu 24.04): its version says nothing of the package, which
			// it gets when its repositories have it (LMDE 7, Kali), as a
			// release without a version does (Debian testing and sid have
			// no VERSION_ID).
			v, ok := parseVersion(f.OSVersion)
			switch {
			case f.OSID != "debian" && !ubuntu || !ok:
				out = append(out, Package{Name: "libvirt-daemon-lock", Repository: "main", Optional: true})
			case ok && (f.OSID == "debian" && v.major >= 13 || ubuntu && v.major >= 26):
				out = append(out, pk("main", "libvirt-daemon-lock")...)
			}
			out = append(out, pk("main", qemu, "qemu-utils")...)
			if !arm {
				out = append(out, pk("main", "ovmf")...)
			}
			if o.RBD {
				out = append(out, universe("libvirt-daemon-driver-storage-rbd")...)
				out = append(out, pk("main", "qemu-block-extra")...)
			}
		}
		if o.Development {
			out = append(out, universe("libvirt-dev")...)
		}
	case host.FamilyRHEL:
		out = pk("AppStream", "libvirt-libs")
		if o.Daemon {
			out = append(out, pk("AppStream", "libvirt-daemon-driver-qemu", "libvirt-daemon-driver-storage-core",
				"libvirt-daemon-driver-secret", "libvirt-daemon-driver-network", "libvirt-daemon-driver-nodedev",
				"libvirt-daemon-proxy", "libvirt-daemon-log", "libvirt-daemon-lock", "libvirt-daemon-common",
				"libvirt-client", "qemu-kvm-core", "qemu-img")...)
			if !arm {
				out = append(out, pk("AppStream", "edk2-ovmf")...)
			}
			if o.RBD {
				out = append(out, pk("AppStream", "libvirt-daemon-driver-storage-rbd", "qemu-kvm-block-rbd")...)
			}
		}
		if o.Development {
			out = append(out, pk("CRB", "libvirt-devel")...)
		}
	case host.FamilyAlpine:
		out = pk("community", "libvirt-libs")
		if o.Daemon {
			qemu := "qemu-system-x86_64"
			if arm {
				qemu = "qemu-system-aarch64"
			}
			out = append(out, pk("community", "libvirt", "libvirt-daemon", "libvirt-daemon-openrc",
				"libvirt-qemu", "libvirt-client", qemu, "qemu-img")...)
			if !arm {
				out = append(out, pk("community", "ovmf")...)
			}
			if o.RBD {
				out = append(out, pk("community", "qemu-block-rbd")...)
			}
		}
		if o.Development {
			out = append(out, pk("community", "libvirt-dev")...)
		}
	}
	return out
}

// ShippedDefaults returns the managed keys with the value libvirt uses when
// the file does not set them. Every key is shipped commented out.
func ShippedDefaults(p *Profile) []Default {
	d := []Default{
		{p.ServerConf, "tls_allowed_dn_list", "", false},
		{qemuConf, "migrate_tls_x509_cert_dir", "/etc/pki/libvirt-migrate", false},
		{qemuConf, "migrate_tls_x509_verify", "1", false},
		{qemuConf, "migrate_tls_force", "0", false},
		{qemuConf, "migration_address", "0.0.0.0", false},
		{qemuConf, "migration_host", "", false},
		{qemuConf, "migration_port_min", "49152", false},
		{qemuConf, "migration_port_max", "49215", false},
	}
	if p.OpenRC {
		d = append(d,
			Default{p.ServerConf, "listen_tls", "1", false},
			Default{p.ServerConf, "listen_tcp", "0", false},
			Default{"/etc/conf.d/libvirtd", "LIBVIRTD_OPTS", "", false})
	}
	if p.QEMUUser != "" {
		d = append(d, Default{qemuConf, "user", "root", false}, Default{qemuConf, "group", "root", false})
	}
	return d
}
