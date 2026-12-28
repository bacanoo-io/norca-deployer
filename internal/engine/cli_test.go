// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"slices"
	"strings"
	"testing"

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
			if _, err := first.cli(r, "").runFileArg([]string{"acl", "bootstrap"}, []byte("secret")); err != nil {
				t.Fatal(err)
			}
			cmd := conn.Commands[len(conn.Commands)-1]
			bodyFile, quoted := "/var/lib/norca-deployer/cli.body", "'acl' 'bootstrap' '/var/lib/norca-deployer/cli.body'"
			if platform == "windows" {
				bodyFile = first.paths.DataDir + `\deployer\cli.body`
				quoted = "'acl' 'bootstrap' '" + bodyFile + "'"
			}
			if !strings.Contains(cmd, quoted) || strings.Contains(cmd, "Get-Content -Raw '"+bodyFile+"' |") || strings.Contains(cmd, "< ") {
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
			_, out, err := first.cli(r, token).api("GET", "/v1/agent/health", nil)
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
			status, body, err := first.cli(r, "").api("GET", "/v1/namespace/x", nil)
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
	if _, err := first.cli(r, "").run([]string{"var", "put", "-in", "hcl", "-"}, []byte(`pw = "éü"`)); err != nil {
		t.Fatal(err)
	}
	cmd := conn.Commands[len(conn.Commands)-1]
	bodyFile := first.paths.DataDir + `\deployer\cli.body`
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
		if _, err := cli.run([]string{"node", "status"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(conn.Commands) != len(secure)+2 || !slices.Equal(conn.Commands[:len(secure)], secure) {
		t.Errorf("commands %q", conn.Commands)
	}

	// The files of a call that is cut belong to the Administrators. They are
	// deleted also when that fails.
	if _, err := cli.run([]string{"var", "put", "-"}, []byte("x")); err != nil {
		t.Fatal(err)
	}
	dir := cli.paths.DataDir + `\deployer`
	_, after, ok := strings.Cut(conn.Commands[len(conn.Commands)-1], "try { "+windowsdir.OwnCommand(dir+`\cli.token`, dir+`\cli.body`)+"\n")
	if !ok || !strings.HasPrefix(after, "Get-Content -Raw -Encoding UTF8 '"+dir+`\cli.body' | & '`) || !strings.Contains(after, "} finally { Remove-Item") {
		t.Errorf("command %q", conn.Commands[len(conn.Commands)-1])
	}

	cli, conn, _ = setup(t)
	conn.Handler = func(string) (string, error, bool) {
		return "error the directory belongs to a user\r\n", errors.New("exit status 1"), true
	}
	if _, err := cli.run([]string{"node", "status"}, nil); err == nil || !strings.Contains(err.Error(), "belongs to a user") {
		t.Errorf("err %v", err)
	}
	if len(conn.Files) != 0 || len(conn.Commands) != 1 {
		t.Errorf("files %v, commands %q", conn.Files, conn.Commands)
	}
}
