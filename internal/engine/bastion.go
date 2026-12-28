// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// sshTimeout is the time limit of a dial and of an SSH handshake, with a
// node and with a bastion.
const sshTimeout = 15 * time.Second

// bastions are the sessions of a run with the bastions of the plan, one for
// each, which all nodes behind it share.
type bastions struct {
	mu     sync.Mutex
	logins map[string]*bastionLogin // by the name of the bastion
}

// bastionLogin is the first login to a bastion. It is tried once: a hundred
// nodes that try a wrong password each would lock its user out. A session
// that breaks later is opened again by the tunnel.
type bastionLogin struct {
	once   sync.Once
	tunnel *connector.SSHTunnel
	err    error
}

// login returns the entry of a bastion, and makes one at the first call.
func (b *bastions) login(name string) *bastionLogin {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.logins == nil {
		b.logins = map[string]*bastionLogin{}
	}

	l := b.logins[name]
	if l == nil {
		l = &bastionLogin{}
		b.logins[name] = l
	}

	return l
}

// close ends the sessions. The connections of the nodes are closed before:
// they go through them.
func (b *bastions) close() {
	b.mu.Lock()
	logins := b.logins
	b.logins = nil
	b.mu.Unlock()

	for _, l := range logins {
		// Waits for a login in progress, and keeps a late one from starting.
		l.once.Do(func() { l.err = net.ErrClosed })

		if l.tunnel != nil {
			_ = l.tunnel.Close()
		}
	}
}

// bastionError is a login to a bastion that failed. All nodes behind the
// bastion get the same one, which collect reports once.
type bastionError struct{ err error }

func (e *bastionError) Error() string { return e.err.Error() }
func (e *bastionError) Unwrap() error { return e.err }

// bastionTunnel returns the tunnel through a bastion with an open session,
// or why the login failed, which it tries once in a run.
func (r *Runner) bastionTunnel(b *config.BastionConfig) (*connector.SSHTunnel, error) {
	l := r.bastions.login(b.Name)
	l.once.Do(func() {
		if l.tunnel, l.err = r.openBastion(b); l.err != nil {
			l.err = &bastionError{l.err}
		}
	})

	if l.err != nil {
		return nil, l.err
	}

	return l.tunnel, nil
}

// openBastion logs in to a bastion. Its secrets, paths and host key are
// treated as those of a node (createConnector).
func (r *Runner) openBastion(b *config.BastionConfig) (*connector.SSHTunnel, error) {
	addr := net.JoinHostPort(b.Host, strconv.Itoa(b.SSHPort))
	named := func(err error) error { return fmt.Errorf("bastion %s (%s): %w", b.Name, addr, err) }

	password, passphrase, privateKey := b.SSHPassword, b.SSHKeyPassphrase, b.SSHPrivateKey
	if err := r.resolveSecrets(&password, &passphrase, &privateKey); err != nil {
		return nil, named(err)
	}

	check, err := connector.HostKeyCallback(b.HostKeyChecking, r.localFile(b.KnownHostsFile), r.tofuFile())
	if err != nil {
		return nil, named(err)
	}

	fmt.Printf("    -> [bastion %s] Connecting (%s)...\n", b.Name, addr)

	// The tunnel names the bastion in its errors.
	tunnel, err := connector.NewSSHTunnel(connector.TunnelOptions{
		Name:            b.Name,
		Host:            b.Host,
		Port:            b.SSHPort,
		User:            b.SSHUser,
		KeyPath:         r.localFile(b.SSHKeyPath),
		PrivateKeyData:  []byte(privateKey),
		KeyPassphrase:   passphrase,
		Password:        password,
		HostKeyCallback: check,
		Timeout:         sshTimeout,
	})
	if err != nil {
		return nil, err
	}

	if err := tunnel.Open(r.abortCtx()); err != nil {
		_ = tunnel.Close()

		return nil, err
	}

	return tunnel, nil
}

// openBastions logs in to the bastions that the nodes of the run need,
// before anything is changed on a node. The nodes get the errors when they
// are connected.
func (r *Runner) openBastions(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}

	var nodes []*config.NodeConfig

	for _, list := range [][]config.NodeConfig{r.plan.Inventory.Masters, r.plan.Inventory.Clients} {
		for i := range list {
			nodes = append(nodes, &list[i])
		}
	}

	for _, d := range r.decom {
		if !d.Unreachable {
			nodes = append(nodes, &d.NodeConfig)
		}
	}

	needed := map[string]*config.BastionConfig{}

	for _, n := range nodes {
		if b, err := r.plan.BastionOf(&n.Connection); err == nil && b != nil && n.Connection.ForwardPort == 0 {
			needed[b.Name] = b
		}
	}

	var wg sync.WaitGroup
	for _, b := range needed {
		wg.Go(func() { _, _ = r.bastionTunnel(b) })
	}

	wg.Wait()
}

// throughBastion sets how a connection reaches its node when that is behind
// a bastion: through a tunnel, or to a port that the bastion forwards. The
// node keeps its address in opts, for the errors and for its host key.
func (r *Runner) throughBastion(c *config.ConnectionConfig, opts *connector.SSHOptions) error {
	b, err := r.plan.BastionOf(c)
	if err != nil || b == nil {
		return err
	}

	if c.ForwardPort == 0 {
		tunnel, err := r.bastionTunnel(b)
		if err != nil {
			return err
		}

		opts.Via = "the bastion " + b.Name
		opts.Dial = tunnel.DialContext

		return nil
	}

	addr := net.JoinHostPort(b.Host, strconv.Itoa(c.ForwardPort))
	opts.Via = fmt.Sprintf("the bastion %s (%s)", b.Name, addr)
	opts.Dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}

	return nil
}
