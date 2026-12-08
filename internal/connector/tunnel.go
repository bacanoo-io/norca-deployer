// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// DefaultTunnelKeepalive is how often a tunnel asks the bastion whether the
// session is alive: a firewall between them drops an idle session.
const DefaultTunnelKeepalive = 30 * time.Second

// TunnelOptions are the settings of an SSH tunnel through a bastion.
type TunnelOptions struct {
	Host          string
	Port          int
	User          string
	KeyPath       string
	KeyPassphrase string
	Password      string
	// HostKeyCallback checks the key of the bastion; it is required, as in
	// SSHOptions.
	HostKeyCallback ssh.HostKeyCallback
	Timeout         time.Duration
	// Keepalive is the interval of the keepalive requests (default
	// DefaultTunnelKeepalive); a failed one closes the session, and the
	// next dial opens a new one.
	Keepalive time.Duration
}

// SSHTunnel opens TCP connections from the network of a bastion: each one
// is a direct-tcpip channel of one SSH session, opened at the first dial
// and again after it broke. It needs no SFTP on the bastion.
type SSHTunnel struct {
	opts   TunnelOptions
	config *ssh.ClientConfig

	mu     sync.Mutex
	client *ssh.Client
	stop   chan struct{}
}

// NewSSHTunnel checks the options of a tunnel; it connects at the first
// Dial.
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

	auth, err := authMethods(opts.KeyPath, nil, opts.KeyPassphrase, opts.Password)
	if err != nil {
		return nil, fmt.Errorf("the bastion %s@%s: %w", opts.User, opts.Host, err)
	}

	return &SSHTunnel{opts: opts, config: &ssh.ClientConfig{
		User: opts.User, Auth: auth, HostKeyCallback: opts.HostKeyCallback, Timeout: opts.Timeout,
	}}, nil
}

// authMethods are the SSH authentications of a key (a file or its bytes)
// and a password.
func authMethods(keyPath string, keyData []byte, passphrase, password string) ([]ssh.AuthMethod, error) {
	var out []ssh.AuthMethod

	if len(keyData) == 0 && keyPath != "" {
		data, err := os.ReadFile(ExpandHome(keyPath))
		if err != nil {
			return nil, fmt.Errorf("failed to read private key file (%s): %w", keyPath, err)
		}
		keyData = data
	}
	if len(keyData) > 0 {
		signer, err := parseSigner(keyData, passphrase)
		if err != nil {
			return nil, fmt.Errorf("failed to parse private key: %w", err)
		}
		out = append(out, ssh.PublicKeys(signer))
	}
	if password != "" {
		out = append(out, ssh.Password(password))
	}
	if len(out) == 0 {
		return nil, errors.New("no valid authentication method: a key or a password")
	}
	return out, nil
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
		return nil, err
	}
	// The bastion answered: it refused this connection (no route, a
	// forwarding it does not allow). The session is alive, and the other
	// connections through it go on.
	if _, refused := errors.AsType[*ssh.OpenChannelError](err); refused {
		return nil, fmt.Errorf("through the bastion %s: %w", t.opts.Host, err)
	}

	// The session may be dead (a dropped TCP connection): a new one, once.
	t.drop(client)
	if client, err = t.session(ctx); err != nil {
		return nil, err
	}
	conn, err = client.DialContext(ctx, network, addr)
	if err != nil {
		return nil, fmt.Errorf("through the bastion %s: %w", t.opts.Host, err)
	}
	return conn, nil
}

// session returns the open session, opening one when there is none.
func (t *SSHTunnel) session(ctx context.Context) (*ssh.Client, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.client != nil {
		return t.client, nil
	}

	addr := net.JoinHostPort(t.opts.Host, strconv.Itoa(t.opts.Port))
	dialer := net.Dialer{Timeout: t.opts.Timeout}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("dialing the bastion %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(t.opts.Timeout))
	config := *t.config
	config.HostKeyAlgorithms = hostKeyAlgorithms(config.HostKeyCallback, addr, conn.RemoteAddr())
	sshConn, chans, reqs, err := ssh.NewClientConn(conn, addr, &config)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("the SSH handshake with the bastion %s: %w", addr, err)
	}
	_ = conn.SetDeadline(time.Time{})

	t.client = ssh.NewClient(sshConn, chans, reqs)
	t.stop = make(chan struct{})
	go t.keepalive(t.client, t.stop)
	return t.client, nil
}

// keepalive sends a keepalive request at each interval; one that fails
// drops the session.
func (t *SSHTunnel) keepalive(client *ssh.Client, stop chan struct{}) {
	ticker := time.NewTicker(t.opts.Keepalive)
	defer ticker.Stop()
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			if _, _, err := client.SendRequest("keepalive@openssh.com", true, nil); err != nil {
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
	if t.client != client {
		return
	}
	close(t.stop)
	_ = t.client.Close()
	t.client, t.stop = nil, nil
}

// Close closes the session.
func (t *SSHTunnel) Close() error {
	t.mu.Lock()
	client := t.client
	t.mu.Unlock()
	if client != nil {
		t.drop(client)
	}
	return nil
}
