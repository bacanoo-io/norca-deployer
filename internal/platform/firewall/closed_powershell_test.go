// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

// The scripts for Windows with the PowerShell of this machine, also the one for Linux, and stubs
// of the firewall cmdlets: the firewall of this machine is neither asked nor changed.

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// firewallStubs keep the one rule in the file rule.json. A file "refuse Set" makes the cmdlet
// that changes the rule fail, and so on. As with the real cmdlets, such an error does not end a
// script that does not ask for it.
const firewallStubs = `
$state = STATE
function Test-Refused($what) { Test-Path -LiteralPath "$state/refuse $what" }
function Get-NetFirewallProfile { param($PolicyStore) if ($PolicyStore -ne 'ActiveStore') { throw 'another store' }
  Get-Content -Raw -LiteralPath "$state/profiles.json" | ConvertFrom-Json | ForEach-Object { $_ } }
function Get-NetFirewallRule { [CmdletBinding()] param($Name)
  if (Test-Refused Get) { Write-Error 'the firewall service does not run'; return }
  if (-not (Test-Path -LiteralPath "$state/rule.json")) { Write-Error -Message 'no such rule' -Category ObjectNotFound; return }
  [pscustomobject]@{ Name = $Name } }
function New-NetFirewallRule { [CmdletBinding()] param($Name, $DisplayName, $Direction, $Action, $Protocol, $LocalPort, $Profile, $Enabled)
  if (Test-Refused New) { Write-Error 'New is refused'; return }
  if (Test-Path -LiteralPath "$state/rule.json") { throw 'the rule is there' }
  $PSBoundParameters | ConvertTo-Json | Set-Content -LiteralPath "$state/rule.json"; 'an object' }
function Set-NetFirewallRule { [CmdletBinding()] param($Name, $Direction, $Action, $Protocol, $LocalPort, $Profile, $Enabled)
  if (Test-Refused Set) { Write-Error 'Set is refused'; return }
  $PSBoundParameters | ConvertTo-Json | Set-Content -LiteralPath "$state/rule.json" }
function Remove-NetFirewallRule { [CmdletBinding()] param([Parameter(ValueFromPipeline)]$InputObject)
  process { if (Test-Refused Remove) { Write-Error 'Remove is refused'; return }
    if ($InputObject.Name -ne 'norca-restore') { throw 'another rule' }
    if (-not (Test-Refused nothing)) { Remove-Item -LiteralPath "$state/rule.json" } } }
`

// stubbedNode runs the commands of the firewall with the stubs, and leaves out the others.
type stubbedNode struct {
	*connector.FakeConnector
	t   *testing.T
	dir string
}

func newStubbedNode(t *testing.T) *stubbedNode {
	t.Helper()
	var shell string
	for _, name := range []string{"powershell.exe", "pwsh"} {
		if p, err := exec.LookPath(name); err == nil {
			shell = p
			break
		}
	}
	if shell == "" {
		t.Skip("PowerShell is not installed")
	}
	n := &stubbedNode{connector.NewFakeConnector(), t, t.TempDir()}
	marker := filepath.Join(n.dir, "marker")
	n.Handler = func(cmd string) (string, error, bool) {
		if !strings.Contains(cmd, "NetFirewall") {
			return "", nil, true
		}
		stubs := strings.Replace(firewallStubs, "STATE", connector.PSQuote(n.dir), 1)
		cmd = strings.ReplaceAll(cmd, connector.PSQuote(closedFile(true)), connector.PSQuote(marker))
		n.write("marker", "x")
		out, err := exec.CommandContext(t.Context(), shell, "-NoProfile", "-NonInteractive", "-Command", stubs+cmd).CombinedOutput()
		if !n.has("marker") {
			delete(n.Files, closedFile(true))
		}
		return string(out), err, true
	}
	n.profiles(profileOn)
	return n
}

const profileOn = `{"Name": "Domain", "Enabled": "True", "AllowLocalFirewallRules": "NotConfigured"}`

func (n *stubbedNode) profiles(all ...string) {
	n.t.Helper()
	n.write("profiles.json", "["+strings.Join(all, ",")+"]")
}

func (n *stubbedNode) write(name, content string) {
	n.t.Helper()
	if err := os.WriteFile(filepath.Join(n.dir, name), []byte(content), 0o600); err != nil {
		n.t.Fatal(err)
	}
}

func (n *stubbedNode) forget(name string) { _ = os.Remove(filepath.Join(n.dir, name)) }

func (n *stubbedNode) has(name string) bool {
	_, err := os.Stat(filepath.Join(n.dir, name))
	return err == nil
}

func (n *stubbedNode) rule() map[string]any {
	n.t.Helper()
	b, err := os.ReadFile(filepath.Join(n.dir, "rule.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	var res map[string]any
	if err == nil {
		err = json.Unmarshal([]byte(strings.TrimPrefix(string(b), "\ufeff")), &res)
	}
	if err != nil {
		n.t.Fatal(err)
	}
	return res
}

func TestClosePort_PowerShell(t *testing.T) {
	t.Parallel()
	n := newStubbedNode(t)
	for _, port := range []int{4647, 4747} {
		if err := ClosePort(n, true, port, testRestore); err != nil {
			t.Fatal(err)
		}
		if r := n.rule(); r["LocalPort"] != float64(port) || r["Action"] != "Block" || r["Enabled"] != "True" || r["Name"] != "norca-restore" {
			t.Errorf("the rule: %v", r)
		}
	}
	// A rule that is there and cannot be changed may be one for another port.
	n.write("refuse Set", "")
	if err := ClosePort(n, true, 4647, testRestore); err == nil || errors.Is(err, ErrPortNotClosed) || !strings.Contains(err.Error(), "Set is refused") {
		t.Errorf("got %v", err)
	}
	n.forget("refuse Set")
	for _, want := range []bool{true, false} {
		n.Files[closedFile(true)] = []byte(closedText)
		if removed, err := OpenPort(n, true); err != nil || removed != want || n.rule() != nil || len(n.Files) != 0 {
			t.Errorf("%v, %v, want %v; the rule: %v, the files: %v", removed, err, want, n.rule(), n.Files)
		}
	}
}

func TestClosePort_PowerShellRefused(t *testing.T) {
	t.Parallel()
	n := newStubbedNode(t)
	n.write("refuse New", "")
	if err := ClosePort(n, true, 4647, testRestore); err == nil || errors.Is(err, ErrPortNotClosed) || !strings.Contains(err.Error(), "New is refused") {
		t.Errorf("got %v", err)
	}
}

func TestClosePort_PowerShellOff(t *testing.T) {
	for name, off := range map[string]string{
		"off":              `{"Name": "Public", "Enabled": "False", "AllowLocalFirewallRules": "True"}`,
		"no rules of ours": `{"Name": "Public", "Enabled": "True", "AllowLocalFirewallRules": "False"}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newStubbedNode(t)
			n.profiles(profileOn, off)
			if err := ClosePort(n, true, 4647, testRestore); !errors.Is(err, ErrPortNotClosed) || !strings.HasSuffix(err.Error(), "for the profile Public") {
				t.Errorf("got %v", err)
			}
			if r := n.rule(); r != nil || len(n.Files) != 0 {
				t.Errorf("a rule that nothing uses: %v, %v", r, n.Files)
			}
		})
	}
}

// A service that does not answer, or a node without the cmdlets, is not a rule that is not there.
func TestOpenPort_PowerShellNobodyKnows(t *testing.T) {
	for refuse, says := range map[string]string{
		"refuse Get":     "service does not run",
		"refuse Remove":  "Remove is refused",
		"refuse nothing": "still there",
		"no cmdlets":     "Get-NetFirewallRule",
	} {
		t.Run(refuse, func(t *testing.T) {
			t.Parallel()
			n := newStubbedNode(t)
			if err := ClosePort(n, true, 4647, testRestore); err != nil {
				t.Fatal(err)
			}
			n.write(refuse, "")
			if refuse == "no cmdlets" {
				run := n.Handler
				n.Handler = func(cmd string) (string, error, bool) {
					return run("Remove-Item function:Get-NetFirewallRule\n$PSModuleAutoLoadingPreference = 'None'\n" + cmd)
				}
			}
			removed, err := OpenPort(n, true)
			if err == nil || removed || !strings.Contains(err.Error(), says) {
				t.Errorf("got %v, %v", removed, err)
			}
			if _, ok := n.Files[closedFile(true)]; !ok || n.rule() == nil {
				t.Error("no later run looks for the rule")
			}
			if err := ClosePort(n, true, 4647, testRestore); (err == nil) != (refuse == "refuse Remove" || refuse == "refuse nothing") {
				t.Errorf("it is closed again: %v", err)
			}
		})
	}
}
