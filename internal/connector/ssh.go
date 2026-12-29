// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// SSHConnector executes commands and manages files on remote nodes over native SSH and SFTP.
type SSHConnector struct {
	client     *ssh.Client
	sftpClient *sftp.Client
	host       string
	user       string
	// become says that the escalation is on (a Linux node, a user that is not
	// root, become in the plan); escalation is its method.
	become         bool
	escalation     Escalation
	becomePassword string
	windows        bool
	ctx            context.Context
	// addr is the address of the node, way a connection to it that goes
	// through another machine, for the errors; "" for a direct one.
	addr, way string
	// watch finds that a node behind another machine is gone; nil for a
	// direct connection.
	watch *nodeWatch
	// maxAnswer is SSHOptions.MaxAnswer.
	maxAnswer int64
}

// SSHOptions provides connection parameters for SSH.
type SSHOptions struct {
	Host string
	Port int
	// User to CertificatePath are the login, see Login. PrivateKeyData is its KeyData.
	User            string
	Password        string
	KeyPath         string
	KeyPassphrase   string
	PrivateKeyData  []byte
	Agent           bool
	CertificatePath string
	Timeout         time.Duration
	// Deadline ends the handshake before Timeout is over, for a caller that gives up then: the
	// error of the handshake knows what it waited for. The zero time is none, and so is one that
	// was over before the handshake.
	Deadline time.Time

	// Become runs commands and privileged file writes through sudo or doas
	// (BecomeMethod, default sudo; SetEscalation changes it) when the SSH
	// user is not root. BecomePassword is fed to sudo on stdin; without it
	// sudo must not ask for a password (NOPASSWD). doas never asks.
	Become         bool
	BecomeMethod   Escalation
	BecomePassword string

	// HostKeyCallback checks the host key. It is required: a nil callback is
	// an error, and accepting any key is HostKeyCallback("off", ...).
	HostKeyCallback ssh.HostKeyCallback

	// Context ends the connection's commands, the dial and the handshake when
	// it is done (an abort of the apply). nil: never. A command that was
	// already started on the node may run to its end; the session is closed.
	Context context.Context

	// Windows wraps commands in PowerShell and maps paths for the Windows
	// OpenSSH SFTP server.
	Windows bool

	// Dial opens the connection to the node in place of a direct dial, for a
	// node that is reached through another machine. Its context ends with
	// Timeout and with Context, and is for the dial only. addr is Host and
	// Port, which stay those of the node: the host key is checked for them
	// whatever way the connection takes.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)

	// Via says in an error what Dial goes through ("the bastion us-east").
	Via string

	// Keepalive is the interval of the keepalive requests to a node that is
	// reached with Dial (default DefaultTunnelKeepalive). A node without a
	// sign of life for nodeKeepaliveWait intervals is gone: its connection
	// is closed, and with it what waits for an answer.
	Keepalive time.Duration

	// MaxAnswer is how many bytes each output of a command and a file that is read may have.
	// An answer with more is ErrTooLarge. 0 is no limit.
	MaxAnswer int64
}

func (o *SSHOptions) login() Login {
	return Login{User: o.User, KeyPath: o.KeyPath, KeyData: o.PrivateKeyData, KeyPassphrase: o.KeyPassphrase,
		CertificatePath: o.CertificatePath, Agent: o.Agent, Password: o.Password}
}

// NewSSHConnector establishes an SSH and SFTP session to the remote target.
// The dial and the SSH handshake have Timeout each. The time that the handshake
// waits behind other logins for the SSH agent does not count.
func NewSSHConnector(opts SSHOptions) (*SSHConnector, error) {
	if opts.Port == 0 {
		opts.Port = 22
	}
	way := ""
	if opts.Via != "" {
		way = net.JoinHostPort(opts.Host, strconv.Itoa(opts.Port)) + " through " + opts.Via
	}

	sc, err := newSSHConnector(opts)
	if err != nil {
		if way != "" && !errors.Is(err, errNodeGone) {
			err = fmt.Errorf("%s: %w", way, err)
		}
		return nil, err
	}
	sc.way = way
	return sc, nil
}

func newSSHConnector(opts SSHOptions) (*SSHConnector, error) {
	if opts.Timeout == 0 {
		opts.Timeout = 15 * time.Second
	}
	if opts.Keepalive == 0 {
		opts.Keepalive = DefaultTunnelKeepalive
	}

	login, err := opts.login().read()
	if err != nil {
		return nil, fmt.Errorf("SSH target (%s@%s): %w", opts.User, opts.Host, err)
	}

	// Fail closed: a connection without a host key check is an explicit choice
	// (HostKeyCallback("off", ...)), never the result of a missing option.
	hostKeyCallback := opts.HostKeyCallback
	if hostKeyCallback == nil {
		return nil, fmt.Errorf("no host key check for SSH target (%s@%s): set HostKeyCallback, HostKeyCallback(\"off\", ...) accepts any key explicitly", opts.User, opts.Host)
	}
	config := &ssh.ClientConfig{
		User:            opts.User,
		HostKeyCallback: hostKeyCallback,
		Timeout:         opts.Timeout,
	}

	if opts.Context == nil {
		opts.Context = context.Background()
	}
	addr := net.JoinHostPort(opts.Host, strconv.Itoa(opts.Port))
	conn, err := dialSSH(opts, addr)
	if err != nil {
		return nil, fmt.Errorf("failed to dial SSH target (%s): %w", addr, err)
	}
	algos, others := hostKeyAlgorithms(hostKeyCallback, addr, conn.RemoteAddr())
	if err := checkOtherKeys(opts, addr, others); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("failed to dial SSH target (%s): %w", addr, err)
	}
	config.HostKeyAlgorithms = algos

	var way *wayConn
	if opts.Dial != nil {
		way = newWayConn(conn)
		conn = way
	}
	limit := opts.Timeout
	if left := time.Until(opts.Deadline); left > 0 {
		limit = min(limit, left)
	}
	client, err := handshake(opts.Context, conn, addr, config, login.attempt(), limit)
	if err != nil {
		return nil, fmt.Errorf("failed to dial SSH target (%s): %w", addr, err)
	}
	var watch *nodeWatch
	if way != nil {
		watch = watchNode(opts.Context, way, client, opts.Keepalive)
	}

	// The start of SFTP has no time limit, as a node may be slow, but an
	// abort ends it.
	sftpClient, err := openOn(opts.Context, client, func() (*sftp.Client, error) { return sftp.NewClient(client) })
	if err != nil {
		watch.end()
		_ = client.Close()
		if watch.gone() {
			err = noAnswer(addr, err)
		}
		return nil, fmt.Errorf("%w (%s): %w", errNoSFTP, addr, err)
	}

	sc := &SSHConnector{
		client:         client,
		sftpClient:     sftpClient,
		host:           opts.Host,
		user:           opts.User,
		become:         opts.Become && !opts.Windows && opts.User != "" && opts.User != "root",
		escalation:     EscalationSudo,
		becomePassword: opts.BecomePassword,
		windows:        opts.Windows,
		ctx:            opts.Context,
		addr:           addr,
		watch:          watch,
		maxAnswer:      opts.MaxAnswer,
	}
	if opts.BecomeMethod != "" {
		if err := sc.SetEscalation(opts.BecomeMethod); err != nil {
			_ = sc.Close()
			return nil, err
		}
	}
	return sc, nil
}

// dialSSH opens the connection to the node, directly or with Dial.
func dialSSH(opts SSHOptions, addr string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(opts.Context, opts.Timeout)
	defer cancel()

	if opts.Dial != nil {
		return opts.Dial(ctx, "tcp", addr)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
}

// handshake makes an SSH client of a connection, which it closes when it
// fails. It ends after the timeout, and when ctx does, and with it a question
// to the SSH agent. login is nil when no login is tried.
func handshake(ctx context.Context, conn net.Conn, addr string, config *ssh.ClientConfig, login *attempt, timeout time.Duration) (*ssh.Client, error) {
	limited, limit := limitLogin(ctx, timeout)
	defer limit.end()

	if login != nil {
		login.line = &agentLine{ctx: limited, limit: limit}
		with := *config
		with.Auth, with.AuthCallback = login.methods(), login.afterRefusal
		config = &with
	}

	client, err := openOn(limited, conn, func() (*ssh.Client, error) {
		c, chans, reqs, err := ssh.NewClientConn(conn, addr, config)
		if err != nil {
			_ = conn.Close()
			return nil, err
		}
		return ssh.NewClient(c, chans, reqs), nil
	})
	switch {
	case err == nil:
		return client, nil
	case ctx.Err() != nil:
		return nil, fmt.Errorf("the SSH handshake was aborted: %w", err)
	case limited.Err() != nil:
		err = context.Cause(limited)
		if login != nil {
			err = login.waited(err)
		}
		return nil, fmt.Errorf("the SSH handshake did not finish within %s: %w", timeout.Round(100*time.Millisecond), err)
	case login != nil:
		return nil, login.explain(err)
	}
	return nil, err
}

// loginLimit is the time limit of a handshake. It can stand still, which that of
// context.WithTimeout cannot.
type loginLimit struct {
	ctx  context.Context
	stop context.CancelCauseFunc

	mu    sync.Mutex
	timer *time.Timer
	left  time.Duration
	since time.Time // when the timer started
}

// limitLogin returns a context that ends after d with context.DeadlineExceeded as its cause.
func limitLogin(ctx context.Context, d time.Duration) (context.Context, *loginLimit) {
	l := &loginLimit{left: d, since: time.Now()}
	l.ctx, l.stop = context.WithCancelCause(ctx)
	l.timer = time.AfterFunc(d, func() { l.stop(context.DeadlineExceeded) })

	return l.ctx, l
}

// pause makes the limit stand still until resume. One that is over stays over.
func (l *loginLimit) pause() {
	if l == nil {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	l.timer.Stop()
	l.left -= time.Since(l.since)
}

func (l *loginLimit) resume() {
	if l == nil {
		return
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	if l.ctx.Err() == nil {
		l.since = time.Now()
		l.timer.Reset(l.left)
	}
}

// end ends the context, when the handshake is over.
func (l *loginLimit) end() {
	l.stop(nil)
	l.timer.Stop()
}

// openOn runs open, which waits for the other side of conn, and ends with
// the error of ctx when that is done first. It closes conn then: a
// connection through a tunnel has no deadlines (SetDeadline is an error
// there), so nothing else ends the wait of open.
//
// The close of a tunneled connection ends the wait only when the bastion
// answers it, and a bastion may be gone. openOn does not wait for that. What
// open left behind ends with the session of the bastion, at the latest.
func openOn[T any](ctx context.Context, conn io.Closer, open func() (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	done := make(chan result, 1)
	go func() {
		value, err := open()
		done <- result{value, err}
	}()

	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	select {
	case res := <-done:
		if stop() {
			return res.value, res.err
		}
		// conn is closed, or is being closed: too late.
	case <-ctx.Done():
	}

	var none T
	return none, ctx.Err()
}

// named adds the way of the connection to an error about it, so that a
// broken session of a bastion is not looked for on the node, and the other
// way round: of a node that is gone it says that. What the node answered (a
// failed command, a missing file, too much) is no fault of the way.
func (s *SSHConnector) named(err *error) {
	if *err == nil || (s.way == "" && !s.watch.gone()) || s.ctx.Err() != nil {
		return
	}
	if _, ok := errors.AsType[*ssh.ExitError](*err); ok {
		return
	}
	if _, ok := errors.AsType[*sftp.StatusError](*err); ok {
		return
	}
	for _, answer := range []error{os.ErrNotExist, os.ErrPermission, os.ErrExist, errors.ErrUnsupported, ErrTooLarge} {
		if errors.Is(*err, answer) {
			return
		}
	}
	if s.watch.gone() {
		*err = noAnswer(s.addr, *err)
		return
	}
	*err = fmt.Errorf("%s: %w", s.way, *err)
}

var errNodeGone = errors.New("does not answer any more")

// errNoSFTP is the fault of a node that took the login and gives no SFTP session.
var errNoSFTP = errors.New("failed to initialize SFTP subsystem")

// noAnswer is the error of a node that its watch gave up. The bastion works
// then, so it is not named.
func noAnswer(addr string, err error) error {
	return fmt.Errorf("the node %s %w: %w", addr, errNodeGone, err)
}

// SetEscalation sets the escalation of the commands that follow. It is
// ignored when the connection needs none.
func (s *SSHConnector) SetEscalation(esc Escalation) error {
	if err := ValidEscalation(esc, s.becomePassword != ""); err != nil {
		return err
	}
	if !s.become {
		return nil
	}
	if esc == EscalationNone {
		// The probe found the SSH user to be root after all (uid 0).
		s.become = false
		return nil
	}
	s.escalation = esc
	return nil
}

// ExecuteAsUser runs a command as the SSH user, without escalation (the
// probe of the facts of the node).
func (s *SSHConnector) ExecuteAsUser(cmd string) (out string, err error) {
	defer s.named(&err)
	stdout, stderr, err := s.exec(cmd, false)
	if err != nil {
		return output(stdout, stderr, err)
	}
	// Its standard output only: a warning of a shell rc file on standard
	// error is no part of the answer the probe reads.
	return stdout, nil
}

func parseSigner(pemBytes []byte, passphrase string) (ssh.Signer, error) {
	if passphrase != "" {
		return ssh.ParsePrivateKeyWithPassphrase(pemBytes, []byte(passphrase))
	}
	return ssh.ParsePrivateKey(pemBytes)
}

// run executes a command, with the escalation when become is active, and
// returns stdout and stderr separately.
func (s *SSHConnector) run(cmd string) (string, string, error) {
	return s.exec(cmd, s.become)
}

// exec executes a command in the dialect of the node: PowerShell on
// Windows, sh elsewhere (with the escalation when escalate is set).
func (s *SSHConnector) exec(cmd string, escalate bool) (string, string, error) {
	return s.execContext(s.ctx, cmd, escalate)
}

// execContext is exec with another context than the one of the connection.
func (s *SSHConnector) execContext(ctx context.Context, cmd string, escalate bool) (string, string, error) {
	session, err := s.client.NewSession()
	if err != nil {
		return "", "", fmt.Errorf("failed to create SSH session: %w", err)
	}
	defer session.Close()

	switch {
	case s.windows:
		cmd = PowerShellCommand(cmd)
	case escalate:
		password := s.escalation == EscalationSudo && s.becomePassword != ""
		cmd = PosixCommand(cmd, s.escalation, password)
		if password {
			session.Stdin = strings.NewReader(s.becomePassword + "\n")
		}
	default:
		cmd = PosixCommand(cmd, EscalationNone, false)
	}

	// An answer that is too large closes the session too: the node could write for ever.
	stdout := answer{limit: s.maxAnswer, full: func() { _ = session.Close() }}
	stderr := stdout
	session.Stdout = &stdout
	session.Stderr = &stderr

	// An abort closes the session, which ends the wait for the command.
	stop := context.AfterFunc(ctx, func() { _ = session.Close() })
	defer stop()
	err = session.Run(cmd)
	if err != nil && ctx.Err() != nil {
		err = fmt.Errorf("command aborted: %w", ctx.Err())
	}
	if stdout.over || stderr.over {
		return "", "", tooLarge(s.maxAnswer)
	}
	return stdout.buf.String(), stderr.buf.String(), err
}

func (s *SSHConnector) ExecuteCommand(cmd string) (out string, err error) {
	defer s.named(&err)
	return s.command(cmd)
}

// command is ExecuteCommand for the other methods, which name the way
// themselves.
func (s *SSHConnector) command(cmd string) (string, error) {
	stdout, stderr, err := s.run(cmd)
	return output(stdout, stderr, err)
}

// ExecuteStdout implements StdoutRunner.
func (s *SSHConnector) ExecuteStdout(cmd string) (out string, err error) {
	defer s.named(&err)
	stdout, stderr, err := s.run(cmd)
	if err != nil {
		_, err = output(stdout, stderr, err)
	}
	return stdout, err
}

// output joins stdout and stderr; a failed command's error carries them.
func output(stdout, stderr string, err error) (string, error) {
	if errors.Is(err, ErrTooLarge) {
		return "", err
	}
	out := stdout
	if stderr != "" {
		if out != "" {
			out += "\n"
		}
		out += stderr
	}

	if err != nil {
		return out, fmt.Errorf("remote command failed: %w (output: %s)", err, out)
	}
	return out, nil
}

// CopyFile implements Connector. As root the content goes to a temporary
// file next to the destination, which is renamed into place (posix-rename),
// so that a broken transfer never leaves a cut file; on a Windows node the
// file is written in place (a staged binary is a separate .new file).
func (s *SSHConnector) CopyFile(srcReader io.Reader, destPath string, mode os.FileMode) (err error) {
	defer s.named(&err)
	if s.become {
		return s.copyFileBecome(srcReader, destPath, mode)
	}

	_ = s.sftpClient.MkdirAll(s.sftpPath(RemoteDir(destPath)))
	destPath = s.sftpPath(destPath)

	target, flags := destPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC
	if !s.windows {
		suffix := make([]byte, 8)
		if _, err := rand.Read(suffix); err != nil {
			return err
		}
		target, flags = destPath+".norca-tmp-"+hex.EncodeToString(suffix), os.O_CREATE|os.O_WRONLY|os.O_EXCL
	}
	discard := func() {
		if target != destPath {
			_ = s.sftpClient.Remove(target)
		}
	}

	destFile, err := s.sftpClient.OpenFile(target, flags)
	if err != nil {
		return fmt.Errorf("failed to open remote destination file (%s): %w", target, err)
	}

	// Set the mode before any content is written. SFTP creates the file with
	// the default mode (typically 0644), and a private key must not sit in
	// such a file, not even briefly, nor stay there when the chmod fails: fail
	// closed. Windows SFTP servers do not map POSIX modes, so a failure is
	// tolerated there.
	if err := s.sftpClient.Chmod(target, mode); err != nil && !s.windows {
		_ = destFile.Close() // still empty
		discard()
		return fmt.Errorf("failed to set the mode of the remote file (%s): %w", destPath, err)
	}

	_, copyErr := io.Copy(destFile, srcReader)
	// Closing a written file can fail (the server reports a write error late);
	// the content is not on the target then.
	if closeErr := destFile.Close(); copyErr == nil && closeErr != nil {
		discard()
		return fmt.Errorf("failed to close remote file (%s): %w", destPath, closeErr)
	}
	if copyErr != nil {
		discard()
		return fmt.Errorf("SFTP file transfer error (%s): %w", destPath, copyErr)
	}
	if target != destPath {
		if err := s.sftpClient.PosixRename(target, destPath); err != nil {
			discard()
			return fmt.Errorf("failed to move the remote file into place (%s): %w", destPath, err)
		}
	}
	return nil
}

// The temporary files of copyFileBecome: their directory, and the start of their names.
const (
	CopyTempDir    = "/tmp"
	CopyTempPrefix = ".norca-deployer-"
)

// copyFileBecome uploads to a private temporary file as the SSH user and moves
// it into place with sudo, so that root-owned destinations can be written. A
// copy that is cut leaves the temporary file, which a later call of the norca
// program on the node removes.
func (s *SSHConnector) copyFileBecome(srcReader io.Reader, destPath string, mode os.FileMode) error {
	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		return err
	}
	tmpPath := CopyTempDir + "/" + CopyTempPrefix + hex.EncodeToString(suffix)

	tmpFile, err := s.sftpClient.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL)
	if err != nil {
		return fmt.Errorf("failed to open remote temporary file (%s): %w", tmpPath, err)
	}
	// The content may be a private key: if the temporary file cannot be
	// restricted, it is not written (fail closed).
	if err := s.sftpClient.Chmod(tmpPath, 0600); err != nil {
		_ = tmpFile.Close()
		_ = s.sftpClient.Remove(tmpPath)
		return fmt.Errorf("failed to restrict the remote temporary file (%s): %w", tmpPath, err)
	}
	_, copyErr := io.Copy(tmpFile, srcReader)
	if closeErr := tmpFile.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		_ = s.sftpClient.Remove(tmpPath)
		return fmt.Errorf("SFTP file transfer error (%s): %w", destPath, copyErr)
	}

	cmd := fmt.Sprintf("install -D -o root -g root -m %04o %s %s; rc=$?; rm -f %s; exit $rc",
		mode.Perm(), ShellQuote(tmpPath), ShellQuote(destPath), ShellQuote(tmpPath))
	if out, err := s.command(cmd); err != nil {
		// sudo refused (a password asked for, the command not allowed):
		// the rm inside it did not run, and the content may be a secret.
		// The file is the SSH user's own; one the command removed already
		// is not found, which is no error here.
		_ = s.sftpClient.Remove(tmpPath)
		return fmt.Errorf("failed to install remote file (%s): %w (output: %s)", destPath, err, out)
	}
	return nil
}

// absentMarker is what the shell of ReadFile with become prints when the
// file is missing: the exit status alone does not tell it from a failure of
// sudo.
const absentMarker = "norca-deployer: no such file"

func (s *SSHConnector) ReadFile(remotePath string) (data []byte, err error) {
	defer s.named(&err)
	if s.become {
		q := ShellQuote(remotePath)
		stdout, stderr, err := s.run("if [ -e " + q + " ]; then cat -- " + q + "; else echo '" + absentMarker + "' >&2; exit 3; fi")
		switch {
		case err != nil && strings.Contains(stderr, absentMarker):
			// A missing file is os.ErrNotExist, as over SFTP.
			return nil, fmt.Errorf("failed to read remote file (%s): %w", remotePath, os.ErrNotExist)
		case err != nil:
			return nil, fmt.Errorf("failed to read remote file (%s): %w (%s)", remotePath, err, strings.TrimSpace(stderr))
		}
		return []byte(stdout), nil
	}

	file, err := s.sftpClient.Open(s.sftpPath(remotePath))
	if err != nil {
		return nil, fmt.Errorf("failed to open remote file (%s): %w", remotePath, err)
	}
	defer file.Close()

	return readAnswer(file, s.maxAnswer)
}

func (s *SSHConnector) FileExists(path string) (exists bool, err error) {
	defer s.named(&err)
	if s.become {
		// The answer is printed: an exit status of 1 is also what sudo
		// gives when it cannot run the command (it asks for a password).
		stdout, stderr, err := s.run("if [ -e " + ShellQuote(path) + " ]; then echo present; else echo absent; fi")
		switch {
		case err != nil:
			return false, fmt.Errorf("failed to check remote file (%s): %w (%s)", path, err, strings.TrimSpace(stderr))
		case strings.TrimSpace(stdout) == "present":
			return true, nil
		case strings.TrimSpace(stdout) == "absent":
			return false, nil
		}
		return false, fmt.Errorf("failed to check remote file (%s): unexpected output %q", path, stdout)
	}

	_, err = s.sftpClient.Stat(s.sftpPath(path))
	if err == nil {
		return true, nil
	}
	if strings.Contains(err.Error(), "does not exist") || strings.Contains(err.Error(), "not found") {
		return false, nil
	}
	return false, err
}

var _ Chmoder = (*SSHConnector)(nil)

// FileMode implements Chmoder: over SFTP, or with stat through the
// escalation. A Windows node has no POSIX modes.
func (s *SSHConnector) FileMode(path string) (mode os.FileMode, err error) {
	defer s.named(&err)
	if s.windows {
		return 0, errors.ErrUnsupported
	}
	if s.become {
		// -L: the mode of the file a link points to, as SFTP's Stat gives
		// it (a link itself is always 777).
		stdout, stderr, err := s.run("stat -L -c %a " + ShellQuote(path))
		if err != nil {
			return 0, fmt.Errorf("failed to read the mode of remote file (%s): %w (%s)", path, err, strings.TrimSpace(stderr))
		}
		m, err := strconv.ParseUint(strings.TrimSpace(stdout), 8, 32)
		if err != nil {
			return 0, fmt.Errorf("unexpected mode of remote file (%s): %q", path, stdout)
		}
		return chmodMode(os.FileMode(m)), nil
	}
	fi, err := s.sftpClient.Stat(path)
	if err != nil {
		return 0, fmt.Errorf("failed to read the mode of remote file (%s): %w", path, err)
	}
	return chmodMode(fi.Mode()), nil
}

// Chmod implements Chmoder.
func (s *SSHConnector) Chmod(path string, mode os.FileMode) (err error) {
	defer s.named(&err)
	if s.windows {
		return errors.ErrUnsupported
	}
	if s.become {
		_, err := s.command(fmt.Sprintf("chmod %04o %s", mode.Perm(), ShellQuote(path)))
		return err
	}
	return s.sftpClient.Chmod(path, mode.Perm())
}

// MkdirAll implements Connector: the directory is created and gets the mode,
// with its setuid, setgid and sticky bits, also when it exists (as
// ensure_dir of the install script does), however the node is reached; mode
// 0 only creates it.
func (s *SSHConnector) MkdirAll(dirPath string, mode os.FileMode) (err error) {
	defer s.named(&err)
	if s.become {
		cmd := "mkdir -p " + ShellQuote(dirPath)
		if mode != 0 {
			cmd += fmt.Sprintf(" && chmod %04o %s", ChmodBits(mode), ShellQuote(dirPath))
		}
		_, err := s.command(cmd)
		return err
	}
	p := s.sftpPath(dirPath)
	if err := s.sftpClient.MkdirAll(p); err != nil {
		return fmt.Errorf("failed to create remote directory (%s): %w", dirPath, err)
	}
	// Windows SFTP servers do not map POSIX modes.
	if mode != 0 {
		if err := s.sftpClient.Chmod(p, chmodMode(mode)); err != nil && !s.windows {
			return fmt.Errorf("failed to set the mode of the remote directory (%s): %w", dirPath, err)
		}
	}
	return nil
}

func (s *SSHConnector) sftpPath(p string) string {
	if s.windows {
		return SFTPPath(p)
	}
	return p
}

// Close closes the connection. The watch goes on until then, as the end of
// SFTP waits for an answer too.
func (s *SSHConnector) Close() error {
	defer s.watch.end()
	var errs []string
	if s.sftpClient != nil {
		if err := s.sftpClient.Close(); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if s.client != nil {
		if err := s.client.Close(); err != nil {
			errs = append(errs, err.Error())
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("errors closing connection: %s", strings.Join(errs, "; "))
	}
	return nil
}
