// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/host"
)

func profileOf(t *testing.T, id, version string) *Profile {
	t.Helper()
	f := &host.Facts{Platform: "linux", OSID: id, OSVersion: version, Arch: "amd64", Init: host.InitSystemd}
	switch id {
	case "debian", "ubuntu":
		f.Family = host.FamilyDebian
	case "alpine":
		f.Family, f.Init = host.FamilyAlpine, host.InitOpenRC
	default:
		f.Family = host.FamilyRHEL
	}
	p, err := ProfileFor(f)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// The TLS files of section 7.3 with their modes; the keys QEMU reads belong
// to the QEMU group of the family.
func TestTLSStepsModes(t *testing.T) {
	want := map[string]os.FileMode{
		"/etc/pki/CA/cacert.pem":                 0o644,
		"/etc/pki/libvirt/servercert.pem":        0o644,
		"/etc/pki/libvirt/clientcert.pem":        0o644,
		"/etc/pki/libvirt/private/serverkey.pem": 0o600,
		"/etc/pki/libvirt/private/clientkey.pem": 0o600,
		"/etc/pki/qemu/ca-cert.pem":              0o644,
		"/etc/pki/qemu/server-cert.pem":          0o644,
		"/etc/pki/qemu/client-cert.pem":          0o644,
		"/etc/pki/qemu/server-key.pem":           0o640,
		"/etc/pki/qemu/client-key.pem":           0o640,
	}
	files := TLSFiles{CA: []byte("ca"), Cert: []byte("cert"), Key: []byte("key")}
	for _, tc := range []struct{ id, version, group string }{
		{"debian", "12", "libvirt-qemu"}, {"rocky", "9.6", "qemu"}, {"alpine", "3.22", "qemu"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			steps := TLSSteps(profileOf(t, tc.id, tc.version), files)
			got := map[string]os.FileMode{}
			var apply []string
			for _, s := range steps {
				for _, f := range s.Files {
					if _, dup := got[f.Path]; dup {
						t.Errorf("%s written twice", f.Path)
					}
					got[f.Path] = f.Mode
					content := "cert"
					switch {
					case f.Path == "/etc/pki/CA/cacert.pem" || f.Path == "/etc/pki/qemu/ca-cert.pem":
						content = "ca"
					case strings.Contains(f.Path, "key"):
						content = "key"
					}
					if string(f.Content) != content {
						t.Errorf("%s holds %q, want %q", f.Path, f.Content, content)
					}
				}
				for _, d := range s.Dirs {
					if d.Path == "/etc/pki/libvirt/private" && d.Mode != 0o700 {
						t.Errorf("the private directory has mode %o", d.Mode)
					}
				}
				apply = append(apply, s.Apply)
			}
			if !maps.Equal(got, want) {
				t.Fatalf("files %v\nwant %v", got, want)
			}
			all := strings.Join(apply, "\n")
			for _, k := range []string{"/etc/pki/qemu/server-key.pem", "/etc/pki/qemu/client-key.pem"} {
				if !strings.Contains(all, "chgrp '"+tc.group+"' '"+k+"'") {
					t.Errorf("no chgrp %s of %s in:\n%s", tc.group, k, all)
				}
			}
			// The record names each file before it is written: one file
			// per step.
			for _, s := range steps {
				if len(s.Files) != 1 {
					t.Errorf("step %q writes %d files", s.Name, len(s.Files))
				}
			}
		})
	}
	// A host certificate that fits (no key): only the CA copies.
	steps := TLSSteps(profileOf(t, "debian", "12"), TLSFiles{CA: []byte("ca"), Cert: []byte("cert")})
	var paths []string
	for _, s := range steps {
		paths = append(paths, s.Paths()...)
	}
	if !slices.Equal(paths, []string{"/etc/pki/CA/cacert.pem", "/etc/pki/qemu/ca-cert.pem"}) {
		t.Fatalf("without a key: %v", paths)
	}
}

// allowedDN is the DN pattern of AllowedDN: the order of the encoding,
// the one libvirt compares.
var allowedDN = []string{"O=prod,OU=libvirt-eu,CN=*"}

func TestMigrationKeysDebian(t *testing.T) {
	p := profileOf(t, "debian", "12")
	got := MigrationKeys(p, allowedDN, "10.30.0.11", 49152, 49215)
	wantQemu := []Key{
		{"migrate_tls_x509_cert_dir", `"/etc/pki/qemu"`},
		{"migrate_tls_x509_verify", "1"},
		{"migrate_tls_force", "1"},
		{"migration_address", `"10.30.0.11"`},
		{"migration_host", `"10.30.0.11"`},
		{"migration_port_min", "49152"},
		{"migration_port_max", "49215"},
	}
	if !slices.Equal(got["/etc/libvirt/qemu.conf"], wantQemu) {
		t.Errorf("qemu.conf: %v", got["/etc/libvirt/qemu.conf"])
	}
	wantServer := []Key{{"tls_allowed_dn_list", `["O=prod,OU=libvirt-eu,CN=*"]`}}
	if !slices.Equal(got["/etc/libvirt/libvirtd.conf"], wantServer) {
		t.Errorf("libvirtd.conf: %v", got["/etc/libvirt/libvirtd.conf"])
	}
	if len(got) != 2 {
		t.Errorf("files: %v", slices.Collect(maps.Keys(got)))
	}

	// Rocky: the server configuration of the modular daemons.
	rocky := MigrationKeys(profileOf(t, "rocky", "9.6"), allowedDN, "10.30.0.12", 50000, 50063)
	if !slices.Equal(rocky["/etc/libvirt/virtproxyd.conf"], wantServer) || rocky["/etc/libvirt/libvirtd.conf"] != nil {
		t.Errorf("rocky: %v", rocky)
	}
	if k := rocky["/etc/libvirt/qemu.conf"]; !slices.Contains(k, Key{"migration_port_min", "50000"}) || !slices.Contains(k, Key{"migration_port_max", "50063"}) {
		t.Errorf("rocky ports: %v", k)
	}
	// Alpine: the TLS listener is switched on in the file.
	alpine := MigrationKeys(profileOf(t, "alpine", "3.22"), allowedDN, "10.30.0.13", 49152, 49215)
	if !slices.Equal(alpine["/etc/libvirt/libvirtd.conf"], append(slices.Clone(wantServer), Key{"listen_tls", "1"}, Key{"listen_tcp", "0"})) {
		t.Errorf("alpine: %v", alpine["/etc/libvirt/libvirtd.conf"])
	}
	for _, k := range got["/etc/libvirt/libvirtd.conf"] {
		if k.Name == "listen_tls" || k.Name == "listen_tcp" {
			t.Errorf("debian sets %s", k.Name)
		}
	}
	// Every key is a managed key with its shipped default.
	for _, prof := range []*Profile{p, profileOf(t, "rocky", "9.6"), profileOf(t, "alpine", "3.22")} {
		defaults := ShippedDefaults(prof)
		for file, keys := range MigrationKeys(prof, allowedDN, "10.30.0.11", 49152, 49215) {
			for _, k := range keys {
				if !slices.ContainsFunc(defaults, func(d Default) bool { return d.File == file && d.Key == k.Name }) {
					t.Errorf("%s %s has no shipped default", file, k.Name)
				}
			}
		}
	}
}

// The TLS socket of the family is enabled, not started: systemd refuses to
// start a socket whose service is active ("Socket service libvirtd.service
// already active, refusing"), so the start belongs to the restart
// (ListenerStartCommand). The plain TCP socket never.
func TestListenerStep(t *testing.T) {
	for _, tc := range []struct{ id, version, unit string }{
		{"debian", "12", "libvirtd-tls.socket"}, {"ubuntu", "24.04", "libvirtd-tls.socket"}, {"rocky", "9.6", "virtproxyd-tls.socket"},
	} {
		s := ListenerStep(profileOf(t, tc.id, tc.version))
		if !strings.Contains(s.Apply, "systemctl enable '"+tc.unit+"'") || strings.Contains(s.Apply, "--now") ||
			s.Check != "systemctl is-enabled --quiet '"+tc.unit+"'" {
			t.Errorf("%s: %+v", tc.id, s)
		}
	}
	alpine := ListenerStep(profileOf(t, "alpine", "3.22"))
	if alpine.Name != "" || alpine.Apply != "" {
		t.Errorf("alpine has a listener step: %+v", alpine)
	}
	for _, tc := range []struct{ id, version string }{{"debian", "12"}, {"ubuntu", "24.04"}, {"rocky", "9.6"}, {"alpine", "3.22"}} {
		p := profileOf(t, tc.id, tc.version)
		s := ListenerStep(p)
		all := s.Check + s.Apply
		for _, s := range TLSSteps(p, TLSFiles{CA: []byte("c"), Cert: []byte("c"), Key: []byte("k")}) {
			all += s.Check + s.Apply
		}
		if strings.Contains(all, "libvirtd-tcp.socket") || strings.Contains(all, "virtproxyd-tcp.socket") {
			t.Errorf("%s: a TCP socket: %s", tc.id, all)
		}
	}
}

func TestSELinuxPaths(t *testing.T) {
	got := SELinuxPaths(profileOf(t, "rocky", "9.6"))
	for _, want := range []string{"/etc/pki/CA/cacert.pem", "/etc/pki/libvirt", "/etc/pki/qemu", "/etc/libvirt/qemu.conf", "/etc/libvirt/virtproxyd.conf"} {
		if !slices.Contains(got, want) {
			t.Errorf("%s missing: %v", want, got)
		}
	}
}

// The TLS socket starts while its service is stopped: the server service
// (libvirtd, or virtproxyd on the modular family) stops, the socket
// starts, and the restart that follows starts the service with the
// socket's fd. The command fails unless the socket is active at the end.
func TestListenerStartCommand(t *testing.T) {
	for _, tc := range []struct{ id, version, svc, unit string }{
		{"debian", "12", "libvirtd.service", "libvirtd-tls.socket"}, {"rocky", "9.6", "virtproxyd.service", "virtproxyd-tls.socket"},
	} {
		cmd := ListenerStartCommand(profileOf(t, tc.id, tc.version))
		stop := strings.Index(cmd, "systemctl stop '"+tc.svc+"'")
		start := strings.Index(cmd, "systemctl start '"+tc.unit+"'")
		// A socket that does not come up: the service is started again
		// and the command fails.
		end := "systemctl is-active --quiet '" + tc.unit + "' || { systemctl start '" + tc.svc + "'; false; }"
		if stop < 0 || start < stop || !strings.HasSuffix(cmd, end) {
			t.Errorf("%s: %s", tc.id, cmd)
		}
		if strings.Contains(cmd, "restart") || strings.Contains(cmd, "-tcp.socket") {
			t.Errorf("%s: %s", tc.id, cmd)
		}
	}
	if cmd := ListenerStartCommand(profileOf(t, "alpine", "3.22")); cmd != "" {
		t.Errorf("alpine: %q", cmd)
	}
}

// ListenerStartCommand run by sh against a systemctl stub: when the socket
// does not start, the service is started again and the command fails;
// when it starts, the service stays stopped for the restart.
func TestListenerStartCommandRuns(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	p := profileOf(t, "debian", "12")
	stub := func(socketStarts bool) (string, error) {
		ok := "false"
		if socketStarts {
			ok = "true"
		}
		script := `log=""
active=""
systemctl() {
  log="$log $1:$2"
  case "$1 $2" in
    "stop 'libvirtd.service'"|"stop libvirtd.service") return 0 ;;
    "start libvirtd-tls.socket") if ` + ok + `; then active=1; return 0; fi; return 1 ;;
    "start libvirtd.service") return 0 ;;
    "is-active --quiet") [ -n "$active" ] ;;
  esac
}
sleep() { :; }
` + ListenerStartCommand(p) + `
rc=$?
echo "$log"
exit $rc`
		out, err := exec.Command(sh, "-c", script).CombinedOutput()
		return string(out), err
	}
	out, err := stub(false)
	if err == nil || !strings.Contains(out, "start:libvirtd.service") {
		t.Fatalf("a socket that fails: err %v, log %q", err, out)
	}
	out, err = stub(true)
	if err != nil || strings.Contains(out, "start:libvirtd.service") {
		t.Fatalf("a socket that starts: err %v, log %q", err, out)
	}
}
