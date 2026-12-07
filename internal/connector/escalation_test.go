// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
)

func TestPosixCommand(t *testing.T) {
	cmd := `echo "it's" && id -u`
	quoted := ShellQuote(cmd)
	tests := []struct {
		name     string
		esc      Escalation
		password bool
		want     string
	}{
		{"no escalation runs sh, not the login shell", EscalationNone, false, "sh -c " + quoted},
		{"sudo without a password", EscalationSudo, false, "sudo -n -- sh -c " + quoted},
		{"sudo reads the password on stdin, the command does not", EscalationSudo, true,
			"sudo -S -p '' -- sh -c " + ShellQuote("exec </dev/null\n"+cmd)},
		{"doas", EscalationDoas, false, "doas -n -- sh -c " + quoted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := PosixCommand(cmd, tt.esc, tt.password); got != tt.want {
				t.Fatalf("PosixCommand = %s, want %s", got, tt.want)
			}
			if strings.Contains(PosixCommand(cmd, tt.esc, tt.password), "bash") {
				t.Fatal("the command runs in bash")
			}
		})
	}
}

// When sudo does not ask (NOPASSWD, cached credentials), the password is
// still on stdin: the command itself must not get it.
func TestPosixCommandKeepsThePasswordFromTheCommand(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil || runtime.GOOS == "windows" {
		t.Skip("no POSIX sh")
	}
	wrapped := PosixCommand("cat; echo done", EscalationSudo, true)
	// Run what sudo runs, with what sudo leaves on stdin.
	inner, ok := strings.CutPrefix(wrapped, "sudo -S -p '' -- ")
	if !ok {
		t.Fatalf("command %q", wrapped)
	}
	c := exec.Command(sh, "-c", inner)
	c.Stdin = strings.NewReader("secret\n")
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if strings.Contains(string(out), "secret") || !strings.Contains(string(out), "done") {
		t.Fatalf("output %q", out)
	}
}

func TestValidEscalation(t *testing.T) {
	for _, esc := range []Escalation{EscalationNone, EscalationSudo, EscalationDoas} {
		if err := ValidEscalation(esc, false); err != nil {
			t.Errorf("%s: %v", esc, err)
		}
	}
	if err := ValidEscalation(EscalationSudo, true); err != nil {
		t.Errorf("sudo with a password: %v", err)
	}
	if err := ValidEscalation(EscalationDoas, true); err == nil || !strings.Contains(err.Error(), "become_password") {
		t.Errorf("doas with a password: %v", err)
	}
	if err := ValidEscalation("su", false); err == nil {
		t.Error("an unknown method is accepted")
	}
}

// A connector without an escalation of its own runs the commands of the
// probe as usual.
func TestExecuteAsUserFallsBack(t *testing.T) {
	f := NewFakeConnector()
	f.Responses["id -u"] = "1000\n"
	if out, err := ExecuteAsUser(f, "id -u"); err != nil || out != "1000\n" {
		t.Fatalf("ExecuteAsUser = %q, %v", out, err)
	}
	if err := SetEscalation(f, EscalationDoas); err != nil {
		t.Fatal(err)
	}
}

// The commands as the SSH user return their standard output: what the
// node writes to standard error (a warning of a shell rc file) is not read
// as their answer, and is in the error of a command that failed.
func TestExecuteAsUserLeavesStandardErrorOut(t *testing.T) {
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, func(cmd string, _ []byte) (string, string, uint32) {
		if strings.Contains(cmd, "false") {
			return "", "no such thing", 1
		}
		return "1000\n", "bash: warning: setlocale: LC_ALL: cannot change locale", 0
	})
	conn := srv.connect(t, true, nil)
	if out, err := ExecuteAsUser(conn, "id -u"); err != nil || out != "1000\n" {
		t.Fatalf("ExecuteAsUser = %q, %v", out, err)
	}
	if _, err := ExecuteAsUser(conn, "false"); err == nil || !strings.Contains(err.Error(), "no such thing") {
		t.Fatalf("a failed command: %v", err)
	}

	f := NewFakeConnector()
	f.Responses["id -u"] = "1000\n"
	f.Stderr = "a warning"
	if out, err := ExecuteAsUser(f, "id -u"); err != nil || out != "1000\n" {
		t.Fatalf("the fallback: %q, %v", out, err)
	}
}
