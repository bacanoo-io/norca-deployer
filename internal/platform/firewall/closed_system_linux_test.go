// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"os"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// ClosePort and OpenPort with the real programs of this machine, which must be a container that
// nothing else uses. Whether the port is closed can only be seen from another machine, so the
// test does one step and a script around it asks from a second container:
//
//	GOOS=linux CGO_ENABLED=0 go test -c -o DIR/firewall.test ./internal/platform/firewall
//	NORCA_TEST_CLOSED_PORT=close /w/firewall.test -test.v -test.run ClosedPortOnThisSystem
//	NORCA_TEST_CLOSED_PORT=open  /w/firewall.test -test.v -test.run ClosedPortOnThisSystem
func TestClosedPortOnThisSystem(t *testing.T) {
	conn := connector.NewLocalConnector(t.Context())
	switch step := os.Getenv("NORCA_TEST_CLOSED_PORT"); step {
	case "":
		t.Skip("NORCA_TEST_CLOSED_PORT is not set: this changes the firewall of the machine")
	case "close":
		if err := ClosePort(conn, false, 4647, testRestore); err != nil {
			t.Fatal(err)
		}
	case "open":
		removed, err := OpenPort(conn, false)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("a rule was there: %v", removed)
	default:
		t.Fatalf("unknown step %q", step)
	}
}
