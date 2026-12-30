// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

//go:build windows && pwshlocal

package firewall

// The scripts for Windows with the PowerShell of this machine and stubs of the firewall
// cmdlets, so the firewall of this machine is neither asked nor changed:
//
//	go test -tags pwshlocal -run TestLocalClosePort -v ./internal/platform/firewall/

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// firewallStubs keep the one rule in the file rule.json.
const firewallStubs = `
$state = STATE
function Get-NetFirewallProfile { param($PolicyStore) if ($PolicyStore -ne 'ActiveStore') { throw 'another store' }
  Get-Content -Raw -LiteralPath "$state\profiles.json" | ConvertFrom-Json | ForEach-Object { $_ } }
function Get-NetFirewallRule { [CmdletBinding()] param($Name)
  if (Test-Path -LiteralPath "$state\broken") { throw 'the firewall service does not run' }
  if (-not (Test-Path -LiteralPath "$state\rule.json")) { Write-Error -Message 'no such rule' -Category ObjectNotFound; return }
  [pscustomobject]@{ Name = $Name } }
function New-NetFirewallRule { param($Name, $DisplayName, $Direction, $Action, $Protocol, $LocalPort, $Profile, $Enabled)
  if (Test-Path -LiteralPath "$state\rule.json") { throw 'the rule is there' }
  $PSBoundParameters | ConvertTo-Json | Set-Content -LiteralPath "$state\rule.json"; 'an object' }
function Set-NetFirewallRule { param($Name, $Direction, $Action, $Protocol, $LocalPort, $Profile, $Enabled)
  $PSBoundParameters | ConvertTo-Json | Set-Content -LiteralPath "$state\rule.json" }
function Remove-NetFirewallRule { param([Parameter(ValueFromPipeline)]$InputObject)
  process { if ($InputObject.Name -ne 'norca-restore') { throw 'another rule' }; Remove-Item -LiteralPath "$state\rule.json" } }
`

// stubbedNode runs the commands of the firewall with the stubs, and leaves out the others.
type stubbedNode struct {
	*connector.FakeConnector
	dir string
}

func (n *stubbedNode) rule(t *testing.T) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(n.dir, "rule.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var res map[string]any
	if err == nil {
		err = json.Unmarshal([]byte(strings.TrimPrefix(string(b), "\ufeff")), &res)
	}
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func TestLocalClosePort(t *testing.T) {
	n := &stubbedNode{connector.NewFakeConnector(), t.TempDir()}
	local := connector.NewLocalConnector(t.Context())
	n.Handler = func(cmd string) (string, error, bool) {
		if !strings.Contains(cmd, "NetFirewall") {
			return "", nil, true
		}
		out, err := local.ExecuteCommand(strings.Replace(firewallStubs, "STATE", connector.PSQuote(n.dir), 1) + cmd)
		if err == nil && strings.Contains(cmd, "Remove-NetFirewallRule") {
			delete(n.Files, closedFile(true))
		}
		return out, err, true
	}
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(n.dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const on = `{"Name": "Domain", "Enabled": "True", "AllowLocalFirewallRules": "NotConfigured"}`
	write("profiles.json", "["+on+"]")

	for _, port := range []int{4647, 4747, 4747} {
		if err := ClosePort(n, true, port); err != nil {
			t.Fatal(err)
		}
		if r := n.rule(t); r["LocalPort"] != float64(port) || r["Action"] != "Block" || r["Enabled"] != "True" || r["Name"] != "norca-restore" {
			t.Errorf("the rule: %v", r)
		}
	}
	for _, want := range []bool{true, false} {
		n.Files[closedFile(true)] = []byte("x")
		if removed, err := OpenPort(n, true); err != nil || removed != want || n.rule(t) != nil {
			t.Errorf("%v, %v, want %v; the rule: %v", removed, err, want, n.rule(t))
		}
	}

	for _, off := range []string{
		`{"Name": "Public", "Enabled": "False", "AllowLocalFirewallRules": "True"}`,
		`{"Name": "Public", "Enabled": "True", "AllowLocalFirewallRules": "False"}`,
	} {
		write("profiles.json", "["+on+","+off+"]")
		if err := ClosePort(n, true, 4647); !errors.Is(err, ErrPortNotClosed) || !strings.HasSuffix(err.Error(), "for the profile Public") {
			t.Errorf("got %v", err)
		}
		if r := n.rule(t); r != nil {
			t.Errorf("a rule that nothing uses: %v", r)
		}
	}

	// A service that does not answer is not a rule that is not there.
	write("profiles.json", "["+on+"]")
	write("broken", "")
	if err := ClosePort(n, true, 4647); err == nil || errors.Is(err, ErrPortNotClosed) {
		t.Errorf("got %v", err)
	}
	if _, err := OpenPort(n, true); err == nil {
		t.Error("nobody knows whether the rule is there")
	}
}
