// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// DefaultTunnelKeepalive is how often a tunnel asks the bastion whether the
// session is alive: a firewall between them drops an idle session.
const DefaultTunnelKeepalive = 30 * time.Second

// keepaliveWait is how many intervals a tunnel waits for the answer to a
// keepalive. It is generous: the answer waits behind the files that are
// uploaded to many nodes over the same session.
const keepaliveWait = 3

// TunnelOptions are the settings of an SSH tunnel through a bastion.
type TunnelOptions struct {
	// Name is the name of the bastion in the errors, if it has one.
	Name string
	Host string
	Port int
	// User to Password are the login, see Login. PrivateKeyData is its KeyData.
	User            string
	KeyPath         string
	KeyPassphrase   string
	PrivateKeyData  []byte
	Agent           bool
	CertificatePath string
	Password        string
	// HostKeyCallback checks the key of the bastion; it is required, as in
	// SSHOptions.
	HostKeyCallback ssh.HostKeyCallback
	Timeout         time.Duration
	// Keepalive is the interval of the keepalive requests (default
	// DefaultTunnelKeepalive); one that fails, or has no answer within three
	// intervals, closes the session, and the next dial opens a new one.
	Keepalive time.Duration
	// KeepRefusal keeps the answer of a bastion that refused the login, or
	// whose host key was refused: every later dial gets the same error
	// without a new login, for a run in which a hundred nodes share the
	// tunnel and each new try counts towards a lock-out. A program that runs
	// for long leaves it off, as the login may be repaired meanwhile. A
	// fault of the network is never kept.
	KeepRefusal bool
}

// SSHTunnel opens TCP connections from the network of a bastion: each one
// is a direct-tcpip channel of one SSH session, opened by Open or at the
// first dial, and again after it broke. It needs no SFTP on the bastion.
type SSHTunnel struct {
	opts        TunnelOptions
	config      *ssh.ClientConfig
	credentials *credentials

	// opening has an item while a session is opened. Who waits for that
	// can stop waiting with its own context, which a lock does not allow.
	opening chan struct{}
	// life ends with Close, and with it a login in progress.
	life context.Context
	end  context.CancelFunc

	mu     sync.Mutex
	client *ssh.Client
	stop   chan struct{}

	// trying is the last login, for those who wait for it.
	trying atomic.Pointer[bastionTry]
	// refusal is the answer of a bastion that did not take the login, with
	// KeepRefusal. Who has the item of opening may use it.
	refusal error
}

// bastionTry is a login at a bastion as those see it who wait for it.
type bastionTry struct {
	line *agentLine
	// before is the login that this one had to wait for, nil without one. The
	// SSH agent can have taken the time there.
	before *bastionTry
}

// cutShort is the error of a wait for this login that ended too early, with
// the cause. It names the SSH agent when that took the time.
func (b *bastionTry) cutShort(cause error) error {
	for ; b != nil; b = b.before {
		cause = b.line.cutShort(cause)
	}
	return cause
}

// errTunnelClosed is the answer of a tunnel after Close: a session that is
// opened then would never be closed.
var errTunnelClosed = errors.New("the tunnel is closed")

// NewSSHTunnel checks the options of a tunnel; it connects with Open or at
// the first Dial.
func NewSSHTunnel(opts TunnelOptions) (*SSHTunnel, error) {
	if opts.Port == 0 {
		opts.Port = 22
	}
	if opts.Timeout == 0 {
		opts.Timeout = 15 * time.Second
	}
	if opts.Keepalive == 0 {
		opts.Keepalive = DefaultTunnelKeepalive
	}
	if opts.HostKeyCallback == nil {
		return nil, fmt.Errorf("no host key check for the bastion %s: set host_key_checking", opts.Host)
	}

	t := &SSHTunnel{opts: opts, opening: make(chan struct{}, 1)}
	login := Login{User: opts.User, KeyPath: opts.KeyPath, KeyData: opts.PrivateKeyData, KeyPassphrase: opts.KeyPassphrase,
		CertificatePath: opts.CertificatePath, Agent: opts.Agent, Password: opts.Password, Forwards: true}
	credentials, err := login.read()
	if err != nil {
		if opts.Name != "" {
			return nil, fmt.Errorf("%s: %w", t.name(), err)
		}
		return nil, fmt.Errorf("the bastion %s@%s: %w", opts.User, opts.Host, err)
	}

	t.credentials = credentials
	t.config = &ssh.ClientConfig{User: opts.User, HostKeyCallback: opts.HostKeyCallback, Timeout: opts.Timeout}
	t.life, t.end = context.WithCancel(context.Background())
	return t, nil
}

func (t *SSHTunnel) addr() string { return net.JoinHostPort(t.opts.Host, strconv.Itoa(t.opts.Port)) }

// name is the bastion in an error.
func (t *SSHTunnel) name() string {
	if t.opts.Name == "" {
		return "the bastion " + t.addr()
	}
	return "bastion " + t.opts.Name + " (" + t.addr() + ")"
}

// DialContext opens a connection to addr as the bastion's network sees it.
// A session that broke is opened again once.
func (t *SSHTunnel) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	client, err := t.session(ctx)
	if err != nil {
		return nil, err
	}

	conn, err := client.DialContext(ctx, network, addr)
	if err == nil {
		return conn, nil
	}
	if ctx.Err() != nil {
		return nil, fmt.Errorf("%s: no connection to %s: %w", t.name(), addr, err)
	}
	// The bastion answered: it refused this connection (no route, a
	// forwarding it does not allow). The session is alive, and the other
	// connections through it go on.
	if _, refused := errors.AsType[*ssh.OpenChannelError](err); refused {
		return nil, t.refused(addr, err)
	}

	// The session may be dead (a dropped TCP connection): a new one, once.
	t.drop(client)
	if client, err = t.session(ctx); err != nil {
		return nil, err
	}
	conn, err = client.DialContext(ctx, network, addr)
	if err != nil {
		return nil, t.refused(addr, err)
	}
	return conn, nil
}

// refused is the error of a connection that the bastion does not open.
func (t *SSHTunnel) refused(addr string, err error) error {
	through := "through the bastion " + t.opts.Host
	if t.opts.Name != "" {
		through = t.name()
	}
	if open, ok := errors.AsType[*ssh.OpenChannelError](err); ok && open.Reason == ssh.Prohibited {
		return fmt.Errorf("%s: it does not allow TCP forwarding to %s: %w", through, addr, err)
	}
	return fmt.Errorf("%s: no connection to %s: %w", through, addr, err)
}

// Open opens the session, or says why it cannot. An open session stays.
func (t *SSHTunnel) Open(ctx context.Context) error {
	_, err := t.session(ctx)
	return err
}

// session returns the open session, opening one when there is none.
func (t *SSHTunnel) session(ctx context.Context) (*ssh.Client, error) {
	var before *bastionTry
	select {
	case t.opening <- struct{}{}:
	default:
		select {
		case t.opening <- struct{}{}:
			before = t.trying.Load()
		case <-ctx.Done():
			return nil, fmt.Errorf("%s: %w", t.name(), t.trying.Load().cutShort(ctx.Err()))
		}
	}
	defer func() { <-t.opening }()

	if client := t.current(); client != nil {
		return client, nil
	}
	if t.refusal != nil && t.life.Err() == nil {
		return nil, fmt.Errorf("%s: %w", t.name(), t.refusal)
	}

	client, refused, err := t.login(ctx, before)
	if err != nil {
		if isOver(ctx) {
			err = before.cutShort(err)
		}
		if t.life.Err() != nil {
			err = errTunnelClosed
		} else if refused && t.opts.KeepRefusal {
			t.refusal = err
		}
		return nil, fmt.Errorf("%s: %w", t.name(), err)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.life.Err() != nil {
		_ = client.Close()
		return nil, fmt.Errorf("%s: %w", t.name(), errTunnelClosed)
	}
	t.client, t.stop = client, make(chan struct{})
	go t.keepalive(t.client, t.stop)
	return client, nil
}

// isOver says that ctx ended or that its deadline is over. A dial compares the deadline with the
// clock, so it can fail a moment before ctx has its error.
func isOver(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() != nil || ok && !time.Now().Before(deadline)
}

func (t *SSHTunnel) current() *ssh.Client {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.client
}

// login connects to the bastion. It ends with ctx and with Close. refused
// says that a new try has the same answer: the bastion refused the login, or
// its host key was refused. A connection that failed or broke is neither, and
// so is a login that had nothing to offer, as with an agent that is not there.
// before is the login that this one waited for.
func (t *SSHTunnel) login(ctx context.Context, before *bastionTry) (client *ssh.Client, refused bool, err error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(t.life, cancel)()

	attempt := t.credentials.attempt()
	t.trying.Store(&bastionTry{line: attempt.line, before: before})

	addr := t.addr()
	dialer := net.Dialer{Timeout: t.opts.Timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, false, err
	}
	config := *t.config
	config.HostKeyAlgorithms, _ = hostKeyAlgorithms(config.HostKeyCallback, addr, conn.RemoteAddr())

	// The login follows the check of the host key.
	var checked atomic.Bool
	config.HostKeyCallback = func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		err := t.config.HostKeyCallback(hostname, remote, key)
		checked.Store(true)
		return err
	}
	client, err = handshake(ctx, conn, addr, &config, attempt, t.opts.Timeout)
	refused = err != nil && checked.Load() && !isNetworkFault(err) && !attempt.offeredNothing()
	if refused && t.opts.KeepRefusal && attempt.hasCertificate() {
		err = fmt.Errorf("%w; it is not asked again in this run, and a new certificate needs a new run", err)
	}
	return client, refused, err
}

// isNetworkFault tells a connection that failed or broke, or took too long,
// from an answer of the other side.
func isNetworkFault(err error) bool {
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	for _, fault := range []error{io.EOF, io.ErrUnexpectedEOF, net.ErrClosed, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, fault) {
			return true
		}
	}
	return false
}

// keepalive sends a keepalive request at each interval; one that fails or
// stays without an answer drops the session. A bastion that is gone without
// a word is found only this way, and the commands on its nodes wait until
// then.
func (t *SSHTunnel) keepalive(client *ssh.Client, stop chan struct{}) {
	ticker := time.NewTicker(t.opts.Keepalive)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			silent := time.AfterFunc(keepaliveWait*t.opts.Keepalive, func() { t.drop(client) })
			_, _, err := client.SendRequest("keepalive@openssh.com", true, nil)
			silent.Stop()
			if err != nil {
				t.drop(client)
				return
			}
		}
	}
}

// drop closes a session, if it is still the open one.
func (t *SSHTunnel) drop(client *ssh.Client) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.client != client || client == nil {
		return
	}
	close(t.stop)
	_ = t.client.Close()
	t.client, t.stop = nil, nil
}

// Close closes the session, with every connection through it, and ends a
// login in progress. A closed tunnel stays closed.
func (t *SSHTunnel) Close() error {
	t.end()
	t.drop(t.current())
	return nil
}
