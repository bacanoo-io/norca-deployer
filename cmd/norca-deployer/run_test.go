// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

const exampleSingleNode = "../../examples/nodes/single-node.yaml"

// execute runs the command line and returns the exit code and what went to
// stdout and stderr.
func execute(t *testing.T, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code = run(args, &out, &errOut)
	// The flags are variables of the package. A new command sets them back to their defaults, so that a
	// test that runs later does not read the ones of this command line.
	newRootCmd()
	return code, out.String(), errOut.String()
}

func TestExitCodes(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.yaml")
	tests := []struct {
		name     string
		args     []string
		code     int
		inStderr string
	}{
		{"success", []string{"validate", "-c", exampleSingleNode}, exitOK, ""},
		{"a failing command", []string{"validate", "-c", missing}, exitError, "[ERROR] invalid configuration"},
		{"unknown command", []string{"frobnicate"}, exitUsage, "unknown command"},
		{"unknown flag", []string{"validate", "--no-such-flag"}, exitUsage, "unknown flag"},
		{"missing argument", []string{"secret", "encrypt"}, exitUsage, "accepts 1 arg"},
		{"missing required flag", []string{"pki", "issue-intermediate"}, exitUsage, "required flag"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, _, stderr := execute(t, tt.args...)
			if code != tt.code {
				t.Fatalf("exit code = %d, want %d (stderr: %q)", code, tt.code, stderr)
			}
			if !strings.Contains(stderr, tt.inStderr) {
				t.Fatalf("stderr = %q, want it to contain %q", stderr, tt.inStderr)
			}
		})
	}
}

// A stray argument is a wrong command line: apply prod.yaml (the -c
// forgotten) must not apply the default plan, and an unknown command of a
// group must not print the help and exit 0.
func TestStrayArgumentsAreUsageErrors(t *testing.T) {
	example, err := filepath.Abs(exampleSingleNode)
	if err != nil {
		t.Fatal(err)
	}
	// A command that ignored its argument would run here, where it can
	// write nothing that stays.
	t.Chdir(t.TempDir())

	tests := []struct {
		name     string
		args     []string
		inStderr string
	}{
		{"apply with the plan as argument", []string{"apply", "prod.yaml"}, `unknown command "prod.yaml"`},
		{"plan with an argument", []string{"plan", "prod.yaml"}, `unknown command "prod.yaml"`},
		{"validate with a stray argument", []string{"validate", "-c", example, "stray"}, `unknown command "stray"`},
		{"init with an argument", []string{"init", "x"}, `unknown command "x"`},
		{"secret create-key with an argument", []string{"secret", "create-key", "x"}, `unknown command "x"`},
		{"pki issue-node-ca with an argument", []string{"pki", "issue-node-ca", "x"}, `unknown command "x"`},
		{"gitops status with an argument", []string{"gitops", "status", "x"}, `unknown command "x"`},
		{"gitops logs with two arguments", []string{"gitops", "logs", "a", "b"}, "accepts at most 1 arg"},
		{"unknown command of secret", []string{"secret", "bogus"}, `unknown command "bogus" for "norca-deployer secret"`},
		{"unknown command of pki", []string{"pki", "bogus"}, `unknown command "bogus" for "norca-deployer pki"`},
		{"unknown command of gitops", []string{"gitops", "bogus"}, `unknown command "bogus" for "norca-deployer gitops"`},
		{"unknown command of node-scaling", []string{"node-scaling", "bogus"}, `unknown command "bogus" for "norca-deployer node-scaling"`},
		{"unknown command of workbook", []string{"workbook", "bogus"}, `unknown command "bogus" for "norca-deployer workbook"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			code, _, stderr := execute(t, tt.args...)
			if code != exitUsage {
				t.Fatalf("exit code = %d, want %d (stderr: %q)", code, exitUsage, stderr)
			}
			if !strings.Contains(stderr, tt.inStderr) {
				t.Fatalf("stderr = %q, want it to contain %q", stderr, tt.inStderr)
			}
		})
	}
}

// A command group without arguments still prints its help.
func TestCommandGroupWithoutArgumentsPrintsHelp(t *testing.T) {
	t.Chdir(t.TempDir())
	for _, group := range []string{"secret", "pki", "gitops", "node-scaling", "workbook"} {
		t.Run(group, func(t *testing.T) {
			code, stdout, stderr := execute(t, group)
			if code != exitOK || !strings.Contains(stdout, "Available Commands") {
				t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
			}
		})
	}
}

// Every command but the root checks its arguments: without Args cobra
// passes any argument through to a command that ignores it.
func TestEveryCommandChecksItsArguments(t *testing.T) {
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c.HasParent() && c.Args == nil && c.Name() != "help" && c.Name() != "completion" {
			t.Errorf("%s has no Args", c.CommandPath())
		}
		for _, sub := range c.Commands() {
			walk(sub)
		}
	}
	walk(newRootCmd())
}

// secret encrypt prints the value in double quotes: unquoted, YAML reads
// !enc:... as a tag with an empty value.
func TestSecretEncryptPrintsAQuotedValue(t *testing.T) {
	key := strings.Repeat("ab", 32)
	code, stdout, stderr := execute(t, "secret", "encrypt", "--secret-key", key, "pw")
	if code != exitOK {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "\n\"!enc:v1:aes-gcm:") || !strings.HasSuffix(stdout, "\"\n") {
		t.Fatalf("stdout = %q, want the value in double quotes", stdout)
	}
}

// Diagnostics belong to stderr: stdout carries the output of the command only,
// so that it can be piped.
func TestErrorsGoToStderrNotStdout(t *testing.T) {
	code, stdout, stderr := execute(t, "validate", "-c", filepath.Join(t.TempDir(), "missing.yaml"))
	if code != exitError {
		t.Fatalf("exit code = %d", code)
	}
	if stdout != "" {
		t.Fatalf("stdout = %q, want it empty", stdout)
	}
	if !strings.HasPrefix(stderr, "[ERROR] ") {
		t.Fatalf("stderr = %q", stderr)
	}
}

func TestValidatePrintsToStdout(t *testing.T) {
	code, stdout, stderr := execute(t, "validate", "-c", exampleSingleNode)
	if code != exitOK || !onlyWarnings(stderr) {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(stdout, "[OK] Configuration is valid!") {
		t.Fatalf("stdout = %q", stdout)
	}
}

// onlyWarnings reports whether every line of stderr is a warning.
func onlyWarnings(stderr string) bool {
	for line := range strings.SplitSeq(strings.TrimSuffix(stderr, "\n"), "\n") {
		if line != "" && !strings.HasPrefix(line, "[WARN] ") {
			return false
		}
	}
	return true
}

// apkOnlyPlan installs a package of apk on every node: it works only if
// every Linux node uses apk.
const apkOnlyPlan = `metadata: {name: prod, region: eu}
release: {version: v0.3.0}
host_packages:
  apk:
    install:
      - {name: jq}
inventory:
  masters:
    - {host: 10.0.0.1}
`

// validate warns of what only the facts of the nodes decide (a block of
// host_packages every node takes, while another package manager has none),
// and the plan stays valid: on stderr with the text output, in the
// document with JSON.
func TestValidateWarns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.yaml")
	if err := os.WriteFile(path, []byte(apkOnlyPlan), 0o600); err != nil {
		t.Fatal(err)
	}
	const warning = "host_packages: every Linux node of the inventory takes packages or repositories of host_packages.apk, " +
		"and the plan has no block for apt or dnf: it works only if every Linux node uses apk. " +
		"apply checks this against the package manager it finds on each node, before it changes anything"
	code, stdout, stderr := execute(t, "validate", "-c", path)
	if code != exitOK || !strings.Contains(stdout, "[OK] Configuration is valid!") || stderr != "[WARN] "+warning+"\n" {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	code, stdout, stderr = execute(t, "validate", "-c", path, "-o", "json")
	var res struct {
		Valid    bool     `json:"valid"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
	}
	if code != exitOK || stderr != "" || !res.Valid || len(res.Warnings) != 1 || res.Warnings[0] != warning {
		t.Fatalf("code=%d stderr=%q result=%+v", code, stderr, res)
	}
}

// validate takes a GitOps binding without a verify block that applies:
// whether the servers evaluate stacks in a process of their own is asked
// when it runs, so validate names the rule as a warning (Rigger 4.6d-4).
func TestValidateWarnsOfAnUnsignedBinding(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.yaml")
	plan := "inventory:\n  masters:\n    - {host: 10.0.0.1}\nrigger:\n  gitops:\n    enabled: true\n    bindings:\n" +
		"      - name: web\n        forgejo:\n          url: https://git.example/acme/web.git\n"
	if err := os.WriteFile(path, []byte(plan), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := execute(t, "validate", "-c", path)
	want := "[WARN] gitops binding web: mode apply needs a verify block with public_keys unless the servers evaluate stacks in a process of their own " +
		"(GET /v1/rigger/info reports the evaluation mode \"process\"), checked when the binding runs\n"
	if code != exitOK || !strings.Contains(stdout, "[OK] Configuration is valid!") || stderr != want {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
}

func TestPlanPrintsToStdout(t *testing.T) {
	code, stdout, stderr := execute(t, "plan", "--offline", "-c", exampleSingleNode)
	if code != exitOK {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	for _, want := range []string{"=== Norca Deployment Plan (Dry-Run) ===", "Firewall:", "Master Nodes"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout lacks %q", want)
		}
	}
}

func TestVersion(t *testing.T) {
	// Set by the linker (make build): it wins over the build information.
	old := version
	t.Cleanup(func() { version = old })
	version = "v9.9.9-test"

	code, stdout, _ := execute(t, "version")
	if code != exitOK || !strings.Contains(stdout, "Norca Deployer v9.9.9-test ") {
		t.Fatalf("code=%d stdout=%q", code, stdout)
	}
	if code, _, stderr := execute(t, "version", "extra"); code != exitUsage {
		t.Fatalf("version with an argument: code=%d stderr=%q", code, stderr)
	}
}

// Without -ldflags the version is never empty: it comes from the build
// information of the binary.
func TestBuildVersionWithoutTheLinker(t *testing.T) {
	old := version
	t.Cleanup(func() { version = old })
	version = ""
	if v := buildVersion(); v == "" {
		t.Fatal("empty version")
	}
}

func TestInitRefusesToOverwrite(t *testing.T) {
	target := filepath.Join(t.TempDir(), "plan.yaml")
	if code, _, stderr := execute(t, "init", "-c", target); code != exitOK {
		t.Fatalf("first init: code=%d stderr=%q", code, stderr)
	}
	code, _, stderr := execute(t, "init", "-c", target)
	if code != exitError || !strings.Contains(stderr, "already exists") {
		t.Fatalf("second init: code=%d stderr=%q", code, stderr)
	}
	if code, _, stderr := execute(t, "init", "-c", target, "--force"); code != exitOK {
		t.Fatalf("init --force: code=%d stderr=%q", code, stderr)
	}
}

// The usage text is for --help and for a wrong command line, not for every
// failure of a command that ran.
func TestAFailingCommandDoesNotPrintTheUsage(t *testing.T) {
	_, stdout, stderr := execute(t, "validate", "-c", filepath.Join(t.TempDir(), "missing.yaml"))
	if strings.Contains(stdout+stderr, "Usage:") {
		t.Fatalf("usage text printed:\n%s%s", stdout, stderr)
	}
}

func TestValidateJSON(t *testing.T) {
	code, stdout, stderr := execute(t, "validate", "-c", exampleSingleNode, "-o", "json")
	if code != exitOK || stderr != "" {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	var res struct {
		Valid   bool   `json:"valid"`
		Cluster string `json:"cluster"`
		Masters int    `json:"masters"`
	}
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
	}
	if !res.Valid || res.Cluster == "" || res.Masters < 1 {
		t.Fatalf("result = %+v", res)
	}
}

// An invalid plan is a JSON document on stdout too (valid: false), and the
// exit code and the stderr line are those of a failure.
func TestValidateJSONOfAnInvalidPlan(t *testing.T) {
	code, stdout, stderr := execute(t, "validate", "-c", filepath.Join(t.TempDir(), "missing.yaml"), "-o", "json")
	if code != exitError || !strings.Contains(stderr, "[ERROR] invalid configuration") {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	var res struct {
		Valid bool   `json:"valid"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
	}
	if res.Valid || res.Error == "" {
		t.Fatalf("result = %+v", res)
	}
}

func TestPlanJSON(t *testing.T) {
	code, stdout, stderr := execute(t, "plan", "--offline", "-c", exampleSingleNode, "--output", "json")
	if code != exitOK {
		t.Fatalf("code=%d stderr=%q", code, stderr)
	}
	var res struct {
		Cluster string `json:"cluster"`
		Release struct {
			Version string `json:"version"`
		} `json:"release"`
		Masters []struct {
			Hostname string `json:"hostname"`
		} `json:"masters"`
		Nodes []struct {
			Key    string `json:"key"`
			Status string `json:"status"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal([]byte(stdout), &res); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, stdout)
	}
	if res.Cluster == "" || res.Release.Version == "" || len(res.Masters) == 0 || len(res.Nodes) == 0 {
		t.Fatalf("result = %+v", res)
	}
}

func TestUnknownOutputFormatIsAUsageError(t *testing.T) {
	for _, cmd := range []string{"validate", "plan"} {
		code, stdout, stderr := execute(t, cmd, "-c", exampleSingleNode, "-o", "yaml")
		if code != exitUsage || stdout != "" || !strings.Contains(stderr, "unknown output format") {
			t.Errorf("%s: code=%d stdout=%q stderr=%q", cmd, code, stdout, stderr)
		}
	}
}
