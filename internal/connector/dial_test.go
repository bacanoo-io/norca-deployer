// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/sshtest"
)

// lineEcho answers each line with the same line.
func lineEcho(t *testing.T) (addr string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(c, c); _ = c.Close() }()
		}
	}()
	return ln.Addr().String()
}

func dialNode(t *testing.T, forward func(string) (string, error)) *SSHConnector {
	t.Helper()
	srv := sshtest.Start(t, sshtest.Options{Password: "pw", Forward: forward,
		Exec: func(string, []byte) (string, string, uint32) { return "here", "", 0 }})
	conn, err := NewSSHConnector(nodeOptions(srv, Login{User: "deploy", Password: "pw"}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// The node looks up the name, and the connection goes through each wrapper.
func TestDialFromNode(t *testing.T) {
	echo := lineEcho(t)
	node := dialNode(t, func(addr string) (string, error) {
		if addr != "store.inside:443" {
			return "", errors.New("Name or service not known")
		}
		return echo, nil
	})
	for name, conn := range map[string]Connector{
		"ssh": node, "limited": Limit(t.Context(), node, time.Minute), "preview": Preview(Limit(t.Context(), node, time.Minute)),
	} {
		t.Run(name, func(t *testing.T) {
			c, err := DialFromNode(t.Context(), conn, "store.inside:443")
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			if _, err := io.WriteString(c, "hello\n"); err != nil {
				t.Fatal(err)
			}
			if line, err := bufio.NewReader(c).ReadString('\n'); err != nil || line != "hello\n" {
				t.Errorf("got %q, %v", line, err)
			}
			// Nothing more comes, and the reader does not wait for ever.
			_ = c.SetReadDeadline(time.Now().Add(-time.Second))
			var timeout net.Error
			if _, err := c.Read(make([]byte, 1)); !errors.As(err, &timeout) || !timeout.Timeout() {
				t.Errorf("a read after its deadline: %v", err)
			}

			_, err = DialFromNode(t.Context(), conn, "other.inside:443")
			if err == nil || errors.Is(err, ErrNoForwarding) || !strings.Contains(err.Error(), "Name or service not known") {
				t.Errorf("an address that the node does not know: %v", err)
			}
		})
	}
}

func TestDialFromNode_Refused(t *testing.T) {
	if _, err := DialFromNode(t.Context(), dialNode(t, nil), "store.inside:443"); !errors.Is(err, ErrNoForwarding) {
		t.Errorf("got %v", err)
	}
	if _, err := DialFromNode(t.Context(), struct{ Connector }{}, "store.inside:443"); !errors.Is(err, ErrNoForwarding) {
		t.Errorf("a connection that cannot do it: %v", err)
	}
}

// An address that does not answer is no fault of the node: the operations after it go on.
func TestDialFromNode_LimitOfTheCaller(t *testing.T) {
	asked, open := make(chan struct{}), make(chan struct{})
	node := dialNode(t, func(string) (string, error) {
		close(asked)
		<-open
		return "", errors.New("too late")
	})
	defer close(open)
	conn := Limit(t.Context(), node, time.Minute)
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-asked; cancel() }()
	if _, err := DialFromNode(ctx, conn, "store.inside:443"); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
	if out, err := conn.ExecuteCommand("id"); err != nil || out != "here" {
		t.Errorf("the next command: %q, %v", out, err)
	}
}

// The end of the run ends an attempt to connect.
func TestDialFromNode_EndOfTheRun(t *testing.T) {
	asked, open := make(chan struct{}), make(chan struct{})
	node := dialNode(t, func(string) (string, error) {
		close(asked)
		<-open
		return "", errors.New("too late")
	})
	defer close(open)
	run, stop := context.WithCancel(t.Context())
	defer stop()
	conn := Limit(run, node, time.Minute)
	go func() { <-asked; stop() }()
	if _, err := DialFromNode(t.Context(), conn, "store.inside:443"); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

func TestDialFromNode_Local(t *testing.T) {
	c, err := DialFromNode(t.Context(), NewLocalConnector(t.Context()), lineEcho(t))
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
}
