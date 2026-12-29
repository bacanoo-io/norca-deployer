// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// deafConn is a node that stops to answer a command of "hang".
type deafConn struct {
	*FakeConnector
	closed chan struct{}
}

func newDeafConn() *deafConn {
	c := &deafConn{FakeConnector: NewFakeConnector(), closed: make(chan struct{})}
	c.Handler = func(cmd string) (string, error, bool) {
		if cmd != "hang" {
			return "ok", nil, true
		}
		<-c.closed
		return "", errors.New("closed"), true
	}
	return c
}

func (c *deafConn) Close() error { close(c.closed); return nil }

func TestLimit_NoAnswer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := Limit(t.Context(), newDeafConn(), time.Minute)
		if out, err := conn.ExecuteCommand("x"); out != "ok" || err != nil {
			t.Errorf("a node that answers: %q, %v", out, err)
		}
		if _, err := conn.ReadFile("/none"); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("a file that is not there: %v", err)
		}
		start := time.Now()
		if _, err := conn.ExecuteCommand("hang"); err == nil || !strings.Contains(err.Error(), "no answer within 1m0s") {
			t.Errorf("no answer: %v", err)
		}
		if _, err := conn.FileExists("/x"); !errors.Is(err, errNoAnswer) {
			t.Errorf("the next call: %v", err)
		}
		if d := time.Since(start); d != time.Minute {
			t.Errorf("both took %s", d)
		}
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	})
}

// The operations of one call share a limit, and none of them starts after it. The removal of
// what the call left on the node does not hold it up, but it runs.
func TestAsOne(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		node := newDeafConn()
		var mu sync.Mutex
		var ran []string
		handler := node.Handler
		node.Handler = func(cmd string) (string, error, bool) {
			mu.Lock()
			ran = append(ran, cmd)
			mu.Unlock()
			switch cmd {
			case "slow":
				time.Sleep(40 * time.Second)
			case "remove":
				time.Sleep(time.Second)
			}
			return handler(cmd)
		}
		conn := Preview(Limit(t.Context(), node, time.Minute))
		for range 2 { // each call has a limit of its own
			call := AsOne(conn)
			for _, cmd := range []string{"slow", "x"} {
				if out, err := Query(call, cmd); out != "ok" || err != nil {
					t.Errorf("%s: %q, %v", cmd, out, err)
				}
			}
		}

		start := time.Now()
		call := AsOne(conn)
		if _, err := Query(call, "slow"); err != nil {
			t.Error(err)
		}
		if _, err := Query(call, "slow"); !errors.Is(err, errNoAnswer) || !strings.HasSuffix(err.Error(), "no answer within 1m0s") {
			t.Errorf("the second operation: %v", err)
		}
		if d := time.Since(start); d != time.Minute {
			t.Errorf("both took %s", d)
		}
		_ = CleanupNode(call, "remove")
		for _, c := range []Connector{call, conn, AsOne(conn)} {
			if _, err := Query(c, "never"); !errors.Is(err, errNoAnswer) {
				t.Errorf("after it: %v", err)
			}
		}
		if d := time.Since(start); d != time.Minute {
			t.Errorf("with the removal it took %s", d)
		}
		synctest.Wait()
		mu.Lock()
		defer mu.Unlock()
		if n := len(ran); n == 0 || ran[n-1] != "remove" || slices.Contains(ran, "never") {
			t.Errorf("the node ran %q", ran)
		}
		time.Sleep(time.Minute) // the operation that was left behind ends
		if err := conn.Close(); err != nil {
			t.Error(err)
		}
	})
}

// A node that takes the removal and says nothing. The call failed for another reason before,
// so the removal has what is left of the limit.
func TestAsOne_Cleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		conn := Limit(t.Context(), newDeafConn(), time.Minute)
		start := time.Now()
		call := AsOne(conn)
		time.Sleep(20 * time.Second)
		if err := CleanupNode(call, "hang"); !errors.Is(err, errNoAnswer) {
			t.Errorf("the removal: %v", err)
		}
		if d := time.Since(start); d != time.Minute {
			t.Errorf("it took %s", d)
		}
		_ = conn.Close()
	})
	fake := NewFakeConnector()
	if AsOne(fake) != Connector(fake) {
		t.Error("a connection without a limit is not itself")
	}
}

// Close gives a removal that runs beside the rest a moment, as it takes a token from the
// node. A node that does not answer does not get more.
func TestAsOne_CloseAfterCleanup(t *testing.T) {
	for _, tt := range []struct{ takes, want time.Duration }{
		{time.Second, time.Second}, {time.Hour, removalGrace},
	} {
		synctest.Test(t, func(t *testing.T) {
			node := newDeafConn()
			handler := node.Handler
			removed, closed := false, false
			node.Handler = func(cmd string) (string, error, bool) {
				if cmd == "remove" {
					select {
					case <-time.After(tt.takes):
						removed = true
					case <-node.closed:
						closed = true
					}
				}
				return handler(cmd)
			}
			conn := Limit(t.Context(), node, time.Minute)
			call := AsOne(conn)
			if _, err := call.ExecuteCommand("hang"); !errors.Is(err, errNoAnswer) {
				t.Fatal(err)
			}
			_ = CleanupNode(call, "remove")
			start := time.Now()
			if err := conn.Close(); err != nil {
				t.Error(err)
			}
			if d := time.Since(start); d != tt.want {
				t.Errorf("Close took %s, want %s", d, tt.want)
			}
			synctest.Wait()
			if want := tt.takes == time.Second; removed != want || closed == want {
				t.Errorf("a removal of %s: removed %t, closed %t", tt.takes, removed, closed)
			}
		})
	}
}

// After an abort the calls end at once, and what must not stay on the node is
// removed all the same.
func TestLimit_Abort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := newDeafConn()
		ctx, cancel := context.WithCancel(t.Context())
		conn := Limit(ctx, inner, time.Hour)
		time.AfterFunc(time.Second, cancel)
		start := time.Now()
		if _, err := conn.ExecuteCommand("hang"); !errors.Is(err, context.Canceled) {
			t.Errorf("an abort: %v", err)
		}
		if _, err := conn.ReadFile("/x"); !errors.Is(err, context.Canceled) {
			t.Errorf("a call after the abort: %v", err)
		}
		if d := time.Since(start); d != time.Second {
			t.Errorf("the calls took %s", d)
		}
		if err := CleanupNode(conn, "rm"); err != nil {
			t.Errorf("the cleanup: %v", err)
		}
		_ = conn.Close()
	})
}

// slowEscalation is a connection whose SetEscalation takes a while.
type slowEscalation struct {
	*deafConn
	set []Escalation
}

var _ Escalator = (*slowEscalation)(nil)

func (c *slowEscalation) ExecuteAsUser(cmd string) (string, error) { return c.ExecuteCommand(cmd) }

func (c *slowEscalation) SetEscalation(esc Escalation) error {
	time.Sleep(time.Hour)
	c.set = append(c.set, esc)
	return nil
}

// SetEscalation changes the connection and asks no node, so it is never left
// behind. After an operation that was, it does not touch the connection.
func TestLimit_SetEscalation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := &slowEscalation{deafConn: newDeafConn()}
		conn := Limit(t.Context(), inner, time.Minute)
		if err := SetEscalation(conn, EscalationDoas); err != nil || !slices.Equal(inner.set, []Escalation{EscalationDoas}) {
			t.Errorf("error %v, set %q", err, inner.set)
		}
		if _, err := conn.ExecuteCommand("hang"); !errors.Is(err, errNoAnswer) {
			t.Errorf("no answer: %v", err)
		}
		if err := SetEscalation(conn, EscalationSudo); !errors.Is(err, errNoAnswer) || len(inner.set) != 1 {
			t.Errorf("after it: error %v, set %q", err, inner.set)
		}
		_ = conn.Close()
	})
	inner := &slowEscalation{deafConn: newDeafConn()}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := SetEscalation(Limit(ctx, inner, time.Minute), EscalationSudo); !errors.Is(err, context.Canceled) || len(inner.set) != 0 {
		t.Errorf("after an abort: error %v, set %q", err, inner.set)
	}
}

func TestLimited_LateConnectionIsClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		inner := newDeafConn()
		_, err := Limited(t.Context(), time.Second, func() (Connector, error) {
			time.Sleep(time.Minute)
			return inner, nil
		})
		if !errors.Is(err, errNoAnswer) {
			t.Errorf("a connection that takes too long: %v", err)
		}
		time.Sleep(time.Hour)
		select {
		case <-inner.closed:
		default:
			t.Error("the late connection was not closed")
		}
	})
}

// An operation that panics is an error of its node, and no end of the program.
func TestLimit_Panic(t *testing.T) {
	conn := &FakeConnector{Handler: func(string) (string, error, bool) { panic("boom") }}
	_, err := Limit(t.Context(), conn, time.Minute).ExecuteCommand("true")
	if !errors.Is(err, errPanic) || err.Error() != "a fault of norca-deployer: boom" {
		t.Errorf("got %v", err)
	}
}

// OfReading tells the errors of the reading from those of the node, also below the text
// of the step that failed.
func TestOfReading(t *testing.T) {
	deaf := newDeafConn()
	defer close(deaf.closed)
	_, late := Limit(t.Context(), deaf, time.Millisecond).ExecuteCommand("hang")
	_, unmarked := Preview(&FakeConnector{}).ExecuteCommand("x")
	panicked := func() error {
		_, err := await(t.Context(), time.Minute, func() (int, error) { panic("oh") }, nil)
		return err
	}()
	for _, tt := range []struct {
		name string
		err  error
		want bool
	}{
		{"no answer", late, true},
		{"a command without a mark", unmarked, true},
		{"a panic", panicked, true},
		{"an interrupt", context.Canceled, true},
		{"the end of the time", context.DeadlineExceeded, true},
		{"an error of the node", errors.New("exit status 1"), false},
		{"no error", nil, false},
	} {
		err := tt.err
		if err != nil {
			err = fmt.Errorf("service installation error: %w", err)
		}
		if got := OfReading(err); got != tt.want {
			t.Errorf("%s: %t for %v", tt.name, got, err)
		}
	}
}
