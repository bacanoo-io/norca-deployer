// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

func TestMachines(t *testing.T) {
	node := sshtest.Start(t, sshtest.Options{Password: "node", Exec: func(string, []byte) (string, string, uint32) { return "yes\n", "", 0 }})
	gate := sshtest.Start(t, sshtest.Options{Password: "gate", Forward: func(string) (string, error) { return node.Addr(), nil }})
	name := "gate"
	login := config.ConnectionConfig{Mode: "ssh", SSHUser: "root", SSHPassword: "node", Bastion: &name}
	m, _, err := NewMachines(t.Context(), login, []config.BastionConfig{{Name: name, Host: gate.Host, SSHPort: gate.Port, SSHUser: "root", SSHPassword: "gate"}}, []string{"10.0.0.1"})
	if err != nil {
		t.Fatal(err)
	}
	n := config.NodeConfig{Host: "10.0.0.1", Platform: "linux", Connection: login}
	if m.runner.maxAnswer(&n) != maxAnswer {
		t.Error("an answer has no limit")
	}
	conn, err := m.Connect(t.Context(), &n)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := connector.Query(conn, "echo yes"); err != nil || strings.TrimSpace(out) != "yes" {
		t.Errorf("got %q, %v", out, err)
	}
	if keys, err := m.KnownHosts(); err != nil || strings.Count(string(keys), "\n") != 2 || !strings.Contains(string(keys), "10.0.0.1 ") {
		t.Errorf("the host keys are %q, %v", keys, err)
	}
	if err := conn.Close(); err != nil {
		t.Error(err)
	}
	m.Close()
	if _, err := os.Stat(m.dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the temporary directory: %v", err)
	}
	for end := time.Now().Add(4 * time.Second); gate.Open() > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the bastion has an open connection")
		}
	}
}

// A login that cannot work is known before the first connection, and the end of the context ends
// one that waits.
func TestMachines_NoLogin(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", filepath.Join(t.TempDir(), "none"))
	if _, _, err := NewMachines(t.Context(), config.ConnectionConfig{Mode: "ssh", SSHUser: "root", SSHAgent: true}, nil, []string{"10.0.0.1"}); err == nil || !strings.Contains(err.Error(), "SSH_AUTH_SOCK") {
		t.Errorf("got %v", err)
	}

	silent := sshtest.Start(t, sshtest.Options{Silent: true})
	ctx, cancel := context.WithCancel(t.Context())
	login := config.ConnectionConfig{Mode: "ssh", SSHUser: "root", SSHPassword: "x", SSHPort: silent.Port}
	m, _, err := NewMachines(ctx, login, nil, []string{silent.Host})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	if _, err := m.Connect(ctx, &config.NodeConfig{Host: silent.Host, Platform: "linux", Connection: login}); err == nil {
		t.Error("a login to a silent server")
	}
	if took := time.Since(start); took > sshTimeout/2 {
		t.Errorf("it took %s", took)
	}
}
