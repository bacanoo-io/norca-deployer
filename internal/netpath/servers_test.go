// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package netpath

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// connectProxy is an HTTP CONNECT proxy for the tests: it asks for Basic
// credentials when user is set, allows the ports it names (all when
// none), cuts a tunnel idle for longer than idle, and counts the tunnels.
type connectProxy struct {
	user, pass string
	ports      []string
	idle       time.Duration
	tunnels    atomic.Int32
	ln         net.Listener
}

func startConnectProxy(t *testing.T, p *connectProxy) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p.ln = ln
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go p.serve(conn)
		}
	}()
	return "http://" + ln.Addr().String()
}

func (p *connectProxy) serve(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil || req.Method != http.MethodConnect {
		_, _ = io.WriteString(conn, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
		return
	}
	if p.user != "" {
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte(p.user+":"+p.pass))
		if req.Header.Get("Proxy-Authorization") != want {
			_, _ = io.WriteString(conn, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic\r\n\r\n")
			return
		}
	}
	if len(p.ports) > 0 {
		_, port, _ := net.SplitHostPort(req.Host)
		allowed := false
		for _, a := range p.ports {
			allowed = allowed || a == port
		}
		if !allowed {
			_, _ = io.WriteString(conn, "HTTP/1.1 403 Forbidden\r\n\r\n")
			return
		}
	}
	target := req.Host
	if h, port, _ := net.SplitHostPort(target); h == "api.norca.test" {
		// The name of the tests stands for the local endpoint.
		target = net.JoinHostPort("127.0.0.1", port)
	}
	upstream, err := net.Dial("tcp", target)
	if err != nil {
		_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer upstream.Close()
	p.tunnels.Add(1)
	_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection established\r\n\r\n")
	pipe(&idleConn{Conn: conn, idle: p.idle}, upstream, br)
}

// idleConn cuts the connection when nothing was read for idle.
type idleConn struct {
	net.Conn
	idle time.Duration
}

func (c *idleConn) Read(b []byte) (int, error) {
	if c.idle > 0 {
		_ = c.Conn.SetReadDeadline(time.Now().Add(c.idle))
	}
	return c.Conn.Read(b)
}

// pipe copies both ways until one side ends; r holds what was read of a
// already.
func pipe(a net.Conn, b net.Conn, r io.Reader) {
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if r == nil {
			r = a
		}
		_, _ = io.Copy(b, r)
		_ = b.Close()
	}()
	go func() {
		defer wg.Done()
		_, _ = io.Copy(a, b)
		_ = a.Close()
	}()
	wg.Wait()
}

// socksServer is a SOCKS5 server for the tests (RFC 1928, RFC 1929): no
// authentication or username and password, CONNECT to an IPv4 address or
// a name; names records the names it resolved.
type socksServer struct {
	user, pass string
	mu         sync.Mutex
	names      []string
}

func startSOCKS5(t *testing.T, s *socksServer) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go s.serve(conn)
		}
	}()
	return "socks5://" + ln.Addr().String()
}

func (s *socksServer) serve(conn net.Conn) {
	defer conn.Close()
	head := make([]byte, 2)
	if _, err := io.ReadFull(conn, head); err != nil || head[0] != 5 {
		return
	}
	methods := make([]byte, head[1])
	if _, err := io.ReadFull(conn, methods); err != nil {
		return
	}
	if s.user != "" {
		_, _ = conn.Write([]byte{5, 2})
		ver := make([]byte, 2)
		if _, err := io.ReadFull(conn, ver); err != nil {
			return
		}
		user := make([]byte, ver[1])
		_, _ = io.ReadFull(conn, user)
		plen := make([]byte, 1)
		_, _ = io.ReadFull(conn, plen)
		pass := make([]byte, plen[0])
		_, _ = io.ReadFull(conn, pass)
		if string(user) != s.user || string(pass) != s.pass {
			_, _ = conn.Write([]byte{1, 1})
			return
		}
		_, _ = conn.Write([]byte{1, 0})
	} else {
		_, _ = conn.Write([]byte{5, 0})
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(conn, req); err != nil || req[1] != 1 {
		return
	}
	var host string
	switch req[3] {
	case 1:
		ip := make([]byte, 4)
		_, _ = io.ReadFull(conn, ip)
		host = net.IP(ip).String()
	case 3:
		n := make([]byte, 1)
		_, _ = io.ReadFull(conn, n)
		name := make([]byte, n[0])
		_, _ = io.ReadFull(conn, name)
		host = string(name)
		s.mu.Lock()
		s.names = append(s.names, host)
		s.mu.Unlock()
		if host == "api.norca.test" {
			host = "127.0.0.1"
		}
	case 4:
		ip := make([]byte, 16)
		_, _ = io.ReadFull(conn, ip)
		host = net.IP(ip).String()
	default:
		return
	}
	portBytes := make([]byte, 2)
	_, _ = io.ReadFull(conn, portBytes)
	addr := net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(portBytes))))
	upstream, err := net.Dial("tcp", addr)
	if err != nil {
		_, _ = conn.Write([]byte{5, 5, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer upstream.Close()
	_, _ = conn.Write([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0})
	pipe(conn, upstream, nil)
}

// sshBastion is an SSH server for the tests that accepts one key and
// opens direct-tcpip channels; keyFile and knownHosts are the client's
// files.
type sshBastion struct {
	addr       string
	keyFile    string
	knownHosts string
	channels   atomic.Int32
}

func startBastion(t *testing.T) *sshBastion {
	t.Helper()
	dir := t.TempDir()

	_, hostPriv, _ := ed25519.GenerateKey(rand.Reader)
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	clientPub, clientPriv, _ := ed25519.GenerateKey(rand.Reader)
	clientSSHPub, _ := ssh.NewPublicKey(clientPub)
	pemBlock, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatal(err)
	}

	b := &sshBastion{keyFile: filepath.Join(dir, "id"), knownHosts: filepath.Join(dir, "known_hosts")}
	if err := os.WriteFile(b.keyFile, pemEncode(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		if string(key.Marshal()) == string(clientSSHPub.Marshal()) {
			return nil, nil
		}
		return nil, io.EOF
	}}
	cfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	b.addr = ln.Addr().String()
	host, port, _ := net.SplitHostPort(b.addr)
	line := "[" + host + "]:" + port + " " + string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey()))
	if err := os.WriteFile(b.knownHosts, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}

	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go b.serve(conn, cfg)
		}
	}()
	return b
}

func (b *sshBastion) serve(conn net.Conn, cfg *ssh.ServerConfig) {
	_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	go func() {
		for r := range reqs {
			if r.WantReply {
				_ = r.Reply(true, nil)
			}
		}
	}()
	for nc := range chans {
		if nc.ChannelType() != "direct-tcpip" {
			_ = nc.Reject(ssh.UnknownChannelType, "only direct-tcpip")
			continue
		}
		var target struct {
			Host       string
			Port       uint32
			OriginHost string
			OriginPort uint32
		}
		if err := ssh.Unmarshal(nc.ExtraData(), &target); err != nil {
			_ = nc.Reject(ssh.ConnectionFailed, "bad target")
			continue
		}
		upstream, err := net.Dial("tcp", net.JoinHostPort(target.Host, strconv.Itoa(int(target.Port))))
		if err != nil {
			_ = nc.Reject(ssh.ConnectionFailed, err.Error())
			continue
		}
		ch, chReqs, err := nc.Accept()
		if err != nil {
			_ = upstream.Close()
			continue
		}
		b.channels.Add(1)
		go ssh.DiscardRequests(chReqs)
		go func() {
			defer upstream.Close()
			defer ch.Close()
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); _, _ = io.Copy(upstream, ch); _ = upstream.(*net.TCPConn).CloseWrite() }()
			go func() { defer wg.Done(); _, _ = io.Copy(ch, upstream); _ = ch.CloseWrite() }()
			wg.Wait()
		}()
	}
}
