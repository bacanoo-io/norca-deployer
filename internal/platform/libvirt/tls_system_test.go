// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-pki"
)

// tlsPeer is one VM host of the TLS pair: a privileged container.
type tlsPeer struct {
	name, image, ip string
	profile         *Profile
}

// dockerRun runs docker with args and stdin, and returns its output.
func dockerRun(stdin []byte, args ...string) (string, error) {
	cmd := exec.Command("docker", args...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// sh runs a POSIX script in the peer as root.
func (p *tlsPeer) sh(stdin []byte, script string) (string, error) {
	return dockerRun(stdin, "exec", "-i", p.name, "sh", "-c", script)
}

func (p *tlsPeer) mustSh(t *testing.T, stdin []byte, script string) string {
	t.Helper()
	out, err := p.sh(stdin, script)
	if err != nil {
		t.Fatalf("%s: %s: %v\n%s", p.name, script, err, out)
	}
	return out
}

// write puts a file on the peer with its mode.
func (p *tlsPeer) write(t *testing.T, file string, mode os.FileMode, content []byte) {
	t.Helper()
	p.mustSh(t, content, fmt.Sprintf("mkdir -p '%s' && cat > '%s' && chmod %o '%s'", path.Dir(file), file, mode.Perm(), file))
}

// install installs the daemon and the RBD driver of the table and sets
// the profile of the peer. NORCA_TEST_EXTRA_CA names a PEM file dnf trusts
// in addition (a TLS-intercepting proxy of the test machine).
func (p *tlsPeer) install(t *testing.T) {
	t.Helper()
	f := &host.Facts{Platform: "linux", Arch: "amd64", Init: host.InitSystemd}
	var cmd string
	// The image name and the ID of its /etc/os-release.
	name, version, _ := strings.Cut(p.image, ":")
	f.OSVersion = version
	switch name {
	case "debian", "ubuntu":
		f.Family, f.OSID = host.FamilyDebian, name
		cmd = "apt-get update -qq && DEBIAN_FRONTEND=noninteractive apt-get install -y -qq --no-install-recommends %s >/tmp/install.log 2>&1 || { tail -20 /tmp/install.log; exit 1; }"
	case "rockylinux", "almalinux":
		f.Family, f.OSID = host.FamilyRHEL, map[string]string{"rockylinux": "rocky", "almalinux": "almalinux"}[name]
		if extra := os.Getenv("NORCA_TEST_EXTRA_CA"); extra != "" {
			ca, err := os.ReadFile(extra)
			if err != nil {
				t.Fatal(err)
			}
			p.write(t, "/etc/pki/ca-trust/source/anchors/avast-root.pem", 0o644, ca)
			p.mustSh(t, nil, "update-ca-trust")
		}
		cmd = "dnf install -y -q %s >/tmp/install.log 2>&1 || { tail -20 /tmp/install.log; exit 1; }"
	default:
		t.Fatalf("image %s: debian, ubuntu, rockylinux or almalinux", p.image)
	}
	prof, err := ProfileFor(f)
	if err != nil {
		t.Fatal(err)
	}
	p.profile = prof
	var names []string
	for _, pkg := range Packages(f, Options{Daemon: true, RBD: true}) {
		names = append(names, pkg.Name)
	}
	// The mirrors of the test machine's network fail now and then.
	var out string
	for range 3 {
		if out, err = p.sh(nil, fmt.Sprintf(cmd, strings.Join(names, " "))); err == nil {
			return
		}
	}
	t.Fatalf("%s: install: %v\n%s", p.name, err, out)
}

// setup writes what TLSSteps and MigrationKeys give the peer, and starts
// its daemons with the TLS listener (a container runs no init: the daemons
// run with --listen, as on OpenRC).
func (p *tlsPeer) setup(t *testing.T, files TLSFiles, allowed []string) {
	t.Helper()
	for _, s := range TLSSteps(p.profile, files) {
		for _, f := range s.Files {
			p.write(t, f.Path, f.Mode, f.Content)
		}
		if s.Apply != "" {
			p.mustSh(t, nil, s.Apply)
		}
	}
	for file, keys := range MigrationKeys(p.profile, allowed, p.ip, 49152, 49215) {
		data := []byte(p.mustSh(t, nil, "cat '"+file+"'"))
		out, _, err := EditKeys(data, file, keys, ShippedDefaults(p.profile), nil)
		if err != nil {
			t.Fatal(err)
		}
		p.write(t, file, 0o644, out)
	}
	start := "virtlogd -d && " + p.daemon()
	if p.profile.Modular {
		// virtproxyd has no --listen: without the TLS socket unit it
		// listens by listen_tls of its configuration.
		p.mustSh(t, nil, "echo 'listen_tls = 1' >> '"+p.profile.ServerConf+"'")
		start = "virtlogd -d && virtqemud -d && virtstoraged -d && virtsecretd -d && " + p.daemon()
	}
	if out, err := p.sh(nil, start+" && sleep 2 && virsh -c qemu:///system version"); err != nil {
		t.Skipf("libvirtd does not run in a container of %s (the lab checks the TLS pair): %v\n%s", p.image, err, out)
	}
}

// daemon is the command that starts the server daemon of the peer with its
// TLS listener.
func (p *tlsPeer) daemon() string {
	if p.profile.Modular {
		return "virtproxyd -d"
	}
	return "libvirtd -d --listen"
}

// virsh runs virsh in the peer against a URI.
func (p *tlsPeer) virsh(uri string, args ...string) (string, error) {
	return p.sh(nil, "timeout 30 virsh -c '"+uri+"' "+strings.Join(args, " "))
}

// The TLS files, the keys and the listener of the migration steps work
// between two VM hosts: NORCA_TEST_LIBVIRT_TLS=1 on a machine with docker
// (privileged containers). The images are NORCA_TEST_LIBVIRT_TLS_IMAGES
// (two, space separated, of debian, ubuntu, rockylinux or almalinux;
// default debian:12 and rockylinux:9). Each peer gets the files of
// TLSSteps from a CA the test makes and the keys of MigrationKeys; then
// virsh connects over qemu+tls both ways, a client certificate of another
// CA or of another OU is refused, and the RBD
// storage backend is there. When libvirtd cannot run in the container the
// test skips with the reason: the lab checks the pair then.
func TestLibvirtTLSPairOnThisSystem(t *testing.T) {
	if os.Getenv("NORCA_TEST_LIBVIRT_TLS") != "1" {
		t.Skip("NORCA_TEST_LIBVIRT_TLS is not set (a machine with docker, privileged containers)")
	}
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker is missing")
	}
	images := []string{"debian:12", "rockylinux:9"}
	if v := strings.Fields(os.Getenv("NORCA_TEST_LIBVIRT_TLS_IMAGES")); len(v) == 2 {
		images = v
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	id := hex.EncodeToString(suffix)
	network := "norca-lvtls-" + id
	if out, err := dockerRun(nil, "network", "create", network); err != nil {
		t.Fatalf("docker network: %v\n%s", err, out)
	}
	t.Cleanup(func() { _, _ = dockerRun(nil, "network", "rm", network) })
	peers := make([]*tlsPeer, 2)
	for i, img := range images {
		p := &tlsPeer{name: fmt.Sprintf("lvtls-%s-%d", id, i), image: img}
		if out, err := dockerRun(nil, "run", "-d", "--rm", "--privileged", "--cpus", "8", "--network", network,
			"--name", p.name, "--hostname", p.name, img, "sleep", "infinity"); err != nil {
			t.Fatalf("docker run %s: %v\n%s", img, err, out)
		}
		t.Cleanup(func() { _, _ = dockerRun(nil, "rm", "-f", p.name) })
		p.ip = strings.TrimSpace(p.mustSh(t, nil, "hostname -i | cut -d' ' -f1"))
		if net.ParseIP(p.ip) == nil {
			t.Fatalf("%s: address %q", p.name, p.ip)
		}
		peers[i] = p
	}
	for _, p := range peers {
		p.install(t)
	}

	ca, err := pki.NewCA("lab libvirt test", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The pattern of AllowedDN: the order of the encoding.
	allowed := []string{"O=lab,OU=libvirt-test,CN=*"}
	identity := func(p *tlsPeer, ou string) pki.Identity {
		return pki.Identity{CN: p.name, Organization: []string{"lab"}, OrganizationalUnit: []string{ou},
			DNS: []string{p.name, "localhost"}, IPs: []net.IP{net.ParseIP(p.ip), net.ParseIP("127.0.0.1")}}
	}
	for _, p := range peers {
		b, err := ca.IssueFor(identity(p, "libvirt-test"), 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		p.setup(t, TLSFiles{CA: ca.CertPEM, Cert: b.CertPEM, Key: b.KeyPEM}, allowed)
	}

	for i, p := range peers {
		peer := peers[1-i]
		if out, err := p.virsh("qemu+tls://"+peer.name+"/system", "list", "--all"); err != nil {
			t.Errorf("%s -> %s: %v\n%s", p.name, peer.name, err, out)
		}
		out, err := p.virsh("qemu:///system", "pool-capabilities")
		if err != nil || !strings.Contains(out, "<pool type='rbd' supported='yes'>") {
			t.Errorf("%s: pool-capabilities: %v\n%s", p.name, err, out)
		}
	}

	// A client certificate of another CA, and one of the region's CA with
	// another OU, are refused by the daemon. The client trusts the right
	// CA (pkipath holds cacert.pem, clientcert.pem and clientkey.pem).
	other, err := pki.NewCA("other", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	client, target := peers[0], peers[1]
	for name, issue := range map[string]func() (*pki.CertificateBundle, error){
		"another CA": func() (*pki.CertificateBundle, error) {
			return other.IssueFor(identity(client, "libvirt-test"), time.Hour)
		},
		"another OU": func() (*pki.CertificateBundle, error) {
			return ca.IssueFor(identity(client, "libvirt-other"), time.Hour)
		},
	} {
		b, err := issue()
		if err != nil {
			t.Fatal(err)
		}
		dir := "/tmp/pki-" + strings.ReplaceAll(name, " ", "-")
		client.write(t, dir+"/cacert.pem", 0o644, ca.CertPEM)
		client.write(t, dir+"/clientcert.pem", 0o644, b.CertPEM)
		client.write(t, dir+"/clientkey.pem", 0o600, b.KeyPEM)
		if out, err := client.virsh("qemu+tls://"+target.name+"/system?pkipath="+dir, "list"); err == nil {
			t.Errorf("%s: the daemon accepted the client:\n%s", name, out)
		}
	}

	// The order matters: the same DN in the order of RFC 4514 alone is
	// refused, so libvirt compares the order of the encoding, the one
	// AllowedDN gives (the daemon restarted with the other pattern).
	file := target.profile.ServerConf
	daemon := strings.Fields(target.daemon())[0]
	line := regexp.MustCompile(`(?m)^tls_allowed_dn_list = .*$`)
	conf := target.mustSh(t, nil, "cat '"+file+"'")
	target.write(t, file, 0o644, []byte(line.ReplaceAllLiteralString(conf, `tls_allowed_dn_list = ["CN=*,OU=libvirt-test,O=lab"]`)))
	// The images have no pkill: the daemon's pid file.
	pid := "/run/" + daemon + ".pid"
	target.mustSh(t, nil, `kill "$(cat `+pid+`)"; while kill -0 "$(cat `+pid+` 2>/dev/null)" 2>/dev/null; do sleep 1; done; rm -f `+pid+
		"; "+target.daemon()+" && sleep 2")
	if out, err := client.virsh("qemu+tls://"+target.name+"/system", "list"); err == nil {
		t.Errorf("the RFC 4514 order was accepted: libvirt compares another order than AllowedDN's\n%s", out)
	}
}
