// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
)

// With become, FileExists answers "no" only when the file is missing; a
// failure of sudo (it asks for a password) is an error, not "no".
func TestFileExistsWithBecome(t *testing.T) {
	t.Run("sudo fails", func(t *testing.T) {
		srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, func(string, []byte) (string, string, uint32) {
			return "", "sudo: a password is required\n", 1
		})
		conn := srv.connect(t, true, nil)
		ok, err := conn.FileExists("/etc/norca.d/norca.hcl")
		if err == nil || !strings.Contains(err.Error(), "a password is required") {
			t.Fatalf("FileExists = %t, %v; want the error of sudo", ok, err)
		}
	})

	t.Run("present and missing", func(t *testing.T) {
		srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, shellExec(t))
		conn := srv.connect(t, true, nil)
		dir := t.TempDir()
		present := filepath.Join(dir, "present")
		if err := os.WriteFile(present, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if ok, err := conn.FileExists(present); err != nil || !ok {
			t.Fatalf("present: %t, %v", ok, err)
		}
		if ok, err := conn.FileExists(filepath.Join(dir, "missing")); err != nil || ok {
			t.Fatalf("missing: %t, %v", ok, err)
		}
	})
}

// With become the mode of a symbolic link is that of its target, as over
// SFTP and locally: the link itself is always 777, and a file reached by a
// link would get its mode set on every apply (review of
// fix/review-2026-12-01, B9).
func TestFileModeWithBecomeFollowsALink(t *testing.T) {
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, shellExec(t))
	conn := srv.connect(t, true, nil)
	dir := t.TempDir()
	target := filepath.Join(dir, "norca.hcl")
	if err := os.WriteFile(target, nil, 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(target, 0o640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.hcl")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if m, err := conn.FileMode(link); err != nil || m != 0o640 {
		t.Fatalf("FileMode(link) = %o, %v; want 640", m, err)
	}
}

// The mode has the setuid, setgid and sticky bits, however the node is reached.
func TestFileModeWithBecome_SpecialBits(t *testing.T) {
	for out, want := range map[string]os.FileMode{"1777": 0o777 | os.ModeSticky, "2755": 0o755 | os.ModeSetgid, "4711": 0o711 | os.ModeSetuid, "750": 0o750} {
		srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, func(string, []byte) (string, string, uint32) { return out + "\n", "", 0 })
		if m, err := srv.connect(t, true, nil).FileMode("/srv/x"); err != nil || m != want {
			t.Errorf("%s: mode %v, %v; want %v", out, m, err, want)
		}
	}
}

// With become a mode with the sticky bit keeps it, whether given with the
// flags of os.FileMode or in its octal places (review of
// fix/review-2026-12-01, B4).
func TestMkdirAllWithBecomeKeepsTheSpecialBits(t *testing.T) {
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, shellExec(t))
	conn := srv.connect(t, true, nil)
	for i, mode := range []os.FileMode{os.FileMode(0o1755), os.ModeSticky | 0o755} {
		dir := filepath.Join(t.TempDir(), "shared")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := conn.MkdirAll(dir, mode); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&os.ModeSticky == 0 || fi.Mode().Perm() != 0o755 {
			t.Fatalf("case %d: mode %v, want the sticky bit and 755", i, fi.Mode())
		}
		if m, err := conn.FileMode(dir); err != nil || m != 0o755|os.ModeSticky {
			t.Fatalf("case %d: FileMode %v, %v", i, m, err)
		}
	}
}

// With become a directory gets its mode on every apply; mode 0 only creates
// it (a volume without mode whose directory the workload restricted).
func TestMkdirAllWithBecome(t *testing.T) {
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, shellExec(t))
	conn := srv.connect(t, true, nil)
	dir := filepath.Join(t.TempDir(), "volume")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := conn.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if m := modeOf(t, dir); m != 0o700 {
		t.Fatalf("mode %o, want 700", m)
	}
	if err := os.Chmod(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := conn.MkdirAll(dir, 0); err != nil {
		t.Fatal(err)
	}
	if m := modeOf(t, dir); m != 0o750 {
		t.Fatalf("mode 0 changed the mode to %o", m)
	}
}

// With become, ReadFile of a missing file is os.ErrNotExist, as over SFTP
// and on the local connector; a failure of sudo is not (doc/errors.md 6.1).
func TestReadFileWithBecome(t *testing.T) {
	t.Run("missing and present", func(t *testing.T) {
		srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, shellExec(t))
		conn := srv.connect(t, true, nil)
		dir := t.TempDir()
		if _, err := conn.ReadFile(filepath.Join(dir, "missing")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("missing: %v, want os.ErrNotExist", err)
		}
		present := filepath.Join(dir, "present")
		if err := os.WriteFile(present, []byte("LIBVIRTD_ARGS=\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if data, err := conn.ReadFile(present); err != nil || string(data) != "LIBVIRTD_ARGS=\n" {
			t.Fatalf("present: %q, %v", data, err)
		}
	})

	t.Run("sudo fails", func(t *testing.T) {
		srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, func(string, []byte) (string, string, uint32) {
			return "", "sudo: a password is required\n", 1
		})
		conn := srv.connect(t, true, nil)
		_, err := conn.ReadFile("/etc/default/libvirtd")
		if err == nil || errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), "a password is required") {
			t.Fatalf("ReadFile = %v; want the error of sudo", err)
		}
	})
}

// What sudo or the login writes to standard error ("sudo: unable to
// resolve host x") is no part of an answer that is parsed: ExecuteStdout
// returns standard output alone, and a failure still says what standard
// error said (doc/errors.md 1.6).
func TestExecuteStdoutLeavesStandardErrorOut(t *testing.T) {
	srv := startSSHServer(t, []ssh.Signer{hostKey(t, "ed25519")}, func(cmd string, _ []byte) (string, string, uint32) {
		if strings.Contains(cmd, "fail") {
			return "", "sudo: unable to resolve host n1\nboom\n", 1
		}
		return "active\n", "sudo: unable to resolve host n1\n", 0
	})
	conn := srv.connect(t, true, nil)
	if out, err := ExecuteStdout(conn, "systemctl is-active norca"); err != nil || out != "active\n" {
		t.Fatalf("ExecuteStdout = %q, %v", out, err)
	}
	if out, err := conn.ExecuteCommand("systemctl is-active norca"); err != nil || !strings.Contains(out, "unable to resolve") {
		t.Fatalf("ExecuteCommand = %q, %v; want standard error with it", out, err)
	}
	if _, err := ExecuteStdout(conn, "fail"); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("a failure: %v, want the standard error in it", err)
	}
}

// noGoroutinesLeft fails a test that leaves goroutines of SSH connections
// behind. It is called first, so its check runs after the servers and the
// connections of the test were closed.
func noGoroutinesLeft(t *testing.T) {
	t.Helper()
	count := func() (int, string) {
		buf := make([]byte, 1<<20)
		buf = buf[:runtime.Stack(buf, true)]
		n := 0
		for g := range strings.SplitSeq(string(buf), "\n\n") {
			// Not the goroutine that asks.
			if (strings.Contains(g, "x/crypto/ssh.") || strings.Contains(g, "internal/connector.") || strings.Contains(g, "pkg/sftp.")) &&
				!strings.Contains(g, "noGoroutinesLeft") {
				n++
			}
		}
		return n, string(buf)
	}
	before, _ := count()
	t.Cleanup(func() {
		var n int
		var stacks string
		for range 500 {
			if n, stacks = count(); n <= before {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Errorf("%d goroutines of SSH before the test, %d after it:\n%s", before, n, stacks)
	})
}

// openTunnel opens a tunnel through a test bastion and closes it with the
// test.
func openTunnel(t *testing.T, bastion *sshtest.Server, change ...func(*TunnelOptions)) *SSHTunnel {
	t.Helper()
	opts := TunnelOptions{Name: "us-east", Host: bastion.Host, Port: bastion.Port, User: "jump", Password: "bastion-secret",
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), Timeout: 10 * time.Second}
	for _, c := range change {
		c(&opts)
	}
	tun, err := NewSSHTunnel(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tun.Close() })
	return tun
}

// nodeAt is a Forward that knows one node of a private network.
func nodeAt(addr string, node *sshtest.Server) func(string) (string, error) {
	return func(asked string) (string, error) {
		if asked != addr {
			return "", errors.New("no route to host " + asked)
		}
		return node.Addr(), nil
	}
}

// A connection through Dial does what a direct one does, and the host key is
// checked for the address of the node, not for what was dialed.
func TestNewSSHConnector_Dial(t *testing.T) {
	noGoroutinesLeft(t)
	node := sshtest.Start(t, sshtest.Options{Password: "node-secret", Exec: func(cmd string, _ []byte) (string, string, uint32) {
		if strings.Contains(cmd, "false") {
			return "", "no\n", 7
		}
		return "uid=0\n", "", 0
	}})
	bastion := sshtest.Start(t, sshtest.Options{Password: "bastion-secret", Forward: nodeAt("10.1.0.21:2222", node)})
	tun := openTunnel(t, bastion)

	known := writeKnownHosts(t, sshtest.KnownHostsLine("[10.1.0.21]:2222", node.HostKey()))
	strict, err := HostKeyCallback("strict", known, "")
	if err != nil {
		t.Fatal(err)
	}
	opts := SSHOptions{Host: "10.1.0.21", Port: 2222, User: "root", Password: "node-secret", HostKeyCallback: strict,
		Timeout: 10 * time.Second, Dial: tun.DialContext, Via: "the bastion us-east"}
	conn, err := NewSSHConnector(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	if out, err := conn.ExecuteCommand("id"); err != nil || out != "uid=0\n" {
		t.Errorf("command: %q, %v", out, err)
	}
	if err := conn.CopyFile(strings.NewReader("the text"), "/etc/norca.hcl", 0o640); err != nil {
		t.Errorf("CopyFile: %v", err)
	}
	if data, err := conn.ReadFile("/etc/norca.hcl"); err != nil || string(data) != "the text" {
		t.Errorf("ReadFile: %q, %v", data, err)
	}
	if n := bastion.Forwarded.Load(); n != 1 {
		t.Errorf("%d connections through the bastion, want 1", n)
	}
	// A failed command is an answer of the node, not a fault of the way.
	_, err = conn.ExecuteCommand("false")
	if _, ok := errors.AsType[*ssh.ExitError](err); !ok || strings.Contains(err.Error(), "bastion") {
		t.Errorf("a failed command: %v", err)
	}
	if _, err := conn.ReadFile("/none"); !errors.Is(err, os.ErrNotExist) || strings.Contains(err.Error(), "bastion") {
		t.Errorf("a missing file: %v", err)
	}

	// The key of another host at the address of the node.
	opts.HostKeyCallback, err = HostKeyCallback("strict", writeKnownHosts(t, sshtest.KnownHostsLine("[10.1.0.21]:2222", bastion.HostKey())), "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewSSHConnector(opts); err == nil || !strings.Contains(err.Error(), "changed") ||
		!strings.HasPrefix(err.Error(), "10.1.0.21:2222 through the bastion us-east: ") {
		t.Errorf("another host key: %v", err)
	}

	// An address that the bastion does not reach.
	opts.Host = "10.1.0.99"
	if _, err := NewSSHConnector(opts); err == nil || !strings.Contains(err.Error(), "no route to host") ||
		!strings.HasPrefix(err.Error(), "10.1.0.99:2222 through the bastion us-east: ") {
		t.Errorf("a node that is not there: %v", err)
	}
}

// A node that accepts the connection and says nothing: the connection ends
// after the timeout, and at once with the context. A tunneled connection has
// no deadlines, so both ways are tested.
func TestNewSSHConnector_SilentNode(t *testing.T) {
	silent := sshtest.Start(t, sshtest.Options{Silent: true})
	noSFTP := sshtest.Start(t, sshtest.Options{NoSFTP: true})
	ways := map[string]func(t *testing.T, node *sshtest.Server) SSHOptions{
		"direct": func(_ *testing.T, node *sshtest.Server) SSHOptions {
			return SSHOptions{Host: node.Host, Port: node.Port}
		},
		"through a bastion": func(t *testing.T, node *sshtest.Server) SSHOptions {
			bastion := sshtest.Start(t, sshtest.Options{Forward: nodeAt("10.1.0.21:22", node)})
			return SSHOptions{Host: "10.1.0.21", Port: 22, Dial: openTunnel(t, bastion).DialContext, Via: "the bastion us-east"}
		},
		// Nobody answers the close of the connection either.
		"through a bastion that stops answering": func(t *testing.T, node *sshtest.Server) SSHOptions {
			bastion := sshtest.Start(t, sshtest.Options{Forward: nodeAt("10.1.0.21:22", node)})
			tun := openTunnel(t, bastion)
			return SSHOptions{Host: "10.1.0.21", Port: 22, Via: "the bastion us-east",
				Dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
					conn, err := tun.DialContext(ctx, network, addr)
					bastion.Freeze()
					return conn, err
				}}
		},
	}
	connect := func(opts SSHOptions) (time.Duration, error) {
		opts.User, opts.Password, opts.HostKeyCallback = "root", "x", ssh.InsecureIgnoreHostKey()
		start := time.Now()
		conn, err := NewSSHConnector(opts)
		if err == nil {
			_ = conn.Close()
		}
		return time.Since(start), err
	}

	for name, way := range ways {
		t.Run(name+", timeout", func(t *testing.T) {
			noGoroutinesLeft(t)
			opts := way(t, silent)
			opts.Timeout = 200 * time.Millisecond
			took, err := connect(opts)
			if !errors.Is(err, context.DeadlineExceeded) || took > 5*time.Second {
				t.Errorf("after %s: %v", took, err)
			}
		})
		t.Run(name+", abort", func(t *testing.T) {
			noGoroutinesLeft(t)
			opts := way(t, silent)
			ctx, cancel := context.WithCancel(t.Context())
			opts.Timeout, opts.Context = time.Minute, ctx
			time.AfterFunc(200*time.Millisecond, cancel)
			took, err := connect(opts)
			if !errors.Is(err, context.Canceled) || took > 5*time.Second {
				t.Errorf("after %s: %v", took, err)
			}
		})
	}
	for _, name := range []string{"direct", "through a bastion"} {
		t.Run(name+", abort while the node starts SFTP", func(t *testing.T) {
			noGoroutinesLeft(t)
			opts := ways[name](t, noSFTP)
			ctx, cancel := context.WithCancel(t.Context())
			opts.Timeout, opts.Context = time.Minute, ctx
			time.AfterFunc(500*time.Millisecond, cancel)
			took, err := connect(opts)
			if !errors.Is(err, context.Canceled) || took > 5*time.Second {
				t.Errorf("after %s: %v", took, err)
			}
		})
	}
	t.Run("an ended context", func(t *testing.T) {
		noGoroutinesLeft(t)
		opts := ways["through a bastion"](t, silent)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		opts.Context = ctx
		if took, err := connect(opts); !errors.Is(err, context.Canceled) || took > 5*time.Second {
			t.Errorf("after %s: %v", took, err)
		}
	})
}

// The session of the bastion breaks while a node works: every operation says
// which way it took.
func TestSSHConnector_BrokenWay(t *testing.T) {
	noGoroutinesLeft(t)
	started := make(chan struct{})
	wait := make(chan struct{})
	node := sshtest.Start(t, sshtest.Options{Exec: func(string, []byte) (string, string, uint32) {
		close(started)
		<-wait
		return "", "", 0
	}})
	t.Cleanup(func() { close(wait) })
	bastion := sshtest.Start(t, sshtest.Options{Forward: nodeAt("10.1.0.21:22", node)})
	tun := openTunnel(t, bastion)
	opts := SSHOptions{Host: "10.1.0.21", User: "root", Password: "x", HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout: 10 * time.Second, Dial: tun.DialContext, Via: "the bastion us-east"}
	conn, err := NewSSHConnector(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	go func() { <-started; bastion.Break() }()
	const want = "10.1.0.21:22 through the bastion us-east: "
	_, err = conn.ExecuteCommand("sleep 60")
	if err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Errorf("the running command: %v", err)
	}
	for name, op := range map[string]func() error{
		"command":     func() error { _, err := conn.ExecuteCommand("id"); return err },
		"stdout":      func() error { _, err := conn.ExecuteStdout("id"); return err },
		"as the user": func() error { _, err := conn.ExecuteAsUser("id"); return err },
		"copy":        func() error { return conn.CopyFile(strings.NewReader("x"), "/x", 0o600) },
		"read":        func() error { _, err := conn.ReadFile("/x"); return err },
		"exists":      func() error { _, err := conn.FileExists("/x"); return err },
		"mode":        func() error { _, err := conn.FileMode("/x"); return err },
		"chmod":       func() error { return conn.Chmod("/x", 0o600) },
		"mkdir":       func() error { return conn.MkdirAll("/x", 0o700) },
	} {
		if err := op(); err == nil || !strings.HasPrefix(err.Error(), want) || strings.Count(err.Error(), "through the bastion") != 1 {
			t.Errorf("%s: %v", name, err)
		}
	}

	// A new connection opens a new session.
	again, err := NewSSHConnector(opts)
	if err != nil {
		t.Fatal(err)
	}
	_ = again.Close()
	if n := bastion.Sessions.Load(); n != 2 {
		t.Errorf("%d sessions of the bastion, want 2", n)
	}
}
