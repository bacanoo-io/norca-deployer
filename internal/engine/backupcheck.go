// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/backupstore"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// storeFinding is what the check of a destination from a server found.
type storeFinding struct {
	destination string
	text        string
	stops       bool // else it is a warning
	normal      bool // it is no fault, and only for a run that reads
}

// checkBackupStores asks the backup stores, each from every server that takes part, with a
// request that only reads. A fault stops the apply only when the destination, its login or the
// server is new: a store that is down for an hour must not stop an apply about something else.
func (r *Runner) checkBackupStores(ctx context.Context, masters []*target) error {
	if r.check != nil || r.plan.Backup == nil || !r.plan.Backup.Enabled {
		return nil // the daemon compares the nodes often, and the store is not one of them
	}
	servers := slices.DeleteFunc(takingPart(masters), func(t *target) bool { return t.err != nil || t.conn == nil })
	found := make([][]storeFinding, len(servers))
	place := map[*target]int{}
	for i, t := range servers {
		place[t] = i
	}
	r.eachNode(servers, func(t *target) { found[place[t]] = r.checkStoresFrom(ctx, t) })
	if ctx.Err() != nil {
		return interrupted(ctx, "the check of the backup stores (nothing was changed)")
	}

	type fault struct{ destination, text string }
	var faults []fault // in the order of the servers
	hosts := map[fault][]string{}
	for i, t := range servers {
		for _, f := range found[i] {
			if f.normal {
				if r.reading != nil {
					r.reading.remark(fmt.Sprintf("[%s] backup destination %q: %s", t.node.Host, f.destination, f.text))
				}
				continue
			}
			if !f.stops {
				r.printf("    [WARN] [%s] backup destination %q: %s\n", t.node.Host, f.destination, f.text)
				continue
			}
			key := fault{f.destination, f.text}
			if hosts[key] == nil {
				faults = append(faults, key)
			}
			hosts[key] = append(hosts[key], t.node.Host)
		}
	}
	if len(faults) == 0 {
		return nil
	}
	var sb strings.Builder
	for _, f := range faults {
		fmt.Fprintf(&sb, "\n - node [%s]: backup destination %q: %s", strings.Join(hosts[f], "], ["), f.destination, f.text)
	}
	return fmt.Errorf("the check of the backup stores, which only reads them, failed (nothing was changed):%s", sb.String())
}

// checkStoresFrom checks the destinations from one server.
func (r *Runner) checkStoresFrom(ctx context.Context, t *target) []storeFinding {
	var res []storeFinding
	var conf, logins []byte // of the server, read once
	read := false
	for i, d := range r.plan.Backup.AllDestinations() {
		if !d.IsS3() {
			if warning, remark := checkDirectory(t, d.Path); warning != "" || remark != "" {
				res = append(res, storeFinding{destination: d.Name, text: warning + remark, normal: warning == ""})
			}
			continue
		}
		text, warns := r.checkStore(ctx, t, &d, r.backupStores[i])
		if text == "" {
			continue
		}
		f := storeFinding{destination: d.Name, text: text, stops: !warns}
		if f.stops {
			if !read {
				conf, _ = t.conn.ReadFile(t.configFile()) // one without the file is new
				logins, _ = t.conn.ReadFile(joinPath(t.paths, t.paths.TLSDir, backupCredentialsFile))
				read = true
			}
			if r.hasStore(t, &d, r.backupStores[i], conf, logins) {
				f.stops = false
				f.text += ". The server has this destination already, so an apply goes on, but its backups fail until this is repaired"
			}
		}
		res = append(res, f)
	}
	return res
}

// checkStore checks an S3 destination from a server. The text says what is wrong, "" for nothing, and
// warns that nobody can say from here that the backups fail for it.
func (r *Runner) checkStore(ctx context.Context, t *target, d *config.BackupDestinationConfig, s backupStore) (text string, warns bool) {
	store := backupstore.Store{
		Endpoint: d.Endpoint, Bucket: d.Bucket, Region: d.Region, PathStyle: d.ForcePathStyle, Login: s.login,
		Prefix: strings.ReplaceAll(cmp.Or(d.Prefix, backupstore.DefaultPrefix), "${region}", r.plan.Metadata.Region),
	}
	if s.ca != nil {
		store.Roots = x509.NewCertPool()
		store.Roots.AppendCertsFromPEM(s.ca)
	} else if !strings.HasPrefix(d.Endpoint, "http://") {
		store.Roots = nodeRoots(t)
	}
	err := store.Check(ctx, func(ctx context.Context, address string) (net.Conn, error) {
		return connector.DialFromNode(ctx, t.conn, address)
	})
	switch {
	case err == nil:
		return "", false
	case errors.Is(err, connector.ErrDialRefused):
		return "not checked: " + err.Error(), true
	case errors.Is(err, backupstore.ErrMayNotList), errors.Is(err, backupstore.ErrClock):
		return err.Error(), true
	case errors.Is(err, backupstore.ErrNoConnection) && usesProxy(t):
		return "not checked, because the agent of this server uses a proxy and the check does not: " + err.Error(), true
	}
	if _, unknown := errors.AsType[x509.UnknownAuthorityError](err); unknown && store.Roots == nil {
		return err.Error() + ". That is what this machine says, as the CAs that the server trusts are not known here: name the CA with ca_file", true
	}
	return err.Error(), false
}

// hasStore says whether a server has the destination with the same login and CA already. conf and
// logins are its files.
func (r *Runner) hasStore(t *target, d *config.BackupDestinationConfig, s backupStore, conf, logins []byte) bool {
	if !bytes.Contains(conf, []byte(backupDestination(d, t.paths))) {
		return false
	}
	if s.login != nil && !bytes.Contains(logins, []byte(backupstore.Profile{Name: s.name, Login: *s.login}.Section())) {
		return false
	}
	if s.ca != nil {
		ca, err := t.conn.ReadFile(joinPath(t.paths, t.paths.TLSDir, backupCAFileName(s.name)))
		return err == nil && bytes.Equal(ca, s.ca)
	}
	return true
}

// rootFiles are the bundles of trusted CAs of the Linux distributions, in the order in which the
// agent looks for them.
var rootFiles = []string{
	"/etc/ssl/certs/ca-certificates.crt",
	"/etc/pki/tls/certs/ca-bundle.crt",
	"/etc/ssl/ca-bundle.pem",
	"/etc/pki/tls/cacert.pem",
	"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem",
	"/etc/ssl/cert.pem",
}

// nodeRoots are the CAs that a server trusts, nil when they are not known: Windows has them in no
// file.
func nodeRoots(t *target) *x509.CertPool {
	if t.isWindows() {
		return nil
	}
	for _, file := range rootFiles {
		data, err := t.conn.ReadFile(file)
		if err != nil {
			continue
		}
		if pool := x509.NewCertPool(); pool.AppendCertsFromPEM(data) {
			return pool
		}
	}
	return nil
}

// proxyQuestion prints "proxy" when the service of the agent has the variable of a proxy. A proxy
// can have a password in its address, so no value is printed.
const proxyQuestion = `{ systemctl show norca -p Environment --value; ` +
	`systemctl show norca -p EnvironmentFiles --value | sed 's/ (ignore_errors=.*//' | while read -r f; do cat "$f"; done; ` +
	`cat /etc/conf.d/norca; } 2>/dev/null | tr ' "' '\n\n' | grep -iqE '^https?_proxy=.' && echo proxy; true`

const windowsProxyQuestion = `if ('HTTPS_PROXY', 'HTTP_PROXY' | Where-Object { [Environment]::GetEnvironmentVariable($_, 'Machine') }) { 'proxy' }`

func usesProxy(t *target) bool {
	question := proxyQuestion
	if t.isWindows() {
		question = windowsProxyQuestion
	}
	out, err := connector.Query(t.conn, question)
	return err == nil && strings.TrimSpace(out) == "proxy"
}
