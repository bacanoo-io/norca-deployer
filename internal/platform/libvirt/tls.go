// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package libvirt

import (
	"os"
	"path"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
)

// The TLS files of live migration on a VM host (section 7.3 of the design):
// the CA libvirt and its client trust, the host certificate and key of the
// daemon and of its client side, and QEMU's copies for the migration
// stream.
const (
	CACertPath     = "/etc/pki/CA/cacert.pem"
	pkiLibvirtDir  = "/etc/pki/libvirt"
	pkiPrivateDir  = "/etc/pki/libvirt/private"
	QEMUTLSDir     = "/etc/pki/qemu"
	qemuCACertPath = QEMUTLSDir + "/ca-cert.pem"
	// ConfDLibvirtd holds LIBVIRTD_OPTS on OpenRC.
	ConfDLibvirtd = "/etc/conf.d/libvirtd"
	// ListenToken is the option of LIBVIRTD_OPTS that opens the listeners
	// of libvirtd.conf on OpenRC.
	ListenToken = "--listen"
)

// CACopyPaths are the copies of the region CA on a VM host: the one the
// daemon and its client trust, and QEMU's.
func CACopyPaths() []string { return []string{CACertPath, qemuCACertPath} }

// HostCertPaths are the copies of the host certificate on a VM host.
func HostCertPaths() []string {
	return []string{
		pkiLibvirtDir + "/servercert.pem",
		pkiLibvirtDir + "/clientcert.pem",
		QEMUTLSDir + "/server-cert.pem",
		QEMUTLSDir + "/client-cert.pem",
	}
}

// HostKeyPaths are the copies of the host key on a VM host.
func HostKeyPaths() []string {
	return []string{
		pkiPrivateDir + "/serverkey.pem",
		pkiPrivateDir + "/clientkey.pem",
		QEMUTLSDir + "/server-key.pem",
		QEMUTLSDir + "/client-key.pem",
	}
}

// TLSFiles are the PEM contents a VM host gets: the libvirt CA of the
// region, the host certificate and its key. Key nil means the certificate
// on the node fits and every copy of it is there: only the CA copies are
// written then.
type TLSFiles struct {
	CA, Cert, Key []byte
}

// TLSStepName is the name of the step of TLSSteps that writes a file.
func TLSStepName(path string) string { return "libvirt TLS file " + path }

// TLSSteps write the TLS files of a VM host, one file per step so that the
// record can name each file before it is written. The CA copies come
// first, then the certificate and the key copies (only with Key). The keys
// QEMU reads belong to the QEMU group of the family (0640); the daemon's
// keys are root's (0600, in a 0700 directory). A file is written only when
// its content differs.
func TLSSteps(p *Profile, f TLSFiles) []step.Step {
	caDir := step.Dir{Path: path.Dir(CACertPath), Mode: 0o755}
	libvirtDir := step.Dir{Path: pkiLibvirtDir, Mode: 0o755}
	privateDir := step.Dir{Path: pkiPrivateDir, Mode: 0o700}
	qemuDir := step.Dir{Path: QEMUTLSDir, Mode: 0o755}
	file := func(dirs []step.Dir, p string, mode os.FileMode, content []byte) step.Step {
		return step.Step{
			Name:  TLSStepName(p),
			Dirs:  dirs,
			Files: []step.File{{Path: p, Mode: mode, Content: content}},
		}
	}
	steps := []step.Step{
		file([]step.Dir{caDir}, CACertPath, 0o644, f.CA),
		file([]step.Dir{qemuDir}, qemuCACertPath, 0o644, f.CA),
	}
	if f.Key == nil {
		return steps
	}
	for _, c := range HostCertPaths() {
		dir := libvirtDir
		if strings.HasPrefix(c, QEMUTLSDir+"/") {
			dir = qemuDir
		}
		steps = append(steps, file([]step.Dir{dir}, c, 0o644, f.Cert))
	}
	group := connector.ShellQuote(p.QEMUGroup)
	for _, k := range HostKeyPaths() {
		if !strings.HasPrefix(k, QEMUTLSDir+"/") {
			steps = append(steps, file([]step.Dir{libvirtDir, privateDir}, k, 0o600, f.Key))
			continue
		}
		// QEMU opens its key as the QEMU user: root:<qemu group> 0640.
		s := file([]step.Dir{qemuDir}, k, 0o640, f.Key)
		q := connector.ShellQuote(k)
		s.Check = `[ "$(stat -c %G ` + q + `)" = ` + group + ` ]`
		s.Apply = "chgrp " + group + " " + q
		steps = append(steps, s)
	}
	return steps
}

// quoteConf is a string value of libvirt's configuration files. The
// values it gets (a DN pattern, an IP address, a path) carry no quote or
// backslash: the plan restricts metadata.name and metadata.region, and an
// address is parsed before it gets here.
func quoteConf(s string) string { return `"` + s + `"` }

// MigrationKeys returns the managed keys live migration sets, per file
// (section 7.3): in the server configuration the DN list (the patterns
// of AllowedDN), on OpenRC also the TLS listener on and the TCP one
// off; in qemu.conf QEMU's TLS directory, verification and force, and the
// migration address and ports. Values are written verbatim.
func MigrationKeys(p *Profile, allowedDN []string, addr string, minPort, maxPort int) map[string][]Key {
	dn := make([]string, len(allowedDN))
	for i, d := range allowedDN {
		dn[i] = quoteConf(d)
	}
	server := []Key{{Name: "tls_allowed_dn_list", Value: "[" + strings.Join(dn, ", ") + "]"}}
	if p.OpenRC {
		server = append(server, Key{Name: "listen_tls", Value: "1"}, Key{Name: "listen_tcp", Value: "0"})
	}
	return map[string][]Key{
		p.ServerConf: server,
		qemuConf: {
			{Name: "migrate_tls_x509_cert_dir", Value: quoteConf(QEMUTLSDir)},
			{Name: "migrate_tls_x509_verify", Value: "1"},
			{Name: "migrate_tls_force", Value: "1"},
			{Name: "migration_address", Value: quoteConf(addr)},
			{Name: "migration_host", Value: quoteConf(addr)},
			{Name: "migration_port_min", Value: strconv.Itoa(minPort)},
			{Name: "migration_port_max", Value: strconv.Itoa(maxPort)},
		},
	}
}

// ListenerStep enables the TLS socket of a systemd profile, without
// starting it: systemd refuses to start a socket whose service is active
// ("Socket service libvirtd.service already active, refusing"), so the
// start belongs to the guarded restart (ListenerStartCommand). On OpenRC
// there is no unit: libvirtd listens with the token ListenToken in
// LIBVIRTD_OPTS (AddToken on ConfDLibvirtd) and listen_tls in its
// configuration, and the step is the zero Step, which the caller skips.
// The plain TCP socket is never enabled.
func ListenerStep(p *Profile) step.Step {
	if p.OpenRC || p.TLSUnit == "" {
		return step.Step{}
	}
	q := connector.ShellQuote(p.TLSUnit)
	return step.Step{
		Name:  "libvirt TLS listener",
		Check: "systemctl is-enabled --quiet " + q,
		Apply: "systemctl enable " + q + "\n" +
			"log " + connector.ShellQuote(p.TLSUnit+" enabled (started with the restart of "+p.ServerService+")"),
	}
}

// ListenerStartCommand starts the TLS socket of a systemd profile while its
// service is stopped: the server service (libvirtd, or virtproxyd on the
// modular family) stops and the socket starts; the restart that follows
// starts the service, and systemd hands it the socket's fd. A connection
// to the service's other sockets can start it again in between, so the
// pair is tried three times. When the socket is not active at the end, the
// service is started again (the host is not left without its daemon) and
// the command fails. It runs only where a restart may run (no migration).
// "" on OpenRC.
func ListenerStartCommand(p *Profile) string {
	if p.OpenRC || p.TLSUnit == "" {
		return ""
	}
	svc, sock := connector.ShellQuote(p.ServerService), connector.ShellQuote(p.TLSUnit)
	return "i=0; until systemctl stop " + svc + " && systemctl start " + sock + "; do " +
		"i=$((i+1)); [ \"$i\" -ge 3 ] && break; sleep 1; done; " +
		"systemctl is-active --quiet " + sock + " || { systemctl start " + svc + "; false; }"
}

// SELinuxPaths are the paths of live migration whose SELinux labels the
// deployer restores after it wrote them (section 9.3): the TLS files and
// the configuration files it edits. On the RHEL family libvirtd.conf is
// listed too, for a node that keeps the monolithic daemon.
func SELinuxPaths(p *Profile) []string {
	paths := []string{CACertPath, pkiLibvirtDir, QEMUTLSDir, qemuConf, p.ServerConf}
	if p.Modular {
		paths = append(paths, "/etc/libvirt/libvirtd.conf")
	}
	return paths
}
