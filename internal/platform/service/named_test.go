// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"errors"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
)

type shellConn struct {
	connector.Connector

	run func(cmd string) (string, error)
}

func (c shellConn) ExecuteCommand(cmd string) (string, error) { return c.run(cmd) }

// The commands run in real shells, with stubs of the programs that print their arguments.
func TestNamed(t *testing.T) {
	bin := shelltest.Commands(t, map[string]string{
		"systemctl":  `[ "$1 $2" = "cat --" ] && { [ "$3" = "a b" ]; exit; }; printf '%s|' "$@"; [ "$3" != bad ]`,
		"rc-service": `[ "$1" = --exists ] && { [ "$2" = "a b" ]; exit; }; printf '%s|' "$@"; [ "$2" != bad ]`,
	})
	shelltest.Each(t, func(t *testing.T, shell []string) {
		out := ""
		conn := shellConn{run: func(cmd string) (string, error) {
			got, err := shelltest.Run(t, shell, bin, cmd)
			out = got
			return got, err
		}}
		for init, want := range map[host.Init]string{host.InitSystemd: "try-restart|--|a b|", host.InitOpenRC: "--ifstarted|a b|restart|"} {
			for name, there := range map[string]bool{"a b": true, "other": false} {
				if got, err := NamedExists(conn, init, name); err != nil || got != there {
					t.Errorf("%s: %s: got %t, %v", init, name, got, err)
				}
			}
			if err := RestartNamed(conn, init, "a b"); err != nil || out != want {
				t.Errorf("%s: got %q, %v, want %q", init, out, err, want)
			}
			if err := RestartNamed(conn, init, "bad"); err == nil || !strings.Contains(err.Error(), "the service bad did not restart") {
				t.Errorf("%s: got the error %v", init, err)
			}
		}
	})
}

func TestNamed_Windows(t *testing.T) {
	conn := connector.NewFakeConnector()
	var last string
	answer, failed := "norca yes\r\n", error(nil)
	conn.Handler = func(cmd string) (string, error, bool) { last = cmd; return answer, failed, true }
	if there, err := NamedExists(conn, host.InitWindows, "it's"); err != nil || !there {
		t.Errorf("got %t, %v", there, err)
	}
	if err := RestartNamed(conn, host.InitWindows, "it's"); err != nil || !strings.Contains(last, "$_.Name -eq 'it''s'") {
		t.Errorf("got %q, %v", last, err)
	}
	answer = "norca no"
	if there, err := NamedExists(conn, host.InitWindows, "x"); err != nil || there {
		t.Errorf("got %t, %v", there, err)
	}
	answer = ""
	if _, err := NamedExists(conn, host.InitWindows, "x"); err == nil {
		t.Error("no answer is no error")
	}
	failed = errors.New("lost")
	if _, err := NamedExists(conn, host.InitWindows, "x"); err == nil {
		t.Error("a lost connection is no error")
	}
}

func TestNamed_UnknownInit(t *testing.T) {
	conn := connector.NewFakeConnector()
	if _, err := NamedExists(conn, "", "x"); err == nil {
		t.Error("no error")
	}
	if err := RestartNamed(conn, "", "x"); err == nil || len(conn.Commands) != 0 {
		t.Errorf("got %v and the commands %q", err, conn.Commands)
	}
}
