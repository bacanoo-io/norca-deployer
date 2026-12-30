// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package firewall

import (
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/scripts"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
)

// testRestore is the restore of the tests, and closedText the start of its file on a node.
var testRestore = Restore{ID: "0a1b2c3d", Region: "eu-1", Since: time.Date(2026, 12, 30, 9, 15, 0, 0, time.UTC)}

const closedText = "restore 0a1b2c3d\nregion eu-1\nsince 2026-12-30T09:15:00Z\nport 4647\n"

// closeNode is a Linux node whose commands run in a shell of this machine, with stubs of the
// firewall programs only: those of this machine are not on the PATH.
type closeNode struct {
	*connector.FakeConnector
	t *testing.T
	// dir has the state of the stubs, the file of the deployer and the list of IPv6 addresses.
	dir, bin string
	shell    []string
}

// nftStub keeps the transaction that made the table. The file "refuse nft" makes it fail, and
// "refuse nft delete" one of its commands.
const nftStub = `
if [ -e "$ST/refuse nft" ] || [ -e "$ST/refuse nft ${1%% *}" ]; then
  echo "Error: Could not process rule: Operation not supported" >&2; exit 1
fi
[ "$#" != 1 ] || echo "$1" >>"$ST/nft.log"
case "$*" in
"list tables") echo "table inet norca"; [ ! -e "$ST/nft" ] || echo "table inet norca_restore" ;;
"delete table inet norca_restore") [ -e "$ST/stays nft" ] || rm "$ST/nft" ;;
"add table inet norca_restore; "*) echo "$1" >"$ST/nft" ;;
*) echo "not known: $*" >&2; exit 1 ;;
esac`

// iptablesStub has the chains as files with a rule per line, and refuses what iptables refuses.
// The file "refuse iptables" makes it fail, and "refuse iptables -F" one of its commands. The lock
// of the tables may take a minute, or with "old iptables", which knows no number, without an end.
const iptablesStub = `
me=${0##*/}
[ "$1" = -w ] || { echo "$me: the lock is held" >&2; exit 4; }
if [ -e "$ST/old $me" ]; then
  [ "$2" != 60 ] || { echo "Bad argument '60'" >&2; exit 2; }
else
  [ "$2" = 60 ] || { echo "$me: waits for the lock for ever" >&2; exit 4; }
  shift
fi
if [ -e "$ST/refuse $me" ] || [ -e "$ST/refuse $me $2" ]; then echo "$me: no table" >&2; exit 3; fi
op=$2 chain=${3:-}; shift; [ "$#" = 1 ] || shift; shift
echo "$op" >>"$ST/$me.log"
if [ -z "$chain" ]; then
  [ "$op" = -S ] || exit 2
  echo "-P INPUT DROP"
  for f in "$ST/$me".*; do
    chain=${f#"$ST/$me."}
    case "$chain" in log|'*') ;; INPUT) while read -r l; do echo "-A INPUT $l"; done <"$f" ;; *) echo "-N $chain" ;; esac
  done
  exit 0
fi
f="$ST/$me.$chain"
[ "$chain" != INPUT ] || [ -e "$f" ] || : >"$f"
[ "$op" = -N ] || [ -e "$f" ] || { echo "$me: No chain/target/match by that name." >&2; exit 1; }
case "$op" in
-S) if [ "$chain" = INPUT ]; then echo "-P INPUT DROP"; else echo "-N $chain"; fi
    while read -r l; do echo "-A $chain $l"; done <"$f" ;;
-N) [ ! -e "$f" ] && : >"$f" ;;
-C) grep -qxF -- "$*" "$f" ;;
-A) echo "$*" >>"$f" ;;
-I) [ "$1" = 1 ] || exit 2; shift; { echo "$*"; cat "$f"; } >"$f.new"; mv "$f.new" "$f" ;;
-D) grep -qxF -- "$*" "$f" || exit 1
    awk -v r="$*" '!d && $0 == r { d = 1; next } { print }' "$f" >"$f.new"; mv "$f.new" "$f" ;;
-F) : >"$f" ;;
-X) if [ -s "$f" ] || grep -q "$chain" "$ST/$me.INPUT"; then echo "$me: Too many links." >&2; exit 4; fi
    rm "$f" ;;
*) exit 2 ;;
esac`

// newCloseNode is a node with some of the programs nft, iptables and ip6tables.
func newCloseNode(t *testing.T, shell []string, programs ...string) *closeNode {
	t.Helper()
	n := &closeNode{FakeConnector: connector.NewFakeConnector(), t: t, dir: t.TempDir(), shell: shell}
	head := "PATH=/usr/sbin:/usr/bin:/sbin:/bin\nST='" + shelltest.Path(n.dir) + "'\n"
	bodies := map[string]string{"rm": head + `[ ! -e "$ST/refuse rm" ] || { echo "rm: Read-only file system" >&2; exit 1; }
exec rm "$@"`}
	for _, p := range programs {
		bodies[p] = head + iptablesStub
		if p == "nft" {
			bodies[p] = head + nftStub
		}
	}
	n.bin = shelltest.Commands(t, bodies)
	n.write("if_inet6", "00000000000000000000000000000001 01 80 10 80       lo\n"+
		"fe800000000000000000000000000001 02 40 20 80     eth0\n")
	n.Handler = func(cmd string) (string, error, bool) {
		cmd = strings.ReplaceAll(cmd, closedPortFile, shelltest.Path(filepath.Join(n.dir, "marker")))
		cmd = strings.ReplaceAll(cmd, "/proc/net/if_inet6", shelltest.Path(filepath.Join(n.dir, "if_inet6")))
		out, err := shelltest.Run(t, n.shell, "", "PATH='"+shelltest.Path(n.bin)+"'\n"+cmd)
		return out, err, true
	}
	return n
}

func (n *closeNode) write(name, content string) {
	n.t.Helper()
	if err := os.WriteFile(filepath.Join(n.dir, name), []byte(content), 0o600); err != nil {
		n.t.Fatal(err)
	}
}

// read is the content of a file of the stubs, "" when it is not there.
func (n *closeNode) read(name string) string {
	n.t.Helper()
	b, err := os.ReadFile(filepath.Join(n.dir, name))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		n.t.Fatal(err)
	}
	return string(b)
}

func (n *closeNode) forget(name string) { _ = os.Remove(filepath.Join(n.dir, name)) }

// removeProgram takes a program off the node.
func (n *closeNode) removeProgram(name string) { _ = os.Remove(filepath.Join(n.bin, name)) }

func (n *closeNode) ReadFile(p string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(n.dir, "marker"))
	if p != closedPortFile {
		n.t.Errorf("reads %s", p)
	}
	return b, err
}

func (n *closeNode) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	if dest != closedPortFile || mode != 0o600 || n.Dirs[path.Dir(dest)] != 0o700 {
		n.t.Errorf("writes %s with mode %o, and its directory has the mode %o", dest, mode, n.Dirs[path.Dir(dest)])
	}
	b, err := io.ReadAll(src)
	n.write("marker", string(b))
	return err
}

func (n *closeNode) FileExists(p string) (bool, error) {
	return p == closedPortFile && n.read("marker") != "", nil
}

// open calls OpenPort and wants its answer.
func (n *closeNode) open(want bool) {
	n.t.Helper()
	if removed, err := OpenPort(n, false); err != nil || removed != want {
		n.t.Errorf("OpenPort: %v, %v, want %v", removed, err, want)
	}
	if n.read("marker") != "" {
		n.t.Error("the file of the deployer is still there")
	}
}

func (n *closeNode) close(port int) {
	n.t.Helper()
	if err := ClosePort(n, false, port, testRestore); err != nil {
		n.t.Fatal(err)
	}
	if n.read("marker") == "" {
		n.t.Error("no later run would know that the port is closed")
	}
}

const nftClosed4647 = "add table inet norca_restore; delete table inet norca_restore; add table inet norca_restore; " +
	"add chain inet norca_restore input { type filter hook input priority -10; policy accept; }; " +
	`add rule inet norca_restore input iifname != "lo" tcp dport 4647 drop` + "\n"

func TestClosePort_NFTables(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newCloseNode(t, shell, "nft", "iptables", "ip6tables")
		n.close(4647)
		n.close(4647)
		if got := n.read("nft"); got != nftClosed4647 {
			t.Errorf("the table:\n%s\nwant\n%s", got, nftClosed4647)
		}
		if got := strings.Count(n.read("marker"), "program "); got != 1 {
			t.Errorf("the file names %d programs:\n%s", got, n.read("marker"))
		}
		// One transaction each time, so the port is never open in between.
		if got := n.read("nft.log"); got != nftClosed4647+nftClosed4647 {
			t.Errorf("the calls that change something:\n%s", got)
		}
		if log := n.read("iptables.log") + n.read("ip6tables.log"); log != "" {
			t.Errorf("iptables is used too: %s", log)
		}
		n.open(true)
		n.open(false)
		if n.read("nft") != "" {
			t.Error("the table is still there")
		}
	})
}

// The machine started again: the rule is gone with it, and only the file is left. The program
// that made the rule has to say so.
func TestOpenPort_AfterReboot(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newCloseNode(t, shell, "nft", "iptables")
		n.close(4647)
		n.forget("nft")
		n.open(false)

		n = newCloseNode(t, shell, "iptables", "ip6tables")
		n.close(4647)
		for _, p := range []string{"iptables", "ip6tables"} {
			n.forget(p + ".INPUT")
			n.forget(p + ".NORCA-RESTORE")
		}
		n.open(false)
	})
}

// The port is open when each program that closed it says that nothing is left. Until then the
// file stays, so that the next run asks again.
func TestOpenPort_NobodyKnows(t *testing.T) {
	tests := []struct {
		name, by string // nft or iptables closed the port
		refuse   string
		gone     string
		says     string
	}{
		{name: "nft does not answer", by: "nft", refuse: "refuse nft", says: "Operation not supported"},
		{name: "nft keeps the table", by: "nft", refuse: "refuse nft delete", says: "Operation not supported"},
		{name: "the table is there afterwards", by: "nft", refuse: "stays nft", says: "still there"},
		{name: "nft is gone", by: "nft", gone: "nft", says: "nft, which is not on the node any more"},
		{name: "iptables does not answer", by: "iptables", refuse: "refuse iptables", says: "no table"},
		{name: "ip6tables does not answer", by: "iptables", refuse: "refuse ip6tables", says: "no table"},
		{name: "iptables keeps the jump", by: "iptables", refuse: "refuse iptables -D", says: "Too many links"},
		{name: "iptables keeps the rule", by: "iptables", refuse: "refuse iptables -F", says: "no table"},
		{name: "iptables keeps the chain", by: "iptables", refuse: "refuse iptables -X", says: "no table"},
		{name: "ip6tables keeps the chain", by: "iptables", refuse: "refuse ip6tables -X", says: "no table"},
		{name: "ip6tables is gone", by: "iptables", gone: "ip6tables", says: "ip6tables, which is not on the node any more"},
		{name: "the file stays", by: "nft", refuse: "refuse rm", says: "Read-only"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			shelltest.Each(t, func(t *testing.T, shell []string) {
				programs := []string{"nft", "iptables", "ip6tables"}
				if tt.by == "iptables" {
					programs = programs[1:]
				}
				n := newCloseNode(t, shell, programs...)
				n.close(4647)
				if tt.refuse != "" {
					n.write(tt.refuse, "")
				}
				n.removeProgram(tt.gone)
				removed, err := OpenPort(n, false)
				if err == nil || removed || !strings.Contains(err.Error(), tt.says) {
					t.Errorf("got %v, %v", removed, err)
				}
				// Nothing was tried any more after a program refused.
				if tt.refuse != "stays nft" && strings.Contains(err.Error(), "still there") {
					t.Errorf("it goes on after a refusal: %v", err)
				}
				if n.read("marker") == "" {
					t.Error("no later run looks for the rule")
				}
				if tt.gone == "" { // the program works again
					n.forget(tt.refuse)
					if _, err := OpenPort(n, false); err != nil || n.read("marker") != "" || n.read("nft")+n.read("iptables.INPUT") != "" {
						t.Errorf("the next run: %v", err)
					}
				}
			})
		})
	}
}

// A program that was not used is not asked, whatever it answers. One that closed the port in an
// earlier run is asked too, when another one did it since then.
func TestOpenPort_AsksWhoClosed(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newCloseNode(t, shell, "nft", "iptables", "ip6tables")
		n.close(4647)
		n.write("refuse iptables", "")
		n.removeProgram("ip6tables")
		n.open(true)

		n = newCloseNode(t, shell, "nft", "iptables", "ip6tables")
		n.write("refuse nft", "")
		n.close(4647)
		n.open(true)

		n = newCloseNode(t, shell, "nft", "iptables", "ip6tables")
		n.close(4647)
		n.write("refuse nft", "")
		n.close(4647)
		if _, err := OpenPort(n, false); err == nil || n.read("marker") == "" {
			t.Errorf("the table of nft is still there: %v", err)
		}
		n.forget("refuse nft")
		n.open(true)
		if n.read("nft") != "" || n.read("iptables.INPUT") != "" {
			t.Error("a rule is still there")
		}
	})
}

// A run that died before it used a program left the file and no rule. A file that somebody
// changed says nothing about the rule.
func TestOpenPort_File(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newCloseNode(t, shell, "nft")
		n.close(4647)
		n.write("marker", strings.Replace(n.read("marker"), "program nft\n", "", 1))
		n.write("refuse nft", "")
		n.open(false)
		for _, content := range []string{"x\n", closedText + "program sh -c\n", "port 4647\n",
			strings.Replace(closedText, "4647", "many", 1), strings.Replace(closedText, "2026-12-30T09:15:00Z", "yesterday", 1),
			strings.Replace(closedText, "restore 0a1b2c3d\n", "", 1), strings.Replace(closedText, "eu-1", "", 1)} {
			n.write("marker", content)
			if removed, err := OpenPort(n, false); err == nil || removed || !strings.Contains(err.Error(), closedPortFile) || n.read("marker") != content {
				t.Errorf("%q: %v, %v", content, removed, err)
			}
		}
	})
}

func TestClosePort_IPTables(t *testing.T) {
	const drop, jump = "! -i lo -p tcp --dport 4647 -j DROP\n", "-j NORCA-RESTORE\n"
	const others = "-p tcp --dport 4647 -j ACCEPT\n"
	tests := []struct {
		name     string
		programs []string
		refuse   string
	}{
		{"without nft", []string{"iptables", "ip6tables"}, ""},
		{"nft is refused by the kernel", []string{"nft", "iptables", "ip6tables"}, "refuse nft"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			shelltest.Each(t, func(t *testing.T, shell []string) {
				n := newCloseNode(t, shell, tt.programs...)
				if tt.refuse != "" {
					n.write(tt.refuse, "")
				}
				n.write("iptables.INPUT", others)
				n.close(4647)
				for _, p := range []string{"iptables", "ip6tables"} {
					want := jump
					if p == "iptables" {
						want += others
					}
					if got := n.read(p + ".INPUT"); got != want {
						t.Errorf("%s, INPUT:\n%s\nwant\n%s", p, got, want)
					}
					if got := n.read(p + ".NORCA-RESTORE"); got != drop {
						t.Errorf("%s, the chain:\n%s", p, got)
					}
				}

				// The second time finds everything in place and changes nothing.
				n.write("iptables.log", "")
				n.close(4647)
				if got := strings.Fields(n.read("iptables.log")); strings.Join(got, " ") != "-S -S -C -S" {
					t.Errorf("the second time does %v", got)
				}

				// Another program came before the rule since then: it is the first one again.
				n.write("iptables.INPUT", others+jump)
				n.close(4647)
				if got := n.read("iptables.INPUT"); got != jump+others+jump {
					t.Errorf("the rule is not the first one:\n%s", got)
				}

				n.open(true)
				if got := n.read("iptables.INPUT"); got != others || n.read("ip6tables.INPUT") != "" {
					t.Errorf("INPUT afterwards:\n%s\nand of IPv6:\n%s", got, n.read("ip6tables.INPUT"))
				}
				for _, p := range []string{"iptables", "ip6tables"} {
					if ok, _ := filepath.Glob(filepath.Join(n.dir, p+".NORCA*")); len(ok) > 0 {
						t.Errorf("the chain of %s is still there", p)
					}
				}
				n.open(false)
			})
		})
	}
}

// An old iptables cannot wait for its lock for some time only.
func TestClosePort_OldIPTables(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newCloseNode(t, shell, "iptables", "ip6tables")
		n.write("old iptables", "")
		n.close(4647)
		n.close(4647)
		n.open(true)
		if n.read("iptables.INPUT")+n.read("ip6tables.INPUT") != "" {
			t.Error("a rule is still there")
		}
	})
}

// A machine without IPv6 needs no ip6tables. One that has an address of IPv6 stays open there.
func TestClosePort_IPTablesWithoutIPv6(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		for _, list := range []string{"", "00000000000000000000000000000001 01 80 10 80       lo\n"} {
			n := newCloseNode(t, shell, "iptables", "ip6tables")
			n.write("refuse ip6tables", "")
			n.write("if_inet6", list)
			n.close(4647)
		}
		n := newCloseNode(t, shell, "iptables")
		n.forget("if_inet6")
		n.close(4647)
	})
}

func TestClosePort_CannotClose(t *testing.T) {
	tests := []struct {
		name     string
		programs []string
		refuse   string
		says     string
	}{
		{"no program", nil, "", "there is no iptables"},
		{"IPv6 stays open", []string{"iptables"}, "", "IPv6"},
		{"nothing works", []string{"nft", "iptables"}, "refuse iptables", "iptables: no table"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			shelltest.Each(t, func(t *testing.T, shell []string) {
				n := newCloseNode(t, shell, tt.programs...)
				n.write("refuse nft", "")
				if tt.refuse != "" {
					n.write(tt.refuse, "")
				}
				err := ClosePort(n, false, 4647, testRestore)
				if !errors.Is(err, ErrPortNotClosed) || !strings.Contains(err.Error(), tt.says) || !strings.Contains(err.Error(), "4647") {
					t.Errorf("got %v", err)
				}
				// A half that is closed would stay without a word.
				if n.read("marker") != "" || n.read("iptables.INPUT") != "" {
					t.Error("something of it is left on the node")
				}
			})
		})
	}
}

// A node that gives no answer is not one without a firewall program: nobody may tell the
// operator to go on.
func TestClosePort_NoAnswer(t *testing.T) {
	for name, handler := range map[string]func(string) (string, error, bool){
		"the connection broke": func(string) (string, error, bool) { return "", errors.New("connection lost"), true },
		"an empty answer":      func(string) (string, error, bool) { return "", nil, true },
	} {
		for _, windows := range []bool{false, true} {
			c := connector.NewFakeConnector()
			c.Handler = handler
			err := ClosePort(c, windows, 4647, testRestore)
			if err == nil || errors.Is(err, ErrPortNotClosed) || !strings.Contains(err.Error(), "connection lost") && !strings.Contains(err.Error(), "no answer") {
				t.Errorf("%s, Windows %v: got %v", name, windows, err)
			}
			if ok, _ := c.FileExists(closedFile(windows)); !ok {
				t.Errorf("%s, Windows %v: no later run would look for the rule", name, windows)
			}
		}
	}
	for _, port := range []int{0, -1, 65536} {
		c := connector.NewFakeConnector()
		if err := ClosePort(c, false, port, testRestore); err == nil || len(c.Commands) != 0 {
			t.Errorf("the port %d: %v, commands %v", port, err, c.Commands)
		}
	}
}

// A run asks a node that nothing closed only for the file.
func TestOpenPort_NothingClosed(t *testing.T) {
	for _, windows := range []bool{false, true} {
		c := connector.NewFakeConnector()
		if removed, err := OpenPort(c, windows); removed || err != nil || len(c.Commands) != 0 {
			t.Errorf("Windows %v: %v, %v, commands %v", windows, removed, err, c.Commands)
		}
	}
}

func TestOpenPort_Fails(t *testing.T) {
	c := connector.NewFakeConnector()
	c.Files[closedPortFile] = []byte(closedText + "program nft\n")
	c.Handler = func(string) (string, error, bool) { return "Error: no lock", errors.New("exit status 1"), true }
	if _, err := OpenPort(c, false); err == nil || !strings.Contains(err.Error(), "no lock") {
		t.Errorf("got %v", err)
	}
}

// A plan says that an apply opens the port, and changes nothing.
func TestOpenPort_Preview(t *testing.T) {
	for _, windows := range []bool{false, true} {
		c := connector.NewFakeConnector()
		p := connector.Preview(c)
		if removed, err := OpenPort(p, windows); removed || err != nil || len(p.Changes()) != 0 {
			t.Errorf("nothing is closed: %v, %v, %v", removed, err, p.Changes())
		}
		c.Files[closedFile(windows)] = []byte(closedText + "program nft\n")
		removed, err := OpenPort(p, windows)
		if !removed || err != nil || len(c.Commands) != 0 {
			t.Errorf("%v, %v, commands %v", removed, err, c.Commands)
		}
		if ch := p.Changes(); len(ch) != 1 || ch[0].Kind != connector.ChangeRun || !strings.HasPrefix(ch[0].What, "firewall: ") {
			t.Errorf("the changes: %+v", ch)
		}
	}
}

func TestClosePort_Windows(t *testing.T) {
	answer := "norca closed"
	c := connector.NewFakeConnector()
	c.Handler = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "New-NetFirewallRule") {
			return answer + "\r\n", nil, true
		}
		return "", nil, true
	}
	if err := ClosePort(c, true, 4747, testRestore); err != nil {
		t.Fatal(err)
	}
	file := scripts.WindowsDeployerDir + `\closed-port`
	if _, ok := c.Files[file]; !ok {
		t.Errorf("no file %s", file)
	}
	all := strings.Join(c.Commands, "\n")
	for _, want := range []string{"-DisplayName 'Norca restore'", "Direction = 'Inbound'", "Action = 'Block'", "Protocol = 'TCP'", "LocalPort = 4747;",
		"Profile = 'Any'", "Enabled = 'True'", "set_owner '" + file + "'"} {
		if !strings.Contains(all, want) {
			t.Errorf("no %s in\n%s", want, all)
		}
	}

	answer = "norca open: the firewall is off for the profile Private"
	if err := ClosePort(c, true, 4747, testRestore); !errors.Is(err, ErrPortNotClosed) || !strings.HasSuffix(err.Error(), " 4747: the firewall is off for the profile Private") {
		t.Errorf("got %v", err)
	}
}

// The node names the restore, so that another machine knows of it, and how a person ends it there.
func TestReadClosed(t *testing.T) {
	for _, windows := range []bool{false, true} {
		c := connector.NewFakeConnector()
		if got, err := ReadClosed(c, windows); got != nil || err != nil {
			t.Errorf("nothing is closed: %v, %v", got, err)
		}
		c.Handler = func(string) (string, error, bool) { return "norca closed\n", nil, true }
		if err := ClosePort(c, windows, 4647, testRestore); err != nil {
			t.Fatal(err)
		}
		if text := string(c.Files[closedFile(windows)]); !strings.HasSuffix(text, "\n"+closedText) {
			t.Errorf("the file:\n%s", text)
		}
		got, err := ReadClosed(c, windows)
		if err != nil || got.Restore != testRestore || got.Port != 4647 {
			t.Errorf("got %+v, %v", got, err)
		}
	}
	const windowsData = `D:\it's norca`
	aside := []string{"systemctl stop norca", "mv '/mnt/norca data' '/mnt/norca data.restore-0a1b2c3d'"}
	asideWindows := []string{"Stop-Service -Name norca", `Move-Item -LiteralPath 'D:\it''s norca' -Destination 'D:\it''s norca.restore-0a1b2c3d' -ErrorAction Stop`}
	for _, tt := range []struct {
		text    string
		windows bool
		want    []string // after the stop of the agent and the move of its data
	}{
		{closedText, false, []string{"rm " + closedPortFile}},
		{closedText + "program nft\n", false, []string{"nft delete table inet norca_restore", "rm " + closedPortFile}},
		{closedText + "program iptables\nprogram ip6tables\n", false, []string{
			"iptables -D INPUT -j NORCA-RESTORE", "iptables -F NORCA-RESTORE", "iptables -X NORCA-RESTORE",
			"ip6tables -D INPUT -j NORCA-RESTORE", "ip6tables -F NORCA-RESTORE", "ip6tables -X NORCA-RESTORE", "rm " + closedPortFile}},
		{closedText, true, []string{"Remove-NetFirewallRule -Name norca-restore", `Remove-Item 'C:\ProgramData\norca-deployer\closed-port'`}},
	} {
		c := connector.NewFakeConnector()
		c.Files[closedFile(tt.windows)] = []byte(tt.text)
		got, err := ReadClosed(c, tt.windows)
		if err != nil {
			t.Fatal(err)
		}
		stop, data, want := aside[0], "/mnt/norca data", aside
		if tt.windows {
			stop, data, want = asideWindows[0], windowsData, asideWindows
		}
		if by := got.ByHand(stop, data); !slices.Equal(by, slices.Concat(want, tt.want)) {
			t.Errorf("got %q, want %q and %q", by, want, tt.want)
		}
	}
}

// Without the file nobody knows the commands, but their order is the same.
func TestReadClosed_Damaged(t *testing.T) {
	for windows, rule := range map[bool]string{false: "the rules with the name NORCA-RESTORE or inet norca_restore", true: "the rule norca-restore"} {
		c := connector.NewFakeConnector()
		c.Files[closedFile(windows)] = []byte("restore 0a1b2c3d\n")
		_, err := ReadClosed(c, windows)
		if err == nil {
			t.Fatal("no error")
		}
		rest := err.Error()
		for _, want := range []string{closedFile(windows), "is damaged", "stop the agent", "move its data directory away", "take away " + rule, "remove the file", "is a disk of its own", "only if the restore had reached step 10"} {
			_, after, ok := strings.Cut(rest, want)
			if !ok {
				t.Fatalf("no %q at its place in: %v", want, err)
			}
			rest = after
		}
	}
}

// Two restores cannot use one node.
func TestClosePort_OtherRestore(t *testing.T) {
	c := connector.NewFakeConnector()
	c.Files[closedPortFile] = []byte(strings.Replace(closedText, "0a1b2c3d", "ffff", 1))
	err := ClosePort(c, false, 4647, testRestore)
	if err == nil || !strings.Contains(err.Error(), "the restore ffff of the region eu-1") || len(c.Commands) != 0 {
		t.Errorf("got %v, commands %v", err, c.Commands)
	}
	for _, r := range []Restore{{}, {ID: "a b", Region: "eu", Since: time.Now()}, {ID: "a", Region: "eu\nport 1", Since: time.Now()}, {ID: "a", Region: "eu"}} {
		c := connector.NewFakeConnector()
		if err := ClosePort(c, false, 4647, r); err == nil || len(c.Files) != 0 {
			t.Errorf("%+v: %v, %v", r, err, c.Files)
		}
	}
}

// A port that somebody closed by hand: the node knows the restore, and no program is asked. The
// rule of an earlier run stays known.
func TestNotePort(t *testing.T) {
	shelltest.Each(t, func(t *testing.T, shell []string) {
		n := newCloseNode(t, shell)
		if _, err := NotePort(n, false, 4647, testRestore); err != nil {
			t.Fatal(err)
		}
		c, err := ReadClosed(n, false)
		if err != nil || c.Restore != testRestore || c.Port != 4647 {
			t.Fatalf("the node has %+v, %v", c, err)
		}
		if hand := c.ByHand("stop", "/data"); len(hand) != 3 || hand[2] != "rm "+closedPortFile {
			t.Errorf("by hand: %q", hand)
		}
		n.open(false)

		n = newCloseNode(t, shell, "nft")
		n.close(4647)
		if _, err := NotePort(n, false, 4647, testRestore); err != nil {
			t.Fatal(err)
		}
		n.open(true)
	})
	c := connector.NewFakeConnector()
	c.Files[closedPortFile] = []byte(strings.Replace(closedText, "0a1b2c3d", "ffff", 1))
	if _, err := NotePort(c, false, 4647, testRestore); err == nil || !strings.Contains(err.Error(), "the restore ffff of the region eu-1") {
		t.Errorf("the file of another restore: %v", err)
	}
}
