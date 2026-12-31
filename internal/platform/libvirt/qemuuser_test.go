// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
)

func TestQEMUUserKeys(t *testing.T) {
	alpine, err := ProfileFor(facts("alpine", "3.22"))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][]Key{"/etc/libvirt/qemu.conf": {{"user", `"qemu"`}, {"group", `"qemu"`}}}
	if got := QEMUUserKeys(alpine); !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("alpine: %v", got)
	}
	for _, f := range [][2]string{{"alpine", "3.22"}, {"debian", "12"}, {"ubuntu", "24.04"}, {"rocky", "9.9"}} {
		p, err := ProfileFor(facts(f[0], f[1]))
		if err != nil {
			t.Fatal(err)
		}
		if got := QEMUUserKeys(p); len(got) != 0 && f[0] != "alpine" {
			t.Errorf("%s: %v", f[0], got)
		}
		// No value of the user is a default: each active line is the operator's.
		if slices.ContainsFunc(ShippedDefaults(p), func(d Default) bool { return d.Key == "user" || d.Key == "group" }) {
			t.Errorf("%s: a default of the user", f[0])
		}
	}
}

// The lines of the user are apart from those of the migration, also in the texts.
func TestRecord_SplitQEMUUser(t *testing.T) {
	user := []RecordedKey{{File: qemuConf, Key: "user", Written: "u"}, {File: qemuConf, Key: "group", Written: "g"}}
	migration := []RecordedKey{{File: qemuConf, Key: "migrate_tls_force", Written: "m"}, {File: "/etc/libvirt/libvirtd.conf", Key: "user", Written: "x"}}
	for _, tt := range []struct {
		name  string
		rec   Record
		user  bool
		setUp bool
		what  string
	}{
		{"both", Record{Keys: slices.Concat(user, migration), TLS: true}, true, true, "migration setup and the user of QEMU"},
		{"the user", Record{Keys: user, CRB: true}, true, false, "user of QEMU"},
		{"migration", Record{Keys: migration}, false, true, "migration setup"},
		{"an adopted CA", Record{Keys: user, Adopted: []string{CACertPath}}, true, true, "migration setup and the user of QEMU"},
		{"nothing", Record{}, false, false, "setup"},
	} {
		all := slices.Clone(tt.rec.Keys)
		rest, lines := tt.rec.SplitQEMUUser()
		if got := len(lines) == 2; got != tt.user || len(rest.Keys)+len(lines) != len(all) || rest.TLS != tt.rec.TLS || rest.CRB != tt.rec.CRB {
			t.Errorf("%s: rest %+v, lines %+v", tt.name, rest, lines)
		}
		if !slices.Equal(tt.rec.Keys, all) {
			t.Errorf("%s: the record itself changed: %+v", tt.name, tt.rec)
		}
		if got := rest.Removable(); got != tt.setUp {
			t.Errorf("%s: a migration setup: %t", tt.name, got)
		}
		if got := tt.rec.SetupName(); got != tt.what {
			t.Errorf("%s: %q, want %q", tt.name, got, tt.what)
		}
	}
}

func TestMissingQEMUAccounts(t *testing.T) {
	p := &Profile{QEMUUser: "qemu", QEMUGroup: "qgroup"}
	id := `[ "$1 $2" = "-u qemu" ] || { echo "unexpected: $*" >&2; exit 9; }
echo 36; exit `
	for name, tt := range map[string]struct {
		id, group string
		want      []string
	}{
		"both there": {"0", "kvm:x:34:qemu\nqgroup:x:36:\n", nil},
		"no user":    {"1", "qgroup:x:36:\n", []string{"the user qemu"}},
		"no group":   {"0", "kvm:x:34:qgroup\nqgroup2:x:36:\nxqgroup:x:37:\n", []string{"the group qgroup"}},
		"none":       {"1", "", []string{"the user qemu", "the group qgroup"}},
	} {
		t.Run(name, func(t *testing.T) {
			file := filepath.Join(t.TempDir(), "group")
			if err := os.WriteFile(file, []byte(tt.group), 0o600); err != nil {
				t.Fatal(err)
			}
			shelltest.Each(t, func(t *testing.T, shell []string) {
				bin := shelltest.Commands(t, map[string]string{"id": id + tt.id, "timeout": "shift\nexec \"$@\""})
				c := connector.NewFakeConnector()
				c.Handler = func(cmd string) (string, error, bool) {
					// With the stand-in for timeout, the shell that it starts finds the one for id.
					out, err := shelltest.Run(t, shell, bin, shelltest.Functions(t, bin)+strings.ReplaceAll(cmd, "/etc/group", shelltest.Path(file)))
					return out, err, true
				}
				got, err := MissingQEMUAccounts(connector.Preview(c), p)
				if err != nil || !slices.Equal(got, tt.want) {
					t.Errorf("got %q, %v, want %q", got, err, tt.want)
				}
			})
		})
	}
	for _, answer := range []string{"", "user yes\n", "sorry\n"} {
		c := connector.NewFakeConnector()
		c.Handler = func(string) (string, error, bool) { return answer, nil, true }
		if _, err := MissingQEMUAccounts(c, p); err == nil {
			t.Errorf("answer %q: no error", answer)
		}
	}
	c := connector.NewFakeConnector()
	c.Failures["timeout"] = errors.New("connection lost")
	if _, err := MissingQEMUAccounts(c, p); err == nil {
		t.Error("a lost connection: no error")
	}
}

// QEMU opens /dev/kvm by the group of the device, unless everybody can.
func TestKVMGroupWarning(t *testing.T) {
	const want = "the user qemu is not in the group kvm, so a VM that uses KVM does not start: run 'addgroup qemu kvm' on the node, then restart libvirtd"
	alpine, err := ProfileFor(facts("alpine", "3.22"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct{ groups, dev, want string }{
		{"kvm\n", "660 kvm\n", ""},      // as the package makes it
		{"qemu kvm\n", "660 kvm\n", ""}, // by the list of members alone
		{"qemu\n", "660 kvm\n", want},
		{"qemu kvm2 xkvm\n", "660 kvm\n", want},
		{"qemu\n", "664 kvm\n", want},
		{"qemu\n", "666 kvm\n", ""},
		{"qemu\n", "660 root\n", ""}, // KVMWarning says what is wrong
		{"qemu\n", "", ""},           // no device: the VMs run without KVM
		{"", "660 kvm\n", ""},        // no answer
	} {
		c := connector.NewFakeConnector()
		c.Stderr = "sudo: unable to resolve host vm-01: Name or service not known"
		c.Responses["timeout 20 id -nG 'qemu'"] = tt.groups
		c.Responses["timeout 20 stat -c '%a %G' /dev/kvm"] = tt.dev
		if got := KVMGroupWarning(connector.Preview(c), alpine); got != tt.want {
			t.Errorf("groups %q, device %q: %q, want %q", tt.groups, tt.dev, got, tt.want)
		}
	}
	c := connector.NewFakeConnector()
	c.Failures["timeout"] = errors.New("connection lost")
	if got := KVMGroupWarning(c, alpine); got != "" {
		t.Errorf("a lost connection: %q", got)
	}
	debian, err := ProfileFor(facts("debian", "12"))
	if err != nil {
		t.Fatal(err)
	}
	c = connector.NewFakeConnector()
	if got := KVMGroupWarning(c, debian); got != "" || len(c.Commands) != 0 {
		t.Errorf("debian: %q, commands %q", got, c.Commands)
	}
}

// Each domain has a file with the number of its QEMU process. A file can be left from before
// a crash, and its number can be that of another program by now.
func TestDomainsAsRoot(t *testing.T) {
	dir := t.TempDir()
	write := func(path, content string) {
		t.Helper()
		path = filepath.Join(dir, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	process := func(pid, comm, uid string) {
		write("proc/"+pid+"/comm", comm+"\n")
		write("proc/"+pid+"/status", "Name:\t"+comm+"\nUid:\t"+uid+"\nGid:\t0\t0\t0\t0\n")
	}
	process("10", "qemu-system-x86", "0\t0\t0\t0")
	process("11", "qemu-system-x86", "36\t36\t36\t36")
	process("12", "sshd", "0\t0\t0\t0")
	process("13", "qemu-system-x86", "0\t36\t36\t36") // the effective user counts
	for name, pid := range map[string]string{"web 1": "10", "db": "11\n", "old": "12", "gone": "99", "empty": "", "half": "13"} {
		write("run/"+name+".pid", pid)
	}
	shelltest.Each(t, func(t *testing.T, shell []string) {
		bin := shelltest.Commands(t, map[string]string{"timeout": "shift\nexec \"$@\""})
		c := connector.NewFakeConnector()
		run := "/run"
		c.Handler = func(cmd string) (string, error, bool) {
			cmd = strings.NewReplacer("/run/libvirt/qemu", shelltest.Path(filepath.Join(dir, run)), "/proc/", shelltest.Path(filepath.Join(dir, "proc"))+"/").Replace(cmd)
			out, err := shelltest.Run(t, shell, bin, cmd)
			return out, err, true
		}
		if got := DomainsAsRoot(connector.Preview(c)); !slices.Equal(got, []string{"web 1"}) {
			t.Errorf("got %q", got)
		}
		run = "/none"
		if got := DomainsAsRoot(c); len(got) != 0 {
			t.Errorf("without a domain: %q", got)
		}
	})
	c := connector.NewFakeConnector()
	c.Failures["timeout"] = errors.New("connection lost")
	if got := DomainsAsRoot(c); len(got) != 0 {
		t.Errorf("a lost connection: %q", got)
	}
	// What the node writes to standard error is no domain.
	c = connector.NewFakeConnector()
	c.Stderr = "sudo: unable to resolve host vm-01: Name or service not known"
	c.Responses["timeout"] = "web 1\n"
	if got := DomainsAsRoot(c); !slices.Equal(got, []string{"web 1"}) {
		t.Errorf("with a warning of sudo: %q", got)
	}
}
