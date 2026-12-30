// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
)

// api asks the agent of a server with the norca program of that server. It only
// asks: each request is a GET.
type api struct {
	conn    connector.Connector
	windows bool
	program string
	// env are the variables of the program without the token, as "NAME", "value".
	env [][2]string
	// name is the name in the certificates of the servers.
	name string
	// dir is a private directory of this run on the server, with the token.
	// Without a token there is none.
	dir string
}

// newAPI prepares the requests for a server. close must be called at the end.
//
// The token goes into a file of a new directory that only the administrator can
// open. An apply has a directory for that, but a machine that no deployer set up
// does not.
func newAPI(m *machine, token string) (*api, error) {
	a := &api{conn: m.conn, windows: m.windows, program: m.Service.Program}
	region := regionOf(m.tree)
	a.name = "server." + region + ".norca"
	a.env = [][2]string{{"NORCA_ADDR", apiAddress(m.tree, m.Address)}, {"NORCA_REGION", region}}
	if tls := child(m.tree, "tls"); isTrue(child(tls, "http")) {
		for _, v := range [][2]string{{"NORCA_CACERT", "ca_file"}, {"NORCA_CLIENT_CERT", "cert_file"}, {"NORCA_CLIENT_KEY", "key_file"}} {
			if n := child(tls, v[1]); n != nil && n.Value != "" {
				a.env = append(a.env, [2]string{v[0], m.inDir(n.Value)})
			}
		}
	}
	if token == "" {
		return a, nil
	}
	if err := a.keep(token); err != nil {
		a.close()
		return nil, fmt.Errorf("the token cannot be put on the server: %w", err)
	}
	return a, nil
}

func isTrue(n *yaml.Node) bool { return n != nil && n.Value == "true" }

func regionOf(tree *yaml.Node) string {
	if n := child(tree, "region"); n != nil && n.Value != "" {
		return n.Value
	}
	return "global" // the default of the agent
}

// apiAddress is where the agent of a tree answers, asked from its own machine. host
// is an address of the machine, for a tree whose address only the agent knows.
func apiAddress(tree *yaml.Node, host string) string {
	scheme, port := "http", 4646
	if isTrue(child(child(tree, "tls"), "http")) {
		scheme = "https"
	}
	if n := child(child(tree, "ports"), "http"); n != nil {
		if p, err := strconv.Atoi(n.Value); err == nil && p > 0 {
			port = p
		}
	}
	addr := "127.0.0.1"
	bind := child(child(tree, "addresses"), "http")
	if bind == nil || bind.Value == "" {
		bind = child(tree, "bind_addr")
	}
	if bind != nil && bind.Value != "" {
		// addresses.http can have several, with spaces between them.
		if ip, err := netip.ParseAddr(strings.Fields(bind.Value + " ")[0]); err != nil {
			addr = host
		} else if !ip.IsUnspecified() {
			addr = ip.String()
		}
	}
	return scheme + "://" + net.JoinHostPort(addr, strconv.Itoa(port))
}

// keep puts the token into a private file.
func (a *api) keep(token string) error {
	below := connector.BelowPreview(a.conn)
	if a.windows {
		b := make([]byte, 8)
		_, _ = rand.Read(b) // it never fails: it ends the program instead
		a.dir = `C:\Windows\Temp\norca-deployer-` + hex.EncodeToString(b)
		if err := windowsdir.Secure(below, "", a.dir); err != nil {
			return err
		}
		return below.CopyFile(strings.NewReader(token), a.dir+`\token`, 0o600)
	}
	out, err := connector.QueryStdout(a.conn, `umask 077; mktemp -d "${TMPDIR:-/tmp}/norca-deployer.XXXXXX"`)
	if err != nil {
		return err
	}
	dir := strings.TrimSpace(out)
	if !strings.Contains(dir, "/norca-deployer.") || strings.ContainsAny(dir, "\n ") {
		return errors.New("mktemp gave no directory")
	}
	a.dir = dir
	return below.CopyFile(strings.NewReader("NORCA_TOKEN="+connector.ShellQuote(token)+"\n"), a.dir+"/token", 0o600)
}

// close removes the private directory, also after an abort.
func (a *api) close() {
	if a.dir == "" {
		return
	}
	cmd := "rm -rf " + connector.ShellQuote(a.dir)
	if a.windows {
		cmd = "Remove-Item -Recurse -Force -ErrorAction SilentlyContinue -LiteralPath " + connector.PSQuote(a.dir)
	}
	_ = connector.CleanupNode(a.conn, cmd)
	a.dir = ""
}

// statusError is an answer of the agent with an error.
type statusError struct {
	path   string
	status int
	// out is the output of the program, with the reason of the agent.
	out string
}

func (e *statusError) Error() string {
	if e.status == 403 {
		return fmt.Sprintf("%s: the token has no right to read this", e.path)
	}
	return fmt.Sprintf("%s: HTTP %d", e.path, e.status)
}

var badStatusRe = regexp.MustCompile(`Unexpected response code: (\d{3})`)

// get reads the answer to a request into v.
func (a *api) get(path string, v any) error {
	out, err := a.call(path)
	if err != nil && strings.Contains(out+err.Error(), "x509: ") {
		// A certificate that the deployer did not make often has the name of the
		// server alone, and no address.
		a.env = append(a.env, [2]string{"NORCA_TLS_SERVER_NAME", a.name})
		out, err = a.call(path)
	}
	path, _, _ = strings.Cut(path, "?")
	if err != nil {
		if m := badStatusRe.FindStringSubmatch(out); m != nil {
			status, _ := strconv.Atoi(m[1])
			return &statusError{path, status, out}
		}
		if i := strings.Index(out, "Error performing request: "); i >= 0 {
			line, _, _ := strings.Cut(out[i:], "\n")
			return fmt.Errorf("%s: %s", path, line)
		}
		return fmt.Errorf("%s: %w", path, connector.WithoutOutput(err))
	}
	if err := json.Unmarshal([]byte(out), v); err != nil {
		return fmt.Errorf("%s: the answer of the agent cannot be read", path)
	}
	return nil
}

// asker is an api for the packages that read an object of the cluster by themselves.
type asker struct{ *api }

// API implements gitops.APIClient for a GET.
func (a asker) API(_ context.Context, method, path string, _ []byte) (int, string, error) {
	if method != http.MethodGet {
		return 0, "", errors.New("an import changes nothing in the cluster")
	}
	var body json.RawMessage
	err := a.get(path, &body)
	if e, ok := errors.AsType[*statusError](err); ok {
		return e.status, e.out, nil
	}
	return http.StatusOK, string(body), err
}

func (a *api) call(path string) (string, error) {
	var cmd strings.Builder
	if a.windows {
		for _, v := range a.env {
			cmd.WriteString("$env:" + v[0] + " = " + connector.PSQuote(v[1]) + "; ")
		}
		if a.dir != "" {
			cmd.WriteString("$env:NORCA_TOKEN = (Get-Content -Raw -LiteralPath " + connector.PSQuote(a.dir+`\token`) + ").Trim(); ")
		}
		cmd.WriteString("& " + connector.PSQuote(a.program) + " 'operator' 'api' '-X' 'GET' " + connector.PSQuote(path))
		return connector.Query(a.conn, cmd.String())
	}
	if a.dir != "" {
		cmd.WriteString("set -a; . " + connector.ShellQuote(a.dir+"/token") + "; set +a; ")
	}
	for _, v := range a.env {
		cmd.WriteString(v[0] + "=" + connector.ShellQuote(v[1]) + " ")
	}
	cmd.WriteString(connector.ShellQuote(a.program) + " 'operator' 'api' '-X' 'GET' " + connector.ShellQuote(path) + " 2>&1 </dev/null")
	return connector.QueryStdout(a.conn, cmd.String())
}
