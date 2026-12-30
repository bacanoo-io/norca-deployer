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
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/hashicorp/hcl"

	"github.com/bacanoo-io/norca-deployer/internal/backupstore"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/service"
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
// server is new: a store that is down for an hour must not stop an apply about something else. It
// never stops a restore.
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
	r.eachNode(servers, func(t *target) {
		found[place[t]] = append(r.lostLogins(t), r.checkStoresFrom(ctx, t)...)
	})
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
			if f.stops && r.restoring { // the cluster is down, and that is worse
				f.stops = false
				f.text += ". The restore goes on, but the backups of the new cluster fail until this is repaired"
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

// lostLogins finds the destinations for which a server has a login now and gets none from the plan.
// The check of the store cannot see that, and the next backup would. "auth: {type: node}" in the
// plan says that the user knows it.
func (r *Runner) lostLogins(t *target) []storeFinding {
	var open []config.BackupDestinationConfig
	inPlan := map[string]bool{}
	for _, d := range r.plan.Backup.AllDestinations() {
		inPlan[d.Name] = true
		if d.IsS3() && d.Auth == nil {
			open = append(open, d)
		}
	}
	if len(open) == 0 {
		return nil
	}
	var res []storeFinding
	had := loginsOf(t)
	inService := inServiceFile(t)
	for _, d := range open {
		from := ""
		switch {
		case slices.ContainsFunc(had, func(h storeWithLogin) bool {
			return h.name == d.Name || !inPlan[h.name] && h.bucket == d.Bucket && h.endpoint == d.Endpoint
		}):
			from = "its configuration"
		case inService:
			from = "the file of its service"
		default:
			continue
		}
		res = append(res, storeFinding{destination: d.Name, text: "the server has a login for it in " + from + ", and an apply takes that away, because the plan has none. " +
			"The backups can stop then. Give the destination a block auth, or write the type node into it if the server finds a login by itself"})
	}
	return res
}

// storeWithLogin is a destination of the configuration of a server that names a login.
type storeWithLogin struct{ name, endpoint, bucket string }

// loginsOf reads them out of the configuration that the agent of a server has now. One that the
// deployer did not write can have more files.
func loginsOf(t *target) []storeWithLogin {
	conf, _ := t.conn.ReadFile(t.configFile()) // a new server has none
	texts := [][]byte{conf}
	if !bytes.Contains(conf, []byte(generatedHead)) {
		for _, file := range configFiles(t) {
			if text, err := t.conn.ReadFile(file); err == nil && file != t.configFile() {
				texts = append(texts, text)
			}
		}
	}
	var res []storeWithLogin
	for _, text := range texts {
		res = append(res, storesWithLogin(text)...)
	}
	return res
}

// storesWithLogin reads the destinations out of a configuration. One that is no HCL has none.
func storesWithLogin(conf []byte) []storeWithLogin {
	var tree map[string]any
	if hcl.Unmarshal(conf, &tree) != nil {
		return nil
	}
	// blocks are those with a name in others. A label is a level of its own.
	blocks := func(in []map[string]any, name string) []map[string]any {
		var res []map[string]any
		for _, b := range in {
			if more, ok := b[name].([]map[string]any); ok {
				res = append(res, more...)
			}
		}
		return res
	}
	var res []storeWithLogin
	for _, labels := range blocks(blocks(blocks([]map[string]any{tree}, "server"), "backup"), "destination") {
		for name := range labels {
			for _, d := range blocks([]map[string]any{labels}, name) {
				text := func(key string) string { s, _ := d[key].(string); return s }
				if text("access_key") != "" || text("credentials_file") != "" {
					res = append(res, storeWithLogin{name, text("endpoint"), text("bucket")})
				}
			}
		}
	}
	return res
}

// configFiles are the files of the configuration directory of a node that an agent reads.
func configFiles(t *target) []string {
	dir := connector.ShellQuote(t.paths.ConfigDir)
	question := "for f in " + dir + "/*.hcl " + dir + `/*.json; do if [ -f "$f" ]; then printf '%s\n' "$f"; fi; done`
	if t.isWindows() {
		question = "Get-ChildItem -File -LiteralPath " + connector.PSQuote(t.paths.ConfigDir) + " -ErrorAction SilentlyContinue | " +
			"Where-Object { '.hcl', '.json' -contains $_.Extension } | ForEach-Object { $_.FullName }; exit 0"
	}
	out, err := connector.Query(t.conn, question)
	if err != nil {
		return nil
	}
	return strings.FieldsFunc(out, func(c rune) bool { return c == '\r' || c == '\n' })
}

// loginVariables finds a variable from which the agent takes the login of a store.
const loginVariables = `(^|[^A-Za-z0-9_])(AWS_(ACCESS_KEY|SECRET|SESSION|SHARED_CREDENTIALS|PROFILE|WEB_IDENTITY|ROLE|CONTAINER)|MINIO_(ROOT|ACCESS|SECRET))[A-Z_]*=`

var loginVariableRe = regexp.MustCompile(loginVariables)

// IsLoginVariable says whether the agent takes the login of a backup store from a variable of its
// service.
func IsLoginVariable(name string) bool { return loginVariableRe.MatchString(name + "=") }

// serviceLoginQuestion prints "login" when the file of the service has such a variable, or names a
// file with one. The deployer writes that file new. What is beside it stays: the drop-ins of
// systemd, the file in /etc/conf.d of OpenRC and the variables of a Windows service.
const serviceLoginQuestion = `f=$(systemctl show norca -p FragmentPath --value 2>/dev/null); [ -f "$f" ] || f=` + service.InitScriptPath + `
{ cat "$f"; for e in $(sed -n 's/^[[:space:]]*EnvironmentFile[[:space:]]*=[[:space:]]*-\{0,1\}//p' "$f"); do cat "$e"; done; } 2>/dev/null | grep -qE '` +
	loginVariables + `' && echo login; true`

func inServiceFile(t *target) bool {
	if t.isWindows() {
		return false
	}
	out, err := connector.Query(t.conn, serviceLoginQuestion)
	return err == nil && strings.TrimSpace(out) == "login"
}

// storesAtOnce is how many destinations one server checks at the same time. An SSH server allows ten
// sessions on a connection.
const storesAtOnce = 4

// checkStoresFrom checks the destinations from one server, several at the same time: each one that is
// down takes the whole time limit of the check.
func (r *Runner) checkStoresFrom(ctx context.Context, t *target) []storeFinding {
	all := r.plan.Backup.AllDestinations()
	found := make([]storeFinding, len(all))
	var wg sync.WaitGroup
	free := make(chan struct{}, storesAtOnce)
	for i := range all {
		free <- struct{}{}
		wg.Go(func() {
			defer func() { <-free }()
			found[i] = r.checkDestination(ctx, t, &all[i], r.backupStores[i])
		})
	}
	wg.Wait()
	return slices.DeleteFunc(found, func(f storeFinding) bool { return f.text == "" })
}

// checkDestination checks one of them. A finding without a text is none.
func (r *Runner) checkDestination(ctx context.Context, t *target, d *config.BackupDestinationConfig, s backupStore) storeFinding {
	if !d.IsS3() {
		warning, remark := checkDirectory(t, d.Path)
		return storeFinding{destination: d.Name, text: warning + remark, normal: warning == ""}
	}
	text, warns := r.checkStore(ctx, t, d, s)
	f := storeFinding{destination: d.Name, text: text, stops: text != "" && !warns}
	if f.stops {
		conf, _ := t.conn.ReadFile(t.configFile()) // one without the file is new
		logins, _ := t.conn.ReadFile(joinPath(t.paths, t.paths.TLSDir, backupCredentialsFile))
		if r.hasStore(t, d, s, conf, logins) {
			f.stops = false
			f.text += ". The server has this destination already, so an apply goes on, but its backups fail until this is repaired"
		}
	}
	return f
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
	case errors.Is(err, connector.ErrNoForwarding):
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
