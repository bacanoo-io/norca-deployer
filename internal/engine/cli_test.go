// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
)

// runFileArg passes the file as the last argument instead of stdin, on both
// platforms, and the file holds the value exactly (no newline).
func TestRunFileArg(t *testing.T) {
	for _, platform := range []string{"linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			r, first, _ := bootstrapRunner(t, bootstrapPlan)
			first.node.Platform = platform
			first.paths = storage.ResolveNodePaths(first.node, r.plan)
			conn := connector.NewFakeConnector()
			first.conn = conn
			if _, err := first.cli(r, "").runFileArg(writes, []string{"acl", "bootstrap"}, []byte("secret")); err != nil {
				t.Fatal(err)
			}
			cmd := conn.Commands[len(conn.Commands)-1]
			bodyFile, dir := callFile(cmd, "body"), "/var/lib/norca-deployer/"
			if platform == "windows" {
				dir = first.paths.DataDir + `\deployer\`
			}
			quoted := "'acl' 'bootstrap' '" + bodyFile + "'"
			if !strings.HasPrefix(bodyFile, dir+"cli-") || !strings.Contains(cmd, quoted) || strings.Contains(cmd, "Get-Content -Raw '"+bodyFile+"' |") || strings.Contains(cmd, "< ") {
				t.Fatalf("command does not pass the file as an argument:\n%s", cmd)
			}
			if got := string(conn.Files[bodyFile]); got != "secret" {
				t.Fatalf("file %q holds %q", bodyFile, got)
			}
		})
	}
}

// The message of a failed API call names the status and the body when the
// call was answered, and the error when it was not; it never formats a nil
// error.
func TestAPIError(t *testing.T) {
	failed := errors.New("ssh: connection lost")
	tests := []struct {
		name     string
		status   int
		out      string
		err      error
		expected string
	}{
		{
			name:     "answered with a status that is not accepted",
			status:   503,
			out:      "No cluster leader\n",
			expected: `node pool gpu: HTTP 503: No cluster leader`,
		},
		{
			name:     "the call failed",
			err:      failed,
			expected: `node pool gpu: ssh: connection lost`,
		},
		{
			name:     "the call failed with output",
			out:      "norca: command not found",
			err:      failed,
			expected: `node pool gpu: ssh: connection lost: norca: command not found`,
		},
		{
			name:     "the error holds the output already",
			out:      "connection lost",
			err:      failed,
			expected: `node pool gpu: ssh: connection lost`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := apiError("node pool gpu", tt.status, tt.out, tt.err)
			if got.Error() != tt.expected {
				t.Errorf("apiError() = %q, expected %q", got.Error(), tt.expected)
			}
			if tt.err != nil && !errors.Is(got, tt.err) {
				t.Errorf("apiError() does not wrap %v", tt.err)
			}
		})
	}
}

// The verbose output of operator api prints the request headers, the token
// among them, also when the request fails; the connector puts that output
// into its error too. Neither the output nor the error of a call holds the
// token.
func TestCLIRedactsTheToken(t *testing.T) {
	const token = "8f2c1a6e-5d4b-4c3a-9e1f-0a7b6c5d4e3f"
	verbose := "> GET /v1/agent/health HTTP/1.1\n> X-Nomad-Token: " + token + "\n" +
		"Error: dial tcp 127.0.0.1:4646: connect: connection refused\n"
	for _, platform := range []string{"linux", "windows"} {
		t.Run(platform, func(t *testing.T) {
			r, first, _ := bootstrapRunner(t, bootstrapPlan)
			first.node.Platform = platform
			first.paths = storage.ResolveNodePaths(first.node, r.plan)
			conn := connector.NewFakeConnector()
			conn.Handler = func(string) (string, error, bool) {
				return verbose, errors.New("command failed: exit status 1: " + verbose), true
			}
			first.conn = conn
			_, out, err := first.cli(r, token).api(reads, "GET", "/v1/agent/health", nil)
			if err == nil {
				t.Fatal("expected an error")
			}
			if strings.Contains(out, token) || strings.Contains(err.Error(), token) {
				t.Fatalf("the token is in the result:\nout: %s\nerr: %v", out, err)
			}
			if !strings.Contains(err.Error(), "connection refused") {
				t.Fatalf("the error lost the cause: %v", err)
			}
		})
	}
}

// operator api exits 1 for an error status, as it does for a request that
// failed. api returns such a status with its body and no error, and keeps the
// error of a request without an answer and of an answer that was cut.
func TestAPIErrorStatus(t *testing.T) {
	const head = "> GET http://127.0.0.1:4646/v1/namespace/x\n* Sending request and receiving response...\n"
	failed := errors.New("remote command failed: exit status 1")
	tests := []struct {
		name       string
		out        string
		err        error
		wantStatus int
		wantBody   string
		wantErr    bool
	}{
		{"ok", head + "< HTTP/1.1 200 OK\n[]", nil, 200, "[]", false},
		{"not found", head + "< HTTP/1.1 404 Not Found\nNamespace not found", failed, 404, "Namespace not found", false},
		{"not found without a body", head + "< HTTP/1.1 404 Not Found\n", failed, 404, "", false},
		{"conflict", head + "< HTTP/1.1 409 Conflict\ncas error", failed, 409, "cas error", false},
		{"no answer", head + "Error performing request: connection refused", failed, 0, "", true},
		{"answer cut", head + "< HTTP/1.1 200 OK\n[{", failed, 0, "", true},
		{"no status", "nothing", nil, 0, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, first, _ := bootstrapRunner(t, bootstrapPlan)
			conn := connector.NewFakeConnector()
			conn.Handler = func(string) (string, error, bool) { return tt.out, tt.err, true }
			first.conn = conn
			status, body, err := first.cli(r, "").api(reads, "GET", "/v1/namespace/x", nil)
			if status != tt.wantStatus || (err != nil) != tt.wantErr {
				t.Fatalf("api() = %d, %v; want %d, error %t", status, err, tt.wantStatus, tt.wantErr)
			}
			if !tt.wantErr && body != tt.wantBody {
				t.Fatalf("body %q, want %q", body, tt.wantBody)
			}
		})
	}
}

// A body given on standard input on a Windows node keeps its non-ASCII
// characters: Windows PowerShell 5.1 reads a file without a BOM as ANSI and
// writes a pipe to a native program as ASCII, so "é" arrived as "?"
// (doc/errors.md 1.7). The file is read as UTF-8 and the pipe written as
// UTF-8 without a BOM.
func TestRunWindowsBodyIsUTF8(t *testing.T) {
	r, first, _ := bootstrapRunner(t, bootstrapPlan)
	first.node.Platform = "windows"
	first.paths = storage.ResolveNodePaths(first.node, r.plan)
	conn := connector.NewFakeConnector()
	first.conn = conn
	if _, err := first.cli(r, "").run(writes, []string{"var", "put", "-in", "hcl", "-"}, []byte(`pw = "éü"`)); err != nil {
		t.Fatal(err)
	}
	cmd := conn.Commands[len(conn.Commands)-1]
	bodyFile := callFile(cmd, "body")
	for _, want := range []string{
		"$OutputEncoding = New-Object System.Text.UTF8Encoding $false",
		"Get-Content -Raw -Encoding UTF8 '" + bodyFile + "' | ",
	} {
		if !strings.Contains(cmd, want) {
			t.Fatalf("the command lacks %q:\n%s", want, cmd)
		}
	}
	if strings.Index(cmd, "$OutputEncoding") > strings.Index(cmd, "Get-Content") {
		t.Fatalf("the encoding is set after the pipe:\n%s", cmd)
	}
}

// The token and the body go into a directory of a Windows node that only the
// administrators can open. It is checked before the first file, once.
func TestRunWindowsSecuresTheDirectory(t *testing.T) {
	setup := func(t *testing.T) (*remoteCLI, *connector.FakeConnector, []string) {
		r, first, _ := bootstrapRunner(t, bootstrapPlan)
		first.node.Platform = "windows"
		first.paths = storage.ResolveNodePaths(first.node, r.plan)
		conn := connector.NewFakeConnector()
		first.conn = conn
		return first.cli(r, "s3cret"), conn, windowsdir.SecureCommands("", first.paths.DataDir+`\deployer`)
	}
	cli, conn, secure := setup(t)
	for range 2 {
		if _, err := cli.run(reads, []string{"node", "status"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(conn.Commands) != len(secure)+2 || !slices.Equal(conn.Commands[:len(secure)], secure) {
		t.Errorf("commands %q", conn.Commands)
	}

	// The files of a call that is cut belong to the Administrators. They are
	// deleted also when that fails.
	if _, err := cli.run(writes, []string{"var", "put", "-"}, []byte("x")); err != nil {
		t.Fatal(err)
	}
	last := conn.Commands[len(conn.Commands)-1]
	_, after, ok := strings.Cut(last, "try { "+windowsdir.OwnCommand(callFile(last, "token"), callFile(last, "body"))+"\n")
	if !ok || !strings.HasPrefix(after, "Get-Content -Raw -Encoding UTF8 '"+callFile(last, "body")+"' | & '") || !strings.Contains(after, "} finally { Remove-Item") {
		t.Errorf("command %q", conn.Commands[len(conn.Commands)-1])
	}

	cli, conn, _ = setup(t)
	conn.Handler = func(string) (string, error, bool) {
		return "error the directory belongs to a user\r\n", errors.New("exit status 1"), true
	}
	if _, err := cli.run(reads, []string{"node", "status"}, nil); err == nil || !strings.Contains(err.Error(), "belongs to a user") {
		t.Errorf("err %v", err)
	}
	if len(conn.Files) != 0 || len(conn.Commands) != 1 {
		t.Errorf("files %v, commands %q", conn.Files, conn.Commands)
	}
}

// callFileRe finds the private files of a call in its command.
var callFileRe = regexp.MustCompile(`'([^']*[/\\]cli-[0-9a-f]{16}\.(env|body|token))'`)

// callFile is the private file of a call with the extension, as its command
// names it, "" without one.
func callFile(cmd, ext string) string {
	for _, m := range callFileRe.FindAllStringSubmatch(cmd, -1) {
		if m[2] == ext {
			return m[1]
		}
	}
	return ""
}

// cliNode is a node that removes the files that a command removes by name.
type cliNode struct {
	*connector.FakeConnector
	// onCall is called with the command of a call, before its files go. An
	// error of it is the answer, and the files stay: the node refused the
	// command.
	onCall func(cmd string) error
	// failCopy is the extension of the file whose copy breaks off.
	failCopy string
	// aborted: the context of the connection is done, so that it runs no
	// command but a CleanupNode.
	aborted bool
	// rights is the answer of a Windows node about the directory of the files.
	rights string
}

func (n *cliNode) ExecuteCommand(cmd string) (string, error) {
	n.Commands = append(n.Commands, cmd)
	if strings.Contains(cmd, "\nsecure_dir ") {
		return n.rights, nil
	}
	if n.onCall != nil && (strings.Contains(cmd, "/norca'") || strings.Contains(cmd, `\norca.exe'`)) {
		if err := n.onCall(cmd); err != nil {
			return "", err
		}
	}
	if n.aborted {
		return "", context.Canceled
	}
	n.remove(cmd)
	return "", nil
}

func (n *cliNode) CleanupNode(cmd string) error {
	n.remove(cmd)
	return nil
}

// remove removes the files that the command removes by name.
func (n *cliNode) remove(cmd string) {
	for _, remove := range []string{"rm -f ", "Remove-Item -Force -ErrorAction SilentlyContinue "} {
		if _, files, ok := strings.Cut(cmd, remove); ok {
			for _, m := range callFileRe.FindAllStringSubmatch(files, -1) {
				delete(n.Files, m[1])
			}
		}
	}
}

func (n *cliNode) ExecuteStdout(cmd string) (string, error) { return n.ExecuteCommand(cmd) }

func (n *cliNode) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	err := n.FakeConnector.CopyFile(src, dest, mode)
	if n.failCopy != "" && strings.HasSuffix(dest, "."+n.failCopy) {
		return errors.New("the copy broke off")
	}
	return err
}

// cliPlatforms runs a test with a call on a node of each platform. secret is
// the extension of the file with the token.
func cliPlatforms(t *testing.T, test func(t *testing.T, node *cliNode, cli func(token string) *remoteCLI, secret string)) {
	for platform, secret := range map[string]string{"linux": "env", "windows": "token"} {
		t.Run(platform, func(t *testing.T) {
			r, first, _ := bootstrapRunner(t, bootstrapPlan)
			first.node.Platform = platform
			first.paths = storage.ResolveNodePaths(first.node, r.plan)
			node := &cliNode{FakeConnector: connector.NewFakeConnector()}
			first.conn = node
			test(t, node, func(token string) *remoteCLI { return first.cli(r, token) }, secret)
		})
	}
}

// Two runs of the deployer on one node: the second call starts and ends while
// the first one is about to read its files. Each command reads its own token
// and its own body, and nothing stays on the node.
func TestRemoteCLI_TwoCallsAtOnce(t *testing.T) {
	cliPlatforms(t, func(t *testing.T, node *cliNode, cli func(string) *remoteCLI, secret string) {
		read := map[string]string{}
		calls := 0
		node.onCall = func(cmd string) error {
			calls++
			name := "first"
			if calls == 2 {
				name = "second"
			} else if _, err := cli("token-second").run(writes, []string{"var", "put", "-"}, []byte("body-second")); err != nil {
				t.Error(err)
			}
			read[name] = string(node.Files[callFile(cmd, secret)]) + " " + string(node.Files[callFile(cmd, "body")])
			return nil
		}
		if _, err := cli("token-first").run(writes, []string{"var", "put", "-"}, []byte("body-first")); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"first", "second"} {
			if !strings.Contains(read[name], "token-"+name) || !strings.Contains(read[name], "body-"+name) {
				t.Errorf("the %s call read %q", name, read[name])
			}
		}
		if len(node.Files) != 0 {
			t.Errorf("files stay on the node: %q", slices.Collect(maps.Keys(node.Files)))
		}
	})
}

// The files go also when the call does not come to its end: the copy of one of
// them breaks off, or the node refuses the command. The error is the one of
// the call.
func TestRemoteCLI_RemovesFilesAfterFailedCopy(t *testing.T) {
	cliPlatforms(t, func(t *testing.T, node *cliNode, cli func(string) *remoteCLI, secret string) {
		for _, failCopy := range []string{secret, "body", ""} {
			node.failCopy, node.onCall = failCopy, nil
			want := "the copy broke off"
			if failCopy == "" {
				want = "the node refused the command"
				node.onCall = func(string) error { return errors.New(want) }
			}
			_, err := cli("t0ken").run(writes, []string{"var", "put", "-"}, []byte("x"))
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("failed copy %q: err = %v, want %q", failCopy, err, want)
			}
			if len(node.Files) != 0 {
				t.Errorf("failed copy %q: files stay on the node: %q", failCopy, slices.Collect(maps.Keys(node.Files)))
			}
		}
	})
}

// The second interrupt ends the context of the connection while the command
// runs. The files with the token go nevertheless.
func TestRemoteCLI_RemovesFilesAfterAbort(t *testing.T) {
	cliPlatforms(t, func(t *testing.T, node *cliNode, cli func(string) *remoteCLI, _ string) {
		node.onCall = func(string) error {
			node.aborted = true
			return context.Canceled
		}
		if _, err := cli("t0ken").run(writes, []string{"var", "put", "-"}, []byte("x")); !errors.Is(err, context.Canceled) {
			t.Errorf("err = %v, want the abort", err)
		}
		if len(node.Files) != 0 {
			t.Errorf("files stay on the node: %q", slices.Collect(maps.Keys(node.Files)))
		}
	})
}

// A call removes the files that a run left that was cut off, those of older
// versions too, once they are an hour old. A younger one can be of a call that
// runs. The command runs with the sh of this machine.
func TestRemoteCLI_RemovesOldFiles(t *testing.T) {
	if exec.Command("sh", "-c", "find . -maxdepth 0 -mmin +60").Run() != nil {
		t.Skip("the command is POSIX sh with find")
	}
	r, first, _ := bootstrapRunner(t, bootstrapPlan)
	dir, tmp := filepath.ToSlash(t.TempDir()), filepath.ToSlash(t.TempDir())
	conn := &shConn{FakeConnector: connector.NewFakeConnector(), dir: dir, tmp: tmp}
	first.conn = conn
	old := []string{"cli.env", "cli.body", "cli-0123456789abcdef.env", "cli-0123456789abcdef.body", "cli-0123456789abcdef.env.norca-tmp-01",
		// What a cut copy leaves on a node that is this machine.
		".cli-0123456789abcdef.env.norca-tmp-01", ".cli.env.norca-tmp-01"}
	kept := []string{"cli-fedcba9876543210.env", ".cli-fedcba9876543210.env.norca-tmp-01", "restart-pending", "client-pool.pem", ".client"}
	write := func(dir string, names ...string) {
		for _, name := range names {
			p := filepath.Join(dir, name)
			if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			age := 61 * time.Minute
			if strings.Contains(name, "fedcba") {
				age = 50 * time.Minute
			}
			if err := os.Chtimes(p, time.Time{}, time.Now().Add(-age)); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(dir, append(slices.Clone(old), kept...)...)
	// Everybody can have files in the directory for temporary ones.
	keptTmp := []string{".norca-deployer-fedcba9876543210", "cli-0123456789abcdef.env", "norca-deployer-0123456789abcdef"}
	write(tmp, append([]string{".norca-deployer-0123456789abcdef"}, keptTmp...)...)
	private := filepath.Join(tmp, "private")
	if err := os.Mkdir(private, 0o700); err != nil {
		t.Fatal(err)
	}
	write(private, ".norca-deployer-0123456789abcdef")
	keptTmp = append(keptTmp, "private")
	out, err := first.cli(r, "t0ken").run(reads, []string{"node", "status"}, nil)
	// The program is not there: the command keeps its exit code.
	if exit, ok := errors.AsType[*exec.ExitError](err); !ok || exit.ExitCode() != 127 {
		t.Errorf("err = %v (output %q), want the exit code of the call, 127", err, out)
	}
	for dir, kept := range map[string][]string{dir: kept, tmp: keptTmp, private: {".norca-deployer-0123456789abcdef"}} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		slices.Sort(kept)
		if !slices.Equal(names, kept) {
			t.Errorf("on the node are %q, want %q", names, kept)
		}
	}
}

// shConn is a node whose directory of the deployer is dir, whose directory for
// temporary files is tmp, and whose commands run with the sh of this machine.
type shConn struct {
	*connector.FakeConnector
	dir, tmp string
}

func (c *shConn) ExecuteStdout(cmd string) (string, error) {
	cmd = strings.ReplaceAll(cmd, "find /tmp/ ", "find "+c.tmp+"/ ")
	out, err := exec.Command("sh", "-c", strings.ReplaceAll(cmd, cliStateDir, c.dir)).Output()
	return string(out), err
}

func (c *shConn) ExecuteCommand(cmd string) (string, error) { return c.ExecuteStdout(cmd) }

func (c *shConn) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	data, err := io.ReadAll(src)
	if err != nil {
		return err
	}
	return os.WriteFile(strings.ReplaceAll(dest, cliStateDir, c.dir), data, mode)
}

// A Windows node removes old files too (TestLocalCLI runs the command), and the
// command has room on the command line of Windows, with a long data_dir too.
func TestRemoteCLI_RemovesOldFilesOnWindows(t *testing.T) {
	r, first, _ := bootstrapRunner(t, bootstrapPlan)
	first.node.Platform = "windows"
	first.paths = storage.ResolveNodePaths(first.node, r.plan)
	first.paths.DataDir = `D:\Program Files\Company Name\Platform\Norca\data`
	conn := connector.NewFakeConnector()
	first.conn = conn
	path := "/v1/var/nodescaler/bootstrap/region-with-a-long-name?namespace=" + strings.Repeat("n", 128)
	if _, _, err := first.cli(r, "t0ken").api(writes, "PUT", path, []byte("x")); err == nil {
		t.Fatal("no error without an HTTP status")
	}
	cmd := conn.Commands[len(conn.Commands)-1]
	_, finally, _ := strings.Cut(cmd, "} finally { ")
	for _, want := range []string{"-LiteralPath '" + first.paths.DataDir + `\deployer'`, "LastWriteTime -lt (Get-Date).AddHours(-1)", `'^\.?cli[.-]'`} {
		if !strings.Contains(finally, want) {
			t.Errorf("the end of the command lacks %q:\n%s", want, finally)
		}
	}
	if l := len(connector.PowerShellCommand(cmd)); l > windowsdir.MaxCommand {
		t.Errorf("the command has %d characters, over %d", l, windowsdir.MaxCommand)
	}
}

// A call that reads runs over a preview: its private files are really there
// while it runs, and gone after it. Nothing of it is a change of the node.
func TestRemoteCLI_ReadsOverAPreview(t *testing.T) {
	cliPlatforms(t, func(t *testing.T, node *cliNode, cli func(string) *remoteCLI, secret string) {
		c := cli("t0ken")
		p := connector.Preview(node)
		c.conn = p
		node.Dirs[cliStateDir] = 0o700
		var token, body string
		node.onCall = func(cmd string) error {
			token, body = string(node.Files[callFile(cmd, secret)]), string(node.Files[callFile(cmd, "body")])
			return nil
		}
		if _, err := c.run(reads, []string{"job", "plan", "-"}, []byte("a job")); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(token, "t0ken") || body != "a job" {
			t.Errorf("the call read %q and %q", token, body)
		}
		if len(node.Files) != 0 {
			t.Errorf("files stay on the node: %q", slices.Collect(maps.Keys(node.Files)))
		}
		node.failCopy = "body"
		if _, err := c.run(reads, []string{"job", "plan", "-"}, []byte("a job")); err == nil || len(node.Files) != 0 {
			t.Errorf("a copy that broke off: err %v, files %q", err, slices.Collect(maps.Keys(node.Files)))
		}
		if ch := p.Changes(); len(ch) != 0 {
			t.Errorf("changes %+v", ch)
		}
		if !maps.Equal(node.Dirs, map[string]os.FileMode{cliStateDir: 0o700}) {
			t.Errorf("directories %v", node.Dirs)
		}
	})
}

// A preview makes no directory for the private files and gives none its rights.
// Without a safe one the call says that it is not possible, and nothing of it is
// on the node.
func TestRemoteCLI_PreviewWithoutASafeDirectory(t *testing.T) {
	cliPlatforms(t, func(t *testing.T, node *cliNode, cli func(string) *remoteCLI, _ string) {
		for name, dirs := range map[string]map[string]os.FileMode{"missing": {}, "open to others": {cliStateDir: 0o755}} {
			before := maps.Clone(dirs)
			node.Dirs, node.Commands, node.rights = dirs, nil, "changed "+cliStateDir+"\r\n"
			p := connector.Preview(node)
			// The run would make it before the call, which helps a preview little.
			if err := p.MkdirAll(cliStateDir, 0o700); err != nil {
				t.Fatal(err)
			}
			c := cli("t0ken")
			c.conn = p
			_, err := c.run(reads, []string{"job", "plan", "-"}, []byte("a job"))
			if !errors.Is(err, connector.ErrNotCompared) || !strings.Contains(err.Error(), "or others can open it") {
				t.Errorf("%s: err %v", name, err)
			}
			if len(node.Files) != 0 || !maps.Equal(node.Dirs, before) || slices.ContainsFunc(node.Commands, func(cmd string) bool {
				return strings.Contains(cmd, "norca") && !strings.Contains(cmd, "\nsecure_dir ")
			}) {
				t.Errorf("%s: files %v, directories %v, commands %q", name, node.Files, node.Dirs, node.Commands)
			}
			ch := p.Changes()
			if last := ch[len(ch)-1]; len(ch) != 2 || last.Kind != connector.ChangeUnknown || last.What != "norca job plan -" {
				t.Errorf("%s: changes %+v", name, ch)
			}
		}
	})
}

// A call that writes does not run over a preview, and the node gets no file of
// it. The plan says that nobody knows what it does, without the token and the
// body.
func TestRemoteCLI_WritesOverAPreview(t *testing.T) {
	cliPlatforms(t, func(t *testing.T, node *cliNode, cli func(string) *remoteCLI, _ string) {
		c := cli("t0ken")
		p := connector.Preview(node)
		c.conn = p
		for name, call := range map[string]func() error{
			"run":        func() error { _, err := c.run(writes, []string{"var", "put", "-"}, []byte("b0dy")); return err },
			"runFileArg": func() error { _, err := c.runFileArg(writes, []string{"acl", "bootstrap"}, []byte("b0dy")); return err },
			"api":        func() error { _, _, err := c.api(writes, "PUT", "/v1/namespace/x", []byte("b0dy")); return err },
			"a request of a stack": func() error {
				_, _, err := remoteAPI{cli: c}.API(t.Context(), "PUT", "/v1/namespace/x", []byte("b0dy"))
				return err
			},
		} {
			err := call()
			if !errors.Is(err, connector.ErrNotCompared) || strings.Contains(err.Error(), "b0dy") {
				t.Errorf("%s: err %v", name, err)
			}
		}
		if len(node.Files) != 0 || len(node.Commands) != 0 {
			t.Errorf("files %q, commands %q", slices.Collect(maps.Keys(node.Files)), node.Commands)
		}
		for _, ch := range p.Changes() {
			if ch.Kind != connector.ChangeUnknown || !strings.HasPrefix(ch.What, "norca ") || strings.Contains(ch.What, "b0dy") || strings.Contains(ch.What, "t0ken") {
				t.Errorf("change %+v", ch)
			}
		}
	})
}

// Who makes the client of a stack names the requests that only read.
func TestRemoteAPI_ReadOfAStack(t *testing.T) {
	_, node, cli := func() (*Runner, *cliNode, *remoteCLI) {
		r, first, _ := bootstrapRunner(t, bootstrapPlan)
		node := &cliNode{FakeConnector: connector.NewFakeConnector()}
		node.Dirs[cliStateDir] = 0o700
		first.conn = connector.Preview(node)
		return r, node, first.cli(r, "")
	}()
	api := remoteAPI{cli: cli, reads: func(method, path string) bool { return method == "GET" }}
	if _, _, err := api.API(t.Context(), "GET", "/v1/namespaces", nil); errors.Is(err, connector.ErrNotCompared) || len(node.Commands) != 1 {
		t.Errorf("a read: err %v, commands %q", err, node.Commands)
	}
	if _, _, err := api.API(t.Context(), "PUT", "/v1/namespace/x", nil); !errors.Is(err, connector.ErrNotCompared) || len(node.Commands) != 1 {
		t.Errorf("a write: err %v, commands %q", err, node.Commands)
	}
}

// A server without a leader says it with an error, to the question for its health and to the one for the
// leader, which can come after an election began. Another error is not the same.
func TestHealthy_NoLeader(t *testing.T) {
	const failed = "< HTTP/1.1 500 Internal Server Error\n"
	for _, tt := range []struct{ name, health, leader, want string }{
		{"the health", failed + `{"server":{"ok":false,"message":"No cluster leader"}}`, "", seesNoLeader},
		{"the leader", answer200 + `{"server":{"ok":true}}`, failed + "No cluster leader", seesNoLeader},
		{"an empty leader", answer200 + `{"server":{"ok":true}}`, answer200 + `""`, seesNoLeader},
		{"another error", failed + "rpc error", "", "agent health 500: rpc error"},
		{"another error of the leader", answer200 + `{"server":{"ok":true}}`, failed + "rpc error", "leader 500: rpc error"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newReadCluster(t, serversPlan(1))
			answerFirst(c.hosts["10.0.0.1"], func(cmd string) (string, error, bool) {
				answer := tt.leader
				if strings.Contains(cmd, "/v1/agent/health") {
					answer = tt.health
				}
				var err error
				if strings.HasPrefix(answer, failed) {
					err = errors.New("exit status 1")
				}
				return answer, err, strings.Contains(cmd, "'operator' 'api'")
			})
			r := c.runner()
			conn, err := c.connection("10.0.0.1")
			if err != nil {
				t.Fatal(err)
			}
			node := &c.plan.Inventory.Masters[0]
			server := &target{isMaster: true, node: node, conn: conn, paths: storage.ResolveNodePaths(node, c.plan)}
			if ok, got := server.cli(r, "").healthy(0); ok || got != tt.want {
				t.Errorf("%t, %q, want %q", ok, got, tt.want)
			}
		})
	}
}
