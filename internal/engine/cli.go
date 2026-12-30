// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// remoteCLI runs the norca CLI on a node against its local agent, with the
// TLS settings of the node and an optional ACL token. The token and the
// request body are written to private files instead of the command line, so
// that they do not show up in the process list.
type remoteCLI struct {
	conn     connector.Connector
	plan     *config.DeploymentPlan
	node     *config.NodeConfig
	paths    *storage.ResolvedPaths
	isMaster bool
	token    string
	// agent is what the agent of a client uses that somebody joined by hand, nil for a node.
	agent *joinedAgent
	// secured: the directory of the token on a Windows node has its rights.
	secured bool
	// answered is when the agent gave its last answer to api, by its clock. It is zero if the answer
	// did not have the time.
	answered time.Time
}

const cliStateDir = "/var/lib/norca-deployer"

// callName is the part of the names of the private files that is new for each
// call, so that two runs on one node, a plan beside an apply, do not take or
// remove the files of each other.
func callName() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b) // it never fails: it ends the program instead
	return hex.EncodeToString(b)
}

func (c *remoteCLI) isWindows() bool { return strings.ToLower(c.node.Platform) == "windows" }

func (c *remoteCLI) env() map[string]string {
	if c.agent != nil {
		return c.agent.env(c.plan)
	}
	env := map[string]string{"NORCA_REGION": c.plan.Metadata.Region}
	scheme := "http"
	if c.plan.Security.TLSEnabled {
		scheme = "https"
		cert, key := "client.pem", "client-key.pem"
		if c.isMaster {
			cert, key = "server.pem", "server-key.pem"
		}
		env["NORCA_CACERT"] = joinPath(c.paths, c.paths.TLSDir, "ca.pem")
		env["NORCA_CLIENT_CERT"] = joinPath(c.paths, c.paths.TLSDir, cert)
		env["NORCA_CLIENT_KEY"] = joinPath(c.paths, c.paths.TLSDir, key)
	}
	env["NORCA_ADDR"] = fmt.Sprintf("%s://127.0.0.1:%d", scheme, c.plan.Network.Ports.HTTP)
	return env
}

func joinPath(paths *storage.ResolvedPaths, dir, name string) string {
	if strings.EqualFold(paths.Platform, "windows") {
		return dir + `\` + name
	}
	return dir + "/" + name
}

// access is what a call of the norca program does with the cluster. The caller
// says it, as neither the command nor the HTTP method tells: GET
// /v1/client/gc removes allocations, and the plan of a job is a PUT.
type access int

const (
	// writes changes the cluster. A preview refuses the call before anything is
	// on the node.
	writes access = iota
	// reads changes nothing, so the call runs in a preview too. Its private
	// files are on the node while it runs.
	reads
)

// run executes `norca <args>` with an optional stdin body.
func (c *remoteCLI) run(acc access, args []string, body []byte) (string, error) {
	return c.exec(acc, args, body, false)
}

// runFileArg executes `norca <args> <file>`, the file holding content (a
// private file, removed afterwards). It is for a value that must arrive
// exactly as given: on Windows a pipe to stdin appends CRLF.
func (c *remoteCLI) runFileArg(acc access, args []string, content []byte) (string, error) {
	return c.exec(acc, args, content, true)
}

// exec runs the CLI; body goes to stdin, or with bodyAsArg its file path is
// the last argument. The token is taken out of the output and the error:
// operator api -verbose prints it with the request headers, also when the
// request fails, and the connector puts the output into its error.
func (c *remoteCLI) exec(acc access, args []string, body []byte, bodyAsArg bool) (string, error) {
	what := "norca " + strings.Join(args, " ")
	if p, ok := c.conn.(*connector.PreviewConn); ok && acc != reads {
		return "", p.Refuse(what)
	}
	run, query, change := c.runUnix, connector.QueryStdout, connector.ChangeStdout
	if c.isWindows() {
		run, query, change = c.runWindows, connector.Query, connector.Change
	}
	command := func(cmd string) (string, error) {
		if acc == reads {
			return query(c.conn, cmd)
		}
		return change(c.conn, what, cmd)
	}
	out, err := run(command, args, body, bodyAsArg, c.env())
	out, err = withoutTokenHeader(out, err)
	return redactToken(c.token, out, err)
}

// redactedToken stands for the token in output and errors.
const redactedToken = "<redacted>"

// redactToken replaces the token in out and in the text of err.
func redactToken(token, out string, err error) (string, error) {
	if token == "" {
		return out, err
	}
	if err != nil {
		if msg := withoutValue(err.Error(), token); msg != err.Error() {
			err = &redactedError{msg: msg, err: err}
		}
	}
	return withoutValue(out, token), err
}

// redactedError is an error whose text had the token taken out; it still
// unwraps to the error it replaces.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// removeOldCLIFiles removes the private files of calls that were cut off, with
// the fixed names of older versions too. Those of a call that runs are younger.
// The temporary name of a copy begins with the name of the file, for a
// LocalConnector with a dot in front of it. A copy with sudo has its temporary
// file in a directory where others have files too, so only its own name counts
// there.
const removeOldCLIFiles = "find " + cliStateDir + `/ -maxdepth 1 -type f \( -name 'cli.*' -o -name 'cli-*' -o -name '.cli.*' -o -name '.cli-*' \)` +
	removeWhenOld + "; find " + connector.CopyTempDir + "/ -maxdepth 1 -type f -name '" + connector.CopyTempPrefix + "*'" + removeWhenOld

const removeWhenOld = ` -mmin +60 -exec rm -f {} \; 2>/dev/null`

// files is the connection for the private files of a call. A call that reads
// needs them on the node in a preview too, and one that writes does not come
// here in a preview.
func (c *remoteCLI) files() connector.Connector { return connector.BelowPreview(c.conn) }

// onNode says whether a file or a directory that a call needs is on the node now,
// whatever a preview would make before.
func (c *remoteCLI) onNode(path string) (bool, error) { return c.files().FileExists(path) }

// closeDir runs closing, which makes the directory of the private files one that
// only the administrator can open. A preview changes neither: it looks whether
// that is so on the node, and otherwise the call is not possible. The state of
// the node counts, and not what the run would make of it before.
func (c *remoteCLI) closeDir(args []string, dir string, closing func(connector.Connector) error) error {
	p, ok := c.conn.(*connector.PreviewConn)
	if !ok {
		return closing(c.conn)
	}
	now := connector.Preview(c.files())
	if err := closing(now); err != nil {
		return err
	}
	if len(now.Changes()) == 0 {
		return nil
	}
	return &unsafeDirError{dir, p.Refuse("norca " + strings.Join(args, " "))}
}

// unsafeDirError says that a preview has no safe place on the node for the private
// files of a call.
type unsafeDirError struct {
	dir string
	err error
}

func (e *unsafeDirError) Error() string {
	return fmt.Sprintf("%s is not on the node, or others can open it, and only an apply makes it safe for the private files of a call: %v", e.dir, e.err)
}

func (e *unsafeDirError) Unwrap() error { return e.err }

func (c *remoteCLI) runUnix(command func(string) (string, error), args []string, body []byte, bodyAsArg bool, env map[string]string) (out string, err error) {
	name := cliStateDir + "/cli-" + callName()
	envFile, bodyFile := name+".env", name+".body"
	cleanup := "rm -f " + connector.ShellQuote(envFile)
	if body != nil {
		cleanup += " " + connector.ShellQuote(bodyFile)
	}
	if c.token != "" {
		env["NORCA_TOKEN"] = c.token
	}
	var sb strings.Builder
	for _, k := range sortedKeys(env) {
		sb.WriteString(k + "=" + connector.ShellQuote(env[k]) + "\n")
	}
	if err := c.closeDir(args, cliStateDir, func(conn connector.Connector) error { return conn.MkdirAll(cliStateDir, 0700) }); err != nil {
		return "", err
	}
	defer func() { c.removeAfter(err, cleanup) }()
	if err := c.files().CopyFile(bytes.NewReader([]byte(sb.String())), envFile, 0600); err != nil {
		return "", err
	}
	// The CLI writes the verbose lines of operator api (the HTTP status)
	// to standard error: they are joined to its standard output, and only
	// that is read, so that what sudo or the login writes to standard
	// error ("sudo: unable to resolve host x") is no part of the answer.
	var cmd strings.Builder
	cmd.WriteString("set -a; . " + connector.ShellQuote(envFile) + "; set +a; " +
		connector.ShellQuote(c.paths.BinDir+"/norca"))
	for _, a := range args {
		cmd.WriteString(" " + connector.ShellQuote(a))
	}
	if body != nil {
		if err := c.files().CopyFile(bytes.NewReader(body), bodyFile, 0600); err != nil {
			return "", err
		}
		if bodyAsArg {
			cmd.WriteString(" " + connector.ShellQuote(bodyFile))
		} else {
			cmd.WriteString(" < " + connector.ShellQuote(bodyFile))
		}
	}
	return command(cmd.String() + " 2>&1; rc=$?; " + cleanup + "; " + removeOldCLIFiles + "; exit $rc")
}

// removeAfter runs the command that removes the private files of a call that
// ended with err. The command of the call removes them itself, but after an
// error nobody knows whether it ran. This goes on for a short time after an
// abort too. A failure, as of a closed connection, is no news beside err, and a
// later call removes what is left.
func (c *remoteCLI) removeAfter(err error, cleanup string) {
	if err != nil {
		_ = connector.CleanupNode(c.conn, cleanup)
	}
}

func (c *remoteCLI) runWindows(command func(string) (string, error), args []string, body []byte, bodyAsArg bool, env map[string]string) (out string, err error) {
	stateDir := c.paths.DataDir + `\deployer`
	name := stateDir + `\cli-` + callName()
	tokenFile, bodyFile := name+".token", name+".body"
	var files []string // with the token or the body, deleted at the end
	if c.token != "" {
		files = append(files, tokenFile)
	}
	if body != nil {
		files = append(files, bodyFile)
	}
	var cleanup string
	if len(files) > 0 {
		quoted := make([]string, 0, len(files))
		for _, f := range files {
			quoted = append(quoted, connector.PSQuote(f))
		}
		cleanup = "Remove-Item -Force -ErrorAction SilentlyContinue " + strings.Join(quoted, ", ")
	}
	if !c.secured {
		// SFTP cannot give a directory of Windows its rights.
		if err := c.closeDir(args, stateDir, func(conn connector.Connector) error { return windowsdir.Secure(conn, "", stateDir) }); err != nil {
			return "", err
		}
		c.secured = true
	}

	var sb strings.Builder
	for _, k := range sortedKeys(env) {
		sb.WriteString("$env:" + k + " = " + connector.PSQuote(env[k]) + "; ")
	}
	if cleanup != "" {
		defer func() { c.removeAfter(err, cleanup) }()
	}
	if c.token != "" {
		if err := c.files().CopyFile(strings.NewReader(c.token), tokenFile, 0600); err != nil {
			return "", err
		}
		sb.WriteString("$env:NORCA_TOKEN = (Get-Content -Raw " + connector.PSQuote(tokenFile) + ").Trim(); ")
	}
	call := "& " + connector.PSQuote(c.paths.BinDir+`\norca.exe`)
	for _, a := range args {
		call += " " + connector.PSQuote(a)
	}
	if body != nil {
		if err := c.files().CopyFile(bytes.NewReader(body), bodyFile, 0600); err != nil {
			return "", err
		}
		if bodyAsArg {
			call += " " + connector.PSQuote(bodyFile)
		} else {
			// Windows PowerShell 5.1 reads a file without a BOM as ANSI
			// and writes a pipe to a native program as ASCII: "é" would
			// reach the CLI as "?". The file is read as UTF-8 and the pipe
			// written as UTF-8 without a BOM.
			sb.WriteString("$OutputEncoding = New-Object System.Text.UTF8Encoding $false; ")
			call = "Get-Content -Raw -Encoding UTF8 " + connector.PSQuote(bodyFile) + " | " + call
		}
	}
	sb.WriteString("try { ")
	if len(files) > 0 {
		// Files that a cut run leaves here are tested by the next one, which
		// may have another login.
		sb.WriteString(windowsdir.OwnCommand(files...) + "\n")
	}
	sb.WriteString(call + " } finally { ")
	if cleanup != "" {
		sb.WriteString(cleanup + "; ")
	}
	// As removeOldCLIFiles. A command line of Windows has little room: -ea 0 is
	// -ErrorAction SilentlyContinue, and ? is Where-Object.
	sb.WriteString("Get-ChildItem -File -Force -ea 0 -LiteralPath " + connector.PSQuote(stateDir) +
		" | ? { $_.Name -match '^\\.?cli[.-]' -and $_.LastWriteTime -lt (Get-Date).AddHours(-1) } | Remove-Item -Force -ea 0 }")
	return command(sb.String())
}

var httpStatusRe = regexp.MustCompile(`(?m)^< HTTP/[0-9.]+ ([0-9]{3})`)

// httpDateRe finds the time of an answer, which every HTTP server sends.
var httpDateRe = regexp.MustCompile(`(?mi)^< Date: ([^\r\n]+)`)

// api calls the HTTP API through `norca operator api -verbose` and returns
// the status code and the body. The status is read from the verbose output:
// operator api exits 1 for a status of 400 or above as it does for a request
// that failed, and the callers decide by the status (a 404 or a 409 may be an
// expected answer). A status below 400 with an error is an answer that was
// cut, so it stays an error.
func (c *remoteCLI) api(acc access, method, path string, body []byte) (int, string, error) {
	args := []string{"operator", "api", "-verbose", "-X", method, path}
	out, err := c.run(acc, args, body)
	c.answered = time.Time{}
	if m := httpDateRe.FindStringSubmatch(out); m != nil {
		c.answered, _ = http.ParseTime(m[1])
	}
	status := 0
	if m := httpStatusRe.FindStringSubmatch(out); m != nil {
		status, _ = strconv.Atoi(m[1])
	}
	if err != nil && status < 400 {
		return 0, out, err
	}
	if status == 0 {
		return 0, out, fmt.Errorf("no HTTP status in the response of %s %s: %s", method, path, strings.TrimSpace(out))
	}
	return status, strings.TrimSpace(answerBody(out)), nil
}

// answerBody is the output of operator api without the lines of -verbose.
func answerBody(out string) string {
	var bodyLines []string
	for line := range strings.SplitSeq(out, "\n") {
		if strings.HasPrefix(line, "> ") || strings.HasPrefix(line, "< ") || strings.HasPrefix(line, "* ") ||
			line == ">" || line == "<" {
			continue
		}
		bodyLines = append(bodyLines, line)
	}
	return strings.Join(bodyLines, "\n")
}

// apiError is the error of a call of api that failed (err), or that was
// answered with a status the caller does not accept: then there is no error
// to wrap, and the message names the status and the body of the answer.
func apiError(what string, status int, out string, err error) error {
	out = strings.TrimSpace(out)
	if err == nil {
		return fmt.Errorf("%s: HTTP %d: %s", what, status, out)
	}
	if out == "" || strings.Contains(err.Error(), out) {
		return fmt.Errorf("%s: %w", what, err)
	}
	return fmt.Errorf("%s: %w: %s", what, err, out)
}

// seesNoLeader is why a server that answers is not healthy when it sees no leader.
const seesNoLeader = "no leader elected yet"

// saysNoLeader says whether an answer with an error is that of a server that sees no leader: a server
// of Norca waits some seconds for one, and then answers so to each question that needs it.
func saysNoLeader(body string) bool { return strings.Contains(body, "No cluster leader") }

// healthy reports whether the local agent answers /v1/agent/health for its
// role. Servers must also see a leader and the expected number of peers.
func (c *remoteCLI) healthy(expectPeers int) (bool, string) {
	kind := "client"
	if c.isMaster {
		kind = "server"
	}
	status, body, err := c.api(reads, "GET", "/v1/agent/health?type="+kind, nil)
	if err != nil {
		return false, err.Error()
	}
	if saysNoLeader(body) {
		return false, seesNoLeader
	}
	var health map[string]struct {
		Ok      bool   `json:"ok"`
		Message string `json:"message"`
	}
	if status != 200 || json.Unmarshal([]byte(body), &health) != nil || !health[kind].Ok {
		return false, fmt.Sprintf("agent health %d: %s", status, body)
	}
	if !c.isMaster {
		return true, ""
	}

	status, body, err = c.api(reads, "GET", "/v1/status/leader", nil)
	if err == nil && saysNoLeader(body) {
		return false, seesNoLeader
	}
	if err != nil || status != 200 {
		return false, fmt.Sprintf("leader %d: %s", status, body)
	}
	var leader string
	if json.Unmarshal([]byte(body), &leader) != nil || leader == "" {
		return false, seesNoLeader
	}
	peers, err := c.peers()
	if err != nil {
		return false, err.Error()
	}
	if len(peers) < expectPeers {
		return false, fmt.Sprintf("%d of %d raft peers", len(peers), expectPeers)
	}
	return true, ""
}

// peers are the addresses in the Raft configuration, with those of servers without a vote. No token
// is needed for them.
func (c *remoteCLI) peers() (addrs []string, err error) {
	status, body, err := c.api(reads, "GET", "/v1/status/peers", nil)
	if err != nil || status != 200 {
		return nil, fmt.Errorf("peers %d: %s", status, body)
	}
	if err := json.Unmarshal([]byte(body), &addrs); err != nil {
		return nil, fmt.Errorf("peers: %w", err)
	}
	return addrs, nil
}
