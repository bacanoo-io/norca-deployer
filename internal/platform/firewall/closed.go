// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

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
// deployer opened before is closed all the same. Connections of the machine to itself, also those
// to its cluster address, use the loopback interface and stay allowed.
//
// With nftables a rule that comes later opens nothing, as a packet has to pass each table. With
// iptables the first rule that fits decides: one that the deployer, firewalld or a person puts
// before ours opens the port again. On Linux the rule is also gone after a restart of the machine,
// and when something empties the tables: a restart of nftables.service, and with iptables a reload
// of firewalld. So while the firewall of the node can change, no agent may run there, and
// ClosePort comes right before each start of the agent. It puts the rule back into the first place.

// ErrPortNotClosed says that the node answered, and has nothing that closes a port.
var ErrPortNotClosed = errors.New("no firewall program of the node can close the port")

const (
	closedTable = "inet norca_restore"
	closedChain = "NORCA-RESTORE"

	// closedPortFile says that a port of the node may be closed, and by which programs. It is
	// there before the rule and goes after it, so OpenPort finds the rule of a run that died, and
	// asks the other nodes for one file only.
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

// answers asks a program of iptables, and says how it waits for the lock of the tables: at most
// a minute, or without an end when it is an old version that takes no number.
const answers = `
answers() {
  lock='-w 60'
  why=$("$1" $lock -S INPUT 2>&1 >/dev/null) && return 0
  [ $? = 2 ] || { echo "$why"; return 1; }
  lock=-w
  "$1" $lock -S INPUT >/dev/null
}`

// closeScript closes a port on Linux. nftables works beside every other program, so it is first,
// and its one transaction leaves no moment with the port open. iptables gets each part only when
// it lacks it, for the same reason. A machine with an IPv6 address needs both programs of
// iptables, as the port would be open there.
//
// USED are the programs that an earlier run used. A program is used when it answers a question,
// and it is in the file before it gets a rule: OpenPort asks those in the file, and each of them
// must be able to answer.
const closeScript = answers + `
used='USED'
uses() {
  case " $used " in *" $1 "*) return 0 ;; esac
  echo "program $1" >>` + closedPortFile + ` || exit 1
  used="$used $1"
}
if command -v nft >/dev/null 2>&1 && nft list tables >/dev/null && uses nft && nft 'add table ` + closedTable + `; delete table ` + closedTable + `; add table ` + closedTable + `; ` +
	`add chain ` + closedTable + ` input { type filter hook input priority -10; policy accept; }; ` +
	`add rule ` + closedTable + ` input iifname != "lo" tcp dport PORT drop'; then
  echo '` + portClosed + `'
  exit 0
fi
drop='! -i lo -p tcp --dport PORT -j DROP'
is_first() {
  "$1" $lock -S INPUT | { read -r policy; read -r first; [ "$first" = '-A INPUT -j ` + closedChain + `' ]; }
}
close_with() {
  command -v "$1" >/dev/null 2>&1 || { echo "there is no $1"; return 1; }
  answers "$1" && uses "$1" || return 1
  "$1" $lock -S ` + closedChain + ` >/dev/null 2>&1 || "$1" $lock -N ` + closedChain + ` || return 1
  "$1" $lock -C ` + closedChain + ` $drop 2>/dev/null || "$1" $lock -A ` + closedChain + ` $drop || return 1
  is_first "$1" || "$1" $lock -I INPUT 1 -j ` + closedChain + `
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

// openScript removes the rules of USED, the programs that closed the port. A program that is gone
// or gives no answer is not one without a rule: the file stays then, for the next run.
const openScript = answers + `
removed=
rules() {
  if [ "$1" = nft ]; then nft list tables; else "$1" $lock -S; fi
}
take_away() {
  if [ "$1" = nft ]; then
    nft 'delete table ` + closedTable + `'
    return
  fi
  while "$1" $lock -D INPUT -j ` + closedChain + ` 2>/dev/null; do :; done
  "$1" $lock -F ` + closedChain + ` && "$1" $lock -X ` + closedChain + `
}
for tool in USED; do
  command -v $tool >/dev/null 2>&1 || { echo "the rule was made with $tool, which is not on the node any more"; exit 1; }
  [ $tool = nft ] || answers $tool || exit 1
  all=$(rules $tool) || exit 1
  case "$all" in *'table ` + closedTable + `'*|*` + closedChain + `*) ;; *) continue ;; esac
  take_away $tool || exit 1
  all=$(rules $tool) || exit 1
  case "$all" in *'table ` + closedTable + `'*|*` + closedChain + `*) echo "the rule of $tool is still there"; exit 1 ;; esac
  removed=1
done
rm -f ` + closedPortFile + ` || exit 1
[ -z "$removed" ] || echo '` + portRemoved + `'
`

// findRule asks for the rule on Windows. A node without the cmdlets says ObjectNotFound too.
const findRule = `
function Find-Rule {
  try { Get-NetFirewallRule -Name 'norca-restore' -ErrorAction Stop } catch {
    if ($_.CategoryInfo.Category -ne 'ObjectNotFound' -or $_.Exception -is [Management.Automation.CommandNotFoundException]) { throw }
  }
}`

// closeScriptWindows closes a port on Windows, where a rule that blocks wins over those that
// allow. A firewall that is off, or that takes no rules of the machine, would have the rule and
// not use it. The rule outlives a restart of the machine there.
const closeScriptWindows = findRule + `
$off = @(Get-NetFirewallProfile -PolicyStore ActiveStore | Where-Object { $_.Enabled -ne 'True' -or $_.AllowLocalFirewallRules -eq 'False' })
if ($off.Count) {
  '` + portOpen + `: the firewall is off, or takes no rules of the machine, for the profile ' + ($off.Name -join ', ')
} else {
  $rule = @{ Name = 'norca-restore'; Direction = 'Inbound'; Action = 'Block'; Protocol = 'TCP'; LocalPort = PORT; Profile = 'Any'; Enabled = 'True'; ErrorAction = 'Stop' }
  if (Find-Rule) { Set-NetFirewallRule @rule } else { New-NetFirewallRule -DisplayName 'Norca restore' @rule | Out-Null }
  '` + portClosed + `'
}
`

const openScriptWindows = findRule + `
$rule = Find-Rule
if ($rule) {
  $rule | Remove-NetFirewallRule -ErrorAction Stop
  if (Find-Rule) { throw 'the rule norca-restore is still there' }
}
if (Test-Path -LiteralPath FILE) { Remove-Item -Force -LiteralPath FILE }
if ($rule) { '` + portRemoved + `' }
`

// Restore names the restore that closes a port. The node keeps it, for the machines of other
// operators and for the daemon: only one directory has the state of the restore.
type Restore struct {
	ID, Region string
	// Since is when the restore began.
	Since time.Time
}

func (r Restore) String() string {
	return fmt.Sprintf("the restore %s of the region %s, which began on %s", r.ID, r.Region, r.Since.UTC().Format("2006-01-02 15:04 MST"))
}

// Closed is what a node knows about its closed port.
type Closed struct {
	Restore
	Port int
	// programs made the rule on Linux.
	programs []string
	windows  bool
}

// closedNote is the first line of the file.
const closedNote = "# written by norca-deployer: a restore closed this port"

func (c *Closed) text() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\nrestore %s\nregion %s\nsince %s\nport %d\n", closedNote, c.ID, c.Region, c.Since.UTC().Format(time.RFC3339), c.Port)
	for _, p := range c.programs {
		fmt.Fprintf(&b, "program %s\n", p)
	}
	return b.String()
}

func parseClosed(text string) (*Closed, error) {
	c := &Closed{}
	for line := range strings.Lines(text) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		var err error
		switch key {
		case "restore":
			c.ID = value
		case "region":
			c.Region = value
		case "since":
			c.Since, err = time.Parse(time.RFC3339, value)
		case "port":
			c.Port, err = strconv.Atoi(value)
		case "program":
			// The name goes into a script.
			if !slices.Contains([]string{"nft", "iptables", "ip6tables"}, value) {
				err = fmt.Errorf("no program %q", value)
			}
			c.programs = append(c.programs, value)
		}
		if err != nil {
			return nil, err
		}
	}
	if c.ID == "" || c.Region == "" || c.Since.IsZero() || c.Port == 0 {
		return nil, errors.New("a part of it is missing")
	}
	return c, nil
}

// SafeOrder is when a person may leave out the first two commands of ByHand. The file on the node
// does not say how far the restore came: it goes away in the step that lets the others in.
const SafeOrder = "The first two keep the clients away from a server without the state of the backup, whose tasks would stop. " +
	"Leave them out only if the restore had reached step 10, so that other servers have joined this one (norca server members)"

// OwnDisk is what a person does when the data directory cannot be moved.
const OwnDisk = "If the data directory is a disk of its own, it cannot be moved. Then move its content into another directory in place of that, and go on"

// ByHand are the commands with which a person ends the restore on the node, in their order. The
// server can run with an empty state, and the clients come as soon as the port is open. So its
// agent stops first (stop is the command), and its data directory goes out of the way.
func (c *Closed) ByHand(stop, dataDir string) []string {
	aside := dataDir + ".restore-" + c.ID
	if c.windows {
		return []string{stop, "Move-Item -LiteralPath " + connector.PSQuote(dataDir) + " -Destination " + connector.PSQuote(aside) + " -ErrorAction Stop",
			"Remove-NetFirewallRule -Name norca-restore", "Remove-Item " + connector.PSQuote(closedFile(true))}
	}
	res := []string{stop, "mv " + connector.ShellQuote(dataDir) + " " + connector.ShellQuote(aside)}
	for _, p := range c.programs {
		if p == "nft" {
			res = append(res, "nft delete table "+closedTable)
			continue
		}
		res = append(res, p+" -D INPUT -j "+closedChain, p+" -F "+closedChain, p+" -X "+closedChain)
	}
	return append(res, "rm "+closedPortFile)
}

// EndByHand tells a person to run the commands of ByHand, for an error.
func (c *Closed) EndByHand(stop, dataDir string) string {
	return fmt.Sprintf("run these commands on the server as an administrator, each one only when the one before succeeded:\n    %s\n  %s.\n  %s.\n"+
		"  If you moved the data directory away, begin a new restore then",
		strings.Join(c.ByHand(stop, dataDir), "\n    "), OwnDisk, SafeOrder)
}

// ReadClosed asks a node for the port that a restore closed. It is nil when there is none.
func ReadClosed(conn connector.Connector, windows bool) (*Closed, error) {
	file := closedFile(windows)
	there, err := conn.FileExists(file)
	if err != nil {
		return nil, fmt.Errorf("the node was asked for a port that a restore closed: %w", err)
	}
	if !there {
		return nil, nil
	}
	text, err := conn.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("the node was asked for a port that a restore closed: %w", err)
	}
	c, err := parseClosed(string(text))
	if err != nil {
		rule := "the rules with the name " + closedChain + " or " + closedTable
		if windows {
			rule = "the rule norca-restore"
		}
		return nil, fmt.Errorf("a restore closed a port of the node, and its file %s is damaged: %w. "+
			"To end that restore by hand, do this in this order: stop the agent of the node, move its data directory away, take away %s of the firewall, and remove the file. "+
			"%s. %s", file, err, rule, OwnDisk, SafeOrder)
	}
	c.windows = windows
	return c, nil
}

// ClosePort closes a TCP port of the node to everybody but the node itself, until OpenPort. A
// port that is closed already stays closed. When the node has nothing that closes it, the error
// is ErrPortNotClosed and nothing is left on the node; after another error the port may be
// closed or not. Another restore that closed a port of the node is an error too.
func ClosePort(conn connector.Connector, windows bool, port int, restore Restore) error {
	c, err := NotePort(conn, windows, port, restore)
	if err != nil {
		return err
	}
	script := strings.ReplaceAll(closeScript, "USED", strings.Join(c.programs, " "))
	if windows {
		script = closeScriptWindows
	}
	out, err := connector.Change(conn, fmt.Sprintf("firewall: the port %d is closed", port),
		strings.ReplaceAll(script, "PORT", strconv.Itoa(port)))
	switch {
	case err == nil && strings.Contains(out, portClosed):
		return nil
	case err == nil && strings.Contains(out, portOpen):
		if _, err := OpenPort(conn, windows); err != nil {
			return fmt.Errorf("the port %d is not closed, and a part of the rule may be left: %w", port, err)
		}
		why := strings.Join(strings.Fields(strings.Replace(out, portOpen, "", 1)), " ")
		return fmt.Errorf("%w %d: %s", ErrPortNotClosed, port, strings.Trim(why, ": "))
	case err == nil:
		err = errors.New("the node gave no answer")
	}
	return fmt.Errorf("the port %d may be open: %w (output: %s)", port, err, strings.TrimSpace(out))
}

// NotePort writes the file of a closed port to the node and closes nothing. It is for a port that
// somebody closed in another way: the file says which restore the server belongs to. The programs
// that made a rule in an earlier run stay in it.
func NotePort(conn connector.Connector, windows bool, port int, restore Restore) (*Closed, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("%d is no port", port)
	}
	open := func(err error) (*Closed, error) { return nil, fmt.Errorf("the port %d is not closed: %w", port, err) }
	file := closedFile(windows)
	c := &Closed{Restore: restore, Port: port}
	if _, err := parseClosed(c.text()); err != nil || strings.ContainsAny(c.ID+c.Region, " \r\n") {
		return open(errors.New("the restore has no ID, no region or no time"))
	}
	// The programs of an earlier run can still have a rule.
	switch before, err := ReadClosed(conn, windows); {
	case err != nil:
		return open(err)
	case before != nil && before.ID != restore.ID:
		return open(fmt.Errorf("%s, closed a port of the node already", before.Restore))
	case before != nil:
		c.programs = before.programs
	}
	if err := conn.MkdirAll(connector.RemoteDir(file), 0o700); err != nil {
		return open(err)
	}
	if err := conn.CopyFile(strings.NewReader(c.text()), file, 0o600); err != nil {
		return open(err)
	}
	if windows {
		if err := windowsdir.SetOwner(conn, file); err != nil {
			return open(err)
		}
	}
	return c, nil
}

// OpenPort takes the rule of ClosePort away. removed is false when the node has none. Without an
// error, each program that closed the port was asked and has no rule any more. A preview records
// it, and does not ask whether a restart of the machine took the rule already.
func OpenPort(conn connector.Connector, windows bool) (removed bool, err error) {
	c, err := ReadClosed(conn, windows)
	if c == nil {
		return false, err
	}
	script := strings.ReplaceAll(openScript, "USED", strings.Join(c.programs, " "))
	if windows {
		script = strings.ReplaceAll(openScriptWindows, "FILE", connector.PSQuote(closedFile(true)))
	}
	out, err := connector.Change(conn, "firewall: the port that a restore closed is open again", script)
	if err != nil {
		return false, fmt.Errorf("the port %d that a restore closed may still be closed: %w (output: %s)", c.Port, err, strings.TrimSpace(out))
	}
	_, preview := conn.(*connector.PreviewConn)
	return preview || strings.Contains(out, portRemoved), nil
}
