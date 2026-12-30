// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/engine"
	"github.com/bacanoo-io/norca-pki"
)

// rotatePlan has nodes that do not answer.
const rotatePlan = "metadata: {name: prod, region: eu}\nrelease: {version: v0.2.0}\nsecurity: {tls_enabled: true}\n" +
	"keyring: {seal: shares}\ninventory:\n  masters:\n    - {host: 127.0.0.1, hostname: s1, connection: {ssh_port: 1}}\n" +
	"    - {host: 127.0.0.2, hostname: s2, connection: {ssh_port: 1}}\n    - {host: 127.0.0.3, hostname: s3, connection: {ssh_port: 1}}\n"

// rotateDir is a directory with a plan and the CA of an earlier apply.
func rotateDir(t *testing.T, text string) (dir, plan string) {
	t.Helper()
	dir = t.TempDir()
	t.Chdir(dir)
	t.Setenv("NORCA_DEPLOYER_SECRET_KEY", "")
	plan = filepath.Join(dir, "plan.yaml")
	writeCA(t, filepath.Join(dir, "certs", "norca-ca"), "prod")
	if err := os.WriteFile(plan, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, plan
}

// writeCA writes a CA to PREFIX.pem and PREFIX-key.pem.
func writeCA(t *testing.T, prefix, name string) *pki.CertificateAuthority {
	t.Helper()
	ca, err := pki.NewCA(name, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(prefix), 0o700); err != nil {
		t.Fatal(err)
	}
	for path, data := range map[string][]byte{prefix + ".pem": ca.CertPEM, prefix + "-key.pem": ca.KeyPEM} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return ca
}

func wantText(t *testing.T, what, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("%s has no %q:\n%s", what, w, got)
		}
	}
	if strings.Contains(got, "PRIVATE KEY") {
		t.Errorf("%s shows a key:\n%s", what, got)
	}
}

func TestPkiRotateCA(t *testing.T) {
	dir, plan := rotateDir(t, rotatePlan)
	if code, stdout, stderr := execute(t, "pki", "rotate-ca", "-c", plan, "--show"); code != exitOK || !strings.Contains(stdout, "no rotation") {
		t.Fatalf("show without one: exit %d, %q, %q", code, stdout, stderr)
	}
	code, _, stderr := execute(t, "pki", "rotate-ca", "-c", plan, "--cancel")
	if code != exitError || !strings.Contains(stderr, "no rotation") {
		t.Fatalf("cancel without one: exit %d, %q", code, stderr)
	}

	next := "prod Root CA " + time.Now().UTC().Format("2006")
	end := time.Now().AddDate(10, 0, 0).Format("2006-")
	facts := []string{`"prod Root CA"`, `"` + next + `"`, "SHA-256 fingerprint", "valid until " + end, "regions: eu", "norca-ca-next-key.pem", "ca-rotation.json"}
	code, stdout, stderr := execute(t, "pki", "rotate-ca", "-c", plan)
	if code != exitOK {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	wantText(t, "stdout", stdout, append(facts, "[OK]", "prepared", "No node knows", "backup", "UNENCRYPTED", "The next apply begins the rotation",
		"A plan in another directory that names this CA is not in this list of regions")...)

	code, stdout, _ = execute(t, "pki", "rotate-ca", "-c", plan, "--show")
	if code != exitOK {
		t.Fatalf("show: exit %d", code)
	}
	wantText(t, "show", stdout, append(facts, "prepared", time.Now().Format(time.DateOnly), "UNENCRYPTED")...)
	nextKey := filepath.Join(dir, "certs", "norca-ca-next-key.pem")
	if err := os.Rename(nextKey, nextKey+".away"); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ = execute(t, "pki", "rotate-ca", "-c", plan, "--show")
	if code != exitOK {
		t.Fatalf("show without the key: exit %d", code)
	}
	wantText(t, "show", stdout, "\n[WARN] The key of the next CA is missing ("+nextKey+")")
	if err := os.Rename(nextKey+".away", nextKey); err != nil {
		t.Fatal(err)
	}

	code, _, stderr = execute(t, "pki", "rotate-ca", "-c", plan)
	if code != exitError {
		t.Fatalf("a second one: exit %d", code)
	}
	wantText(t, "stderr", stderr, "begun already", next)

	// Nobody knows whether a node uses the next CA.
	code, _, stderr = execute(t, "pki", "rotate-ca", "-c", plan, "--cancel")
	if code != exitError {
		t.Fatalf("cancel without an answer: exit %d", code)
	}
	wantText(t, "the question", stderr, "no node of the region", "Cancel it? [y/N]", "nothing was changed")
	if _, err := os.Stat(nextKey); err != nil {
		t.Error(err)
	}
	code, stdout, stderr = execute(t, "pki", "rotate-ca", "-c", plan, "--cancel", "--yes")
	if code != exitOK || strings.Contains(stderr, "[y/N]") {
		t.Fatalf("cancel: exit %d, %q", code, stderr)
	}
	wantText(t, "cancel", stdout, engine.OldBackups, "[OK]", "cancelled", `next CA: "`+next+`", valid until `+end, "SHA-256 fingerprint", "are kept")
	if _, err := os.Stat(nextKey); !os.IsNotExist(err) {
		t.Errorf("the key of the next CA is still there: %v", err)
	}
	kept, err := filepath.Glob(filepath.Join(dir, "certs", "retired", "norca-ca-*.pem"))
	if err != nil || len(kept) != 2 {
		t.Errorf("the next CA is not kept: %q, %v", kept, err)
	}
	wantText(t, "cancel", stdout, kept...)
}

func TestPkiRotateCA_Configured(t *testing.T) {
	dir, plan := rotateDir(t, strings.Replace(rotatePlan, "tls_enabled: true", "tls_enabled: true, pki: {ca_cert_path: own.pem, ca_key_path: own-key.pem}", 1))
	writeCA(t, filepath.Join(dir, "own"), "own")
	writeCA(t, filepath.Join(dir, "sub", "new"), "new")
	t.Chdir(filepath.Join(dir, "sub")) // the options are paths from the directory of the user
	code, stdout, stderr := execute(t, "pki", "rotate-ca", "-c", plan, "--ca-cert", "new.pem", "--ca-key", "new-key.pem")
	if code != exitOK {
		t.Fatalf("exit %d, %q", code, stderr)
	}
	wantText(t, "stdout", stdout, `"own Root CA"`, `"new Root CA"`, "security.pki.ca_cert_path")
}

func TestPkiRotateCA_WarnsAboutTheNextCA(t *testing.T) {
	dir, plan := rotateDir(t, strings.Replace(rotatePlan, "tls_enabled: true", "tls_enabled: true, pki: {ca_cert_path: own.pem, ca_key_path: own-key.pem}", 1))
	writeCA(t, filepath.Join(dir, "own"), "own")
	ca, err := pki.NewCA("short", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{"new.pem": ca.CertPEM, "new-key.pem": ca.KeyPEM} {
		if err := os.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	code, stdout, stderr := execute(t, "pki", "rotate-ca", "-c", plan, "--ca-cert", "new.pem", "--ca-key", "new-key.pem")
	if code != exitOK {
		t.Fatalf("exit %d, %q", code, stderr)
	}
	wantText(t, "stdout", stdout, "\n[WARN] The next CA ends on "+ca.Certificate.NotAfter.Format(time.DateOnly))
}

// The nodes trust the next CA alone, and the directory is a copy from before the first step.
func TestPkiRotateCA_StepFromNodes(t *testing.T) {
	c := newFakeCluster(t, "metadata: {name: prod, region: eu}\nsecurity: {tls_enabled: true}\n", 1, nil)
	writeCA(t, filepath.Join(c.dir, "certs", "norca-ca"), "prod")
	run := func(args ...string) (code int, stdout, stderr string) {
		t.Helper()
		return execute(t, append([]string{"pki", "rotate-ca", "-c", c.plan}, args...)...)
	}
	if code, _, stderr := run("--step-from-nodes"); code != exitError || !strings.Contains(stderr, "no rotation") {
		t.Fatalf("without a rotation: exit %d, %q", code, stderr)
	}
	if code, _, stderr := run(); code != exitOK {
		t.Fatal(stderr)
	}
	next, err := os.ReadFile(filepath.Join(c.dir, "certs", "norca-ca-next.pem"))
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range c.nodes {
		h.put("/etc/norca.d/tls/ca.pem", string(next))
	}
	before := c.tree()
	code, stdout, stderr := run("--step-from-nodes")
	if code != exitError || stdout != "" {
		t.Errorf("without an answer: exit %d, %q", code, stdout)
	}
	wantText(t, "the question", stderr, `(step "drop"): s1, c1`, `has the step "prepared". Write "drop" into it? [y/N]`, "nothing was changed")
	if code, _, stderr := run("--cancel", "--yes"); code != exitError || !strings.Contains(stderr, "agents use the next CA already: s1, c1") {
		t.Errorf("cancel: exit %d, %q", code, stderr)
	}
	for name, text := range c.tree() {
		if before[name] != text {
			t.Errorf("%s was changed", name)
		}
	}
	code, stdout, stderr = run("--step-from-nodes", "--yes")
	if code != exitOK || strings.Contains(stderr, "[y/N]") {
		t.Fatalf("exit %d, %q", code, stderr)
	}
	wantText(t, "stdout", stdout, engine.OldBackups, `[OK]`, `at the step "drop" now`, "Apply the plan of each region again", "SHA-256 fingerprint")
	if _, stdout, _ = run("--show"); !strings.Contains(stdout, `at the step "drop"`) {
		t.Errorf("show: %q", stdout)
	}
}

// A client that does not say what it has is a warning and no question.
func TestPkiRotateCA_CancelWarns(t *testing.T) {
	c := newFakeCluster(t, "metadata: {name: prod, region: eu}\nsecurity: {tls_enabled: true}\n", 1, nil)
	writeCA(t, filepath.Join(c.dir, "certs", "norca-ca"), "prod")
	if code, _, stderr := execute(t, "pki", "rotate-ca", "-c", c.plan); code != exitOK {
		t.Fatal(stderr)
	}
	old, err := os.ReadFile(filepath.Join(c.dir, "certs", "norca-ca.pem"))
	if err != nil {
		t.Fatal(err)
	}
	other, err := pki.NewCA("other", 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.nodes["s1"].put("/etc/norca.d/tls/ca.pem", string(old))
	c.nodes["c1"].put("/etc/norca.d/tls/ca.pem", string(other.CertPEM))
	code, stdout, stderr := execute(t, "pki", "rotate-ca", "-c", c.plan, "--cancel")
	if code != exitOK || strings.Contains(stderr, "[y/N]") {
		t.Fatalf("exit %d, %q", code, stderr)
	}
	wantText(t, "stderr", stderr, "[WARN] These clients did not say whether they use the next CA: c1 (it has another CA)")
	wantText(t, "stdout", stdout, "[OK]", "is cancelled")
}

func TestPkiRotateCA_Usage(t *testing.T) {
	_, plan := rotateDir(t, rotatePlan)
	key, err := os.ReadFile(filepath.Join("certs", "norca-ca-key.pem"))
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"x"}, {"--show", "--cancel"}, {"--show", "--yes"}, {"--show", "--lost-key"}, {"--show", "--immediately"}, {"--show", "--ca-cert", "a", "--ca-key", "b"},
		{"--cancel", "--lost-key"}, {"--cancel", "--immediately"}, {"--ca-cert", "a"}, {"--ca-key", "a"},
		{"--yes"}, {"--yes", "--lost-key"}, {"--cancel", "--step-from-nodes"}, {"--step-from-nodes", "--immediately"}, {"--show", "--step-from-nodes"},
		{"--ca-cert", "a", "--ca-key", string(key)},
	} {
		code, stdout, stderr := execute(t, append([]string{"pki", "rotate-ca", "-c", plan}, args...)...)
		if code != exitUsage || strings.Contains(stdout+stderr, "PRIVATE") {
			t.Errorf("%.20q: exit %d, %q", args, code, stderr)
		}
	}
	if _, err := os.Stat(filepath.Join("certs", "ca-rotation.json")); !os.IsNotExist(err) {
		t.Errorf("a rotation has begun: %v", err)
	}
}

// A plan can have the text of a key in the place of its path. No command shows it.
func TestPkiRotateCA_KeyInThePlan(t *testing.T) {
	key, err := pki.NewCA("own", 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	text := "|\n      " + strings.ReplaceAll(strings.TrimSpace(string(key.KeyPEM)), "\n", "\n      ")
	_, plan := rotateDir(t, strings.Replace(rotatePlan, "security: {tls_enabled: true}\n",
		"security:\n  tls_enabled: true\n  pki:\n    ca_cert_path: certs/norca-ca.pem\n    ca_key_path: "+text+"\n", 1))
	secret := strings.Split(string(key.KeyPEM), "\n")[1]
	for _, args := range [][]string{{"validate"}, {"pki", "rotate-ca"}, {"pki", "issue-node-ca"}} {
		code, stdout, stderr := execute(t, append(args, "-c", plan)...)
		if code != exitError || strings.Contains(stdout+stderr, secret) || !strings.Contains(stderr, "security.pki.ca_key_path takes the path") {
			t.Errorf("%s: exit %d, %q, %q", args, code, stdout, stderr)
		}
	}
}

// The commands that issue with the CA say when a rotation makes that useless.
func TestPkiIssue_DuringARotation(t *testing.T) {
	_, plan := rotateDir(t, rotatePlan)
	commands := [][]string{{"pki", "issue-node-ca", "-c", plan, "--force"}, {"pki", "issue-intermediate", "--name", "mesh", "-c", plan, "--force"}}
	issue := func(warnings int) {
		t.Helper()
		for _, args := range commands {
			code, stdout, stderr := execute(t, args...)
			if code != exitOK || !strings.Contains(stdout, "[OK]") || strings.Count(stdout, "[WARN] A rotation of the cluster CA") != warnings {
				t.Errorf("%s: exit %d, %q, %q", args, code, stdout, stderr)
			}
		}
	}
	issue(0)
	if code, _, stderr := execute(t, "pki", "rotate-ca", "-c", plan); code != exitOK {
		t.Fatal(stderr)
	}
	issue(1)
}

// --immediately says what it costs and asks.
func TestPkiRotateCA_Immediately(t *testing.T) {
	_, plan := rotateDir(t, rotatePlan)
	run := func(answer string, args ...string) (stdout, stderr string, err error) {
		t.Helper()
		var out, errOut strings.Builder
		cmd := newRotateCACmd()
		configFile = plan
		root := &cobra.Command{Use: "x", SilenceUsage: true, SilenceErrors: true}
		root.AddCommand(cmd)
		root.SetIn(strings.NewReader(answer))
		root.SetOut(&out)
		root.SetErr(&errOut)
		root.SetArgs(append([]string{"rotate-ca", "--immediately"}, args...))
		err = root.Execute()
		return out.String(), errOut.String(), err
	}
	for _, answer := range []string{"", "no\n"} {
		stdout, stderr, err := run(answer)
		if err == nil || stdout != "" {
			t.Errorf("answer %q: %v, %q", answer, err, stdout)
		}
		wantText(t, "the question", stderr, "a rolling restart of all agents for each: 3 times", "loses the cluster", "nobody can tell", "9 unseals", "[y/N]")
	}
	if _, err := os.Stat(filepath.Join("certs", "ca-rotation.json")); !os.IsNotExist(err) {
		t.Fatalf("a rotation has begun: %v", err)
	}
	stdout, stderr, err := run("yes\n")
	if err != nil || stderr == "" {
		t.Fatalf("yes: %v, %q", err, stderr)
	}
	wantText(t, "stdout", stdout, "all steps in one apply", "The next apply does all three steps", "Close the ports", "distrusted_ca_files", "retired")
	if _, _, err := run("", "--cancel"); err == nil {
		t.Error("--cancel with --immediately is accepted")
	}
	// Nobody has to answer a question about a rotation that cannot begin.
	if _, stderr, err := run("yes\n"); err == nil || !strings.Contains(err.Error(), "already") || stderr != "" {
		t.Errorf("a second one: %v, asked %q", err, stderr)
	}
	if code, _, stderr := execute(t, "pki", "rotate-ca", "-c", plan, "--cancel", "--yes"); code != exitOK {
		t.Fatal(stderr)
	}
	// --yes answers the question, and the user still sees what it costs.
	_, stderr, err = run("", "--yes")
	if wantText(t, "--yes", stderr, "loses the cluster"); err != nil || strings.Contains(stderr, "[y/N]") {
		t.Errorf("--yes: %v, %q", err, stderr)
	}
	// A rotation that runs becomes an immediate one.
	if code, _, stderr := execute(t, "pki", "rotate-ca", "-c", plan, "--cancel", "--yes"); code != exitOK {
		t.Fatal(stderr)
	}
	if code, _, stderr := execute(t, "pki", "rotate-ca", "-c", plan); code != exitOK {
		t.Fatal(stderr)
	}
	stdout, _, err = run("", "--yes")
	if wantText(t, "hurried", stdout, "that are left (trust, issue, drop)", `at the step "prepared"`, "Close the ports"); err != nil {
		t.Error(err)
	}
}

func TestPkiRotateCA_LostKey(t *testing.T) {
	_, plan := rotateDir(t, rotatePlan)
	if err := os.Remove(filepath.Join("certs", "norca-ca-key.pem")); err != nil {
		t.Fatal(err)
	}
	code, _, stderr := execute(t, "pki", "rotate-ca", "-c", plan)
	if code != exitError || !strings.Contains(stderr, "--lost-key") {
		t.Fatalf("exit %d, %q", code, stderr)
	}
	code, stdout, stderr := execute(t, "pki", "rotate-ca", "-c", plan, "--lost-key")
	if code != exitOK {
		t.Fatalf("exit %d, %q", code, stderr)
	}
	wantText(t, "stdout", stdout, "the key of the old CA is lost")
}
