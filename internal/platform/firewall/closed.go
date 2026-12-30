// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/scripts"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
)

// A server that is restored from a backup runs alone for a while, and until the restore is over
// no other agent may reach its RPC port: the servers and clients of the old cluster would join
// the new one, and take its empty state for the truth.
//
// The rule stands beside those of Configure, whatever program filters the node. It is a table of
// its own (nftables) or the first rule of INPUT (iptables), so a port that ufw, firewalld or the
// deployer opens is closed all the same. Connections of the machine to itself, also those to its
// cluster address, use the loopback interface and stay allowed.
//
// On Linux the rule is gone after a restart of the machine. It is gone too when something else
// empties the tables: a restart of nftables.service, and with iptables a reload of firewalld.

// ErrPortNotClosed says that the node answered, and has nothing that closes a port.
var ErrPortNotClosed = errors.New("no firewall program of the node can close the port")

const (
	closedTable = "inet norca_restore"
	closedChain = "NORCA-RESTORE"

	// closedPortFile says that a port of the node may be closed. It is there before the rule and
	// goes after it, so OpenPort finds the rule of a run that died, and asks the other nodes for
	// one file only.
	closedPortFile = "/var/lib/norca-deployer/closed-port"

	// The answers of the scripts: words, as the exit status of a program that refused is also
	// that of a connection that broke.
	portClosed  = "norca closed"
	portOpen    = "norca open"
	portRemoved = "norca removed"
)

func closedFile(windows bool) string {
	if windows {
		return scripts.WindowsDeployerDir + `\closed-port`
	}
	return closedPortFile
}

// closeScript closes a port on Linux. nftables works beside every other program, so it is first,
// and its one transaction leaves no moment with the port open. iptables gets each part only when
// it lacks it, for the same reason. A machine with an IPv6 address needs both programs of
// iptables, as the port would be open there.
const closeScript = `
if command -v nft >/dev/null 2>&1 && nft 'add table ` + closedTable + `; delete table ` + closedTable + `; add table ` + closedTable + `; ` +
	`add chain ` + closedTable + ` input { type filter hook input priority -10; policy accept; }; ` +
	`add rule ` + closedTable + ` input iifname != "lo" tcp dport PORT drop'; then
  echo '` + portClosed + `'
  exit 0
fi
drop='! -i lo -p tcp --dport PORT -j DROP'
is_first() {
  "$1" -w -S INPUT | { read -r policy; read -r first; [ "$first" = '-A INPUT -j ` + closedChain + `' ]; }
}
close_with() {
  command -v "$1" >/dev/null 2>&1 || { echo "there is no $1"; return 1; }
  "$1" -w -S ` + closedChain + ` >/dev/null 2>&1 || "$1" -w -N ` + closedChain + ` || return 1
  "$1" -w -C ` + closedChain + ` $drop 2>/dev/null || "$1" -w -A ` + closedChain + ` $drop || return 1
  is_first "$1" || "$1" -w -I INPUT 1 -j ` + closedChain + `
}
has_ipv6() {
  [ -r /proc/net/if_inet6 ] || return 1
  while read -r addr index prefix scope flags name; do
    [ "$name" = lo ] || return 0
  done </proc/net/if_inet6
  return 1
}
if close_with iptables; then
  if close_with ip6tables || ! has_ipv6; then
    echo '` + portClosed + `'
    exit 0
  fi
  echo 'the machine has an address of IPv6, where the port stays open'
fi
echo '` + portOpen + `'
`

// openScript removes what closeScript made, whichever program made it.
const openScript = `
removed=
if command -v nft >/dev/null 2>&1; then
  case "$(nft list tables 2>/dev/null)" in
  *'table ` + closedTable + `'*)
    nft 'delete table ` + closedTable + `' || exit 1
    removed=1 ;;
  esac
fi
for tool in iptables ip6tables; do
  command -v $tool >/dev/null 2>&1 && $tool -w -S ` + closedChain + ` >/dev/null 2>&1 || continue
  while $tool -w -D INPUT -j ` + closedChain + ` 2>/dev/null; do :; done
  $tool -w -F ` + closedChain + ` && $tool -w -X ` + closedChain + ` || exit 1
  removed=1
done
rm -f ` + closedPortFile + ` || exit 1
[ -z "$removed" ] || echo '` + portRemoved + `'
`

// closeScriptWindows closes a port on Windows, where a rule that blocks wins over those that
// allow. A firewall that is off, or that takes no rules of the machine, would have the rule and
// not use it. The rule outlives a restart of the machine there.
const closeScriptWindows = `
$off = @(Get-NetFirewallProfile -PolicyStore ActiveStore | Where-Object { $_.Enabled -ne 'True' -or $_.AllowLocalFirewallRules -eq 'False' })
if ($off.Count) {
  '` + portOpen + `: the firewall is off, or takes no rules of the machine, for the profile ' + ($off.Name -join ', ')
} else {
  $rule = @{ Name = 'norca-restore'; Direction = 'Inbound'; Action = 'Block'; Protocol = 'TCP'; LocalPort = PORT; Profile = 'Any'; Enabled = 'True' }
  try {
    Get-NetFirewallRule -Name $rule.Name -ErrorAction Stop | Out-Null
    Set-NetFirewallRule @rule
  } catch {
    if ($_.CategoryInfo.Category -ne 'ObjectNotFound') { throw }
    New-NetFirewallRule -DisplayName 'Norca restore' @rule | Out-Null
  }
  '` + portClosed + `'
}
`

const openScriptWindows = `
try {
  Get-NetFirewallRule -Name 'norca-restore' -ErrorAction Stop | Remove-NetFirewallRule
  '` + portRemoved + `'
} catch {
  if ($_.CategoryInfo.Category -ne 'ObjectNotFound') { throw }
}
if (Test-Path -LiteralPath FILE) { Remove-Item -Force -LiteralPath FILE }
`

// ClosePort closes a TCP port of the node to everybody but the node itself, until OpenPort. A
// port that is closed already stays closed. When the node has nothing that closes it, the error
// is ErrPortNotClosed and nothing is left on the node; after another error the port may be
// closed or not.
func ClosePort(conn connector.Connector, windows bool, port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("%d is no port", port)
	}
	file := closedFile(windows)
	if err := conn.MkdirAll(connector.RemoteDir(file), 0o700); err != nil {
		return fmt.Errorf("the port %d is not closed: %w", port, err)
	}
	note := fmt.Sprintf("written by norca-deployer: a restore closed the port %d, and the next apply opens it\n", port)
	if err := conn.CopyFile(strings.NewReader(note), file, 0o600); err != nil {
		return fmt.Errorf("the port %d is not closed: %w", port, err)
	}
	script := closeScript
	if windows {
		script = closeScriptWindows
		if err := windowsdir.SetOwner(conn, file); err != nil {
			return fmt.Errorf("the port %d is not closed: %w", port, err)
		}
	}
	out, err := connector.Change(conn, fmt.Sprintf("firewall: the port %d is closed", port),
		strings.ReplaceAll(script, "PORT", strconv.Itoa(port)))
	switch {
	case err == nil && strings.Contains(out, portClosed):
		return nil
	case err == nil && strings.Contains(out, portOpen):
		if _, err := OpenPort(conn, windows); err != nil {
			return fmt.Errorf("the port %d is not closed, and a part of the rule is left: %w", port, err)
		}
		why := strings.Join(strings.Fields(strings.Replace(out, portOpen, "", 1)), " ")
		return fmt.Errorf("%w %d: %s", ErrPortNotClosed, port, strings.Trim(why, ": "))
	case err == nil:
		err = errors.New("the node gave no answer")
	}
	return fmt.Errorf("the port %d may be open: %w (output: %s)", port, err, strings.TrimSpace(out))
}

// OpenPort takes the rule of ClosePort away. removed is false when the node has none. A preview
// records it, and does not ask whether a restart of the machine took the rule already.
func OpenPort(conn connector.Connector, windows bool) (removed bool, err error) {
	file := closedFile(windows)
	there, err := conn.FileExists(file)
	if err != nil {
		return false, fmt.Errorf("the node was asked for a port that a restore closed: %w", err)
	}
	if !there {
		return false, nil
	}
	script := openScript
	if windows {
		script = strings.ReplaceAll(openScriptWindows, "FILE", connector.PSQuote(file))
	}
	out, err := connector.Change(conn, "firewall: the port that a restore closed is open again", script)
	if err != nil {
		return false, fmt.Errorf("the port that a restore closed stays closed: %w (output: %s)", err, strings.TrimSpace(out))
	}
	_, preview := conn.(*connector.PreviewConn)
	return preview || strings.Contains(out, portRemoved), nil
}
