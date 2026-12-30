// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// checkDirectory looks at the path of a directory destination on a server and changes nothing
// there. The warning says why the backups fail or go to a wrong disk. The remark is for a path
// that Norca makes itself, which is no fault, and for one on a file system that this apply mounts:
// what is there now says nothing about it.
func checkDirectory(t *target, name string) (warning, remark string) {
	if c := t.storage.mountsNow(name); c != nil {
		return "", fmt.Sprintf("the path %s is in the file system storage[%s], which an apply mounts at %s", path.Clean(name), c.Name, c.Mount)
	}
	question := directoryQuestion(name)
	if t.isWindows() {
		name = strings.ReplaceAll(name, "/", `\`)
		question = windowsDirectoryQuestion(name)
	} else {
		name = path.Clean(name)
	}
	d, err := askDirectory(t.conn, question)
	if err != nil {
		return fmt.Sprintf("the path %s was not checked: %v", name, err), ""
	}

	// The agent of a Windows server reaches a share with the account of the machine, and the
	// answer is of the account of this login.
	share := t.isWindows() && strings.HasPrefix(name, `\\`)
	there := d.at == strings.TrimRight(name, `\`) || d.at == name
	mount := ""
	if !t.isWindows() {
		mount = d.missingMount(d.realPath(name))
	}
	switch {
	case d.at == "" && share:
		return fmt.Sprintf("the share of %s was not reached with this login. The agent uses the account of the machine there", name), ""
	case d.at == "":
		return fmt.Sprintf("the drive of %s is not there", name), ""
	case mount != "":
		return fmt.Sprintf("/etc/fstab has a mount at %s, which is not mounted now. The backups would go to the disk below it, so mount it first", mount), ""
	case !d.directory:
		return fmt.Sprintf("%s is no directory, so the backups fail", d.at), ""
	case !share && (!d.writable || d.readOnly()):
		return fmt.Sprintf("the agent cannot write in %s, so the backups fail", d.at), ""
	case !there:
		return "", fmt.Sprintf("the path %s is not there yet. Norca makes it with the first backup", name)
	}
	return "", ""
}

// A file server that does not answer holds up whoever looks at a path of it, some of them for
// ever. The question ends itself after directoryLimit. An apply goes on after directoryPatience
// without its answer: a process that waits for a disk cannot always be ended.
const (
	directoryLimit    = 10 * time.Second
	directoryPatience = directoryLimit + 5*time.Second
)

var errLateDirectory = fmt.Errorf("no answer within %s. A file server that is down can be the reason", directoryLimit)

// askDirectory asks a server the question about a path. The error has no output of the server.
func askDirectory(conn connector.Connector, question string) (directoryState, error) {
	type answer struct {
		out string
		err error
	}
	answered := make(chan answer, 1)
	go func() {
		out, err := connector.Query(conn, question)
		answered <- answer{out, err}
	}()
	select {
	case a := <-answered:
		if a.err != nil {
			return directoryState{}, connector.WithoutOutput(a.err)
		}
		return readDirectoryState(a.out)
	case <-time.After(directoryPatience):
		return directoryState{}, errLateDirectory
	}
}

// directoryQuestion asks for the nearest part of a path that is there, and for the mounts. The
// agent runs as root, as the question does. A line of the tables of mounts can have a password,
// so only the places of the mounts leave the server, and whether they are read-only.
func directoryQuestion(name string) string {
	return fmt.Sprintf("timeout -s KILL %d sh -c ", int(directoryLimit.Seconds())) + connector.ShellQuote("q="+connector.ShellQuote(path.Clean(name))+`
while read -r id parent device root at options others; do
  case ",$options,${others##* }," in *,ro,*) how=ro ;; *) how=rw ;; esac
  printf 'mount %s %s\n' "$how" "$at"
done </proc/self/mountinfo
if [ -e /etc/fstab ]; then
  while read -r device at others || [ -n "$device" ]; do
    case $device in '' | \#*) ;; *) printf 'fstab %s\n' "$at" ;; esac
  done </etc/fstab
fi
while [ ! -e "$q" ] && [ ! -L "$q" ] && [ "$q" != / ]; do q=${q%/*}; q=${q:-/}; done
r=$(readlink -f "$q") || r=$q
d=no; if [ -d "$q" ]; then d=yes; fi
w=no; if [ -w "$q" ]; then w=yes; fi
printf 'at %s\nreal %s\ndirectory %s\nwritable %s\nnorca-end\n' "$q" "$r" "$d" "$w"`) +
		` || { code=$?; if [ "$code" = 137 ]; then echo late; else exit "$code"; fi; }`
}

// windowsDirectoryQuestion asks for the nearest part of a path that is there, and whether SYSTEM,
// as which the agent runs, can make files and directories in it.
func windowsDirectoryQuestion(name string) string {
	return fmt.Sprintf(`$ErrorActionPreference = 'Stop'
$ask = [PowerShell]::Create().AddScript(%s).AddArgument(%s)
$run = $ask.BeginInvoke()
if (-not $run.AsyncWaitHandle.WaitOne(%d)) { [Console]::Out.WriteLine('late'); [Environment]::Exit(0) }
$ask.EndInvoke($run)`, connector.PSQuote(windowsDirectoryScript), connector.PSQuote(name), directoryLimit.Milliseconds())
}

const windowsDirectoryScript = `param($q)
$ErrorActionPreference = 'Stop'
while ($q -and -not (Test-Path -LiteralPath $q)) { $q = [IO.Path]::GetDirectoryName($q) }
$d = $q -and (Test-Path -LiteralPath $q -PathType Container)
$allow = $false; $deny = $false
if ($d -and -not $q.StartsWith('\\')) {
  $system = 'S-1-5-18', 'S-1-5-32-544', 'S-1-1-0', 'S-1-5-11'
  foreach ($r in (Get-Acl -LiteralPath $q).GetAccessRules($true, $true, [Security.Principal.SecurityIdentifier])) {
    $rights = [int]$r.FileSystemRights
    if (($r.PropagationFlags -band 2) -or $system -notcontains $r.IdentityReference.Value) { continue }
    if ($r.AccessControlType -eq 'Deny') { if ($rights -band 6) { $deny = $true } }
    elseif (($rights -band 6) -eq 6 -or ($rights -band 0x50000000)) { $allow = $true }
  }
}
"at $("$q".TrimEnd('\'))"
"directory $(if ($d) { 'yes' } else { 'no' })"
"writable $(if ($allow -and -not $deny) { 'yes' } else { 'no' })"
'norca-end'`

// directoryState is what a server says about a path.
type directoryState struct {
	at        string // the nearest part of the path that is there, "" for none
	real      string // at without links
	directory bool   // at is one
	writable  bool
	fstab     []string // the places of the mounts in /etc/fstab
	mounts    []mount  // those of now
}

type mount struct {
	at       string
	readOnly bool
}

func readDirectoryState(out string) (directoryState, error) {
	var d directoryState
	ended := false
	for line := range strings.Lines(out) {
		key, value, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		switch key {
		case "at":
			d.at = value
		case "real":
			d.real = value
		case "directory":
			d.directory = value == "yes"
		case "writable":
			d.writable = value == "yes"
		case "fstab":
			if strings.HasPrefix(value, "/") { // else none, as swap has
				d.fstab = append(d.fstab, path.Clean(unescapeMount(value)))
			}
		case "mount":
			how, at, _ := strings.Cut(value, " ")
			d.mounts = append(d.mounts, mount{unescapeMount(at), how == "ro"})
		case "late":
			return d, errLateDirectory
		case "norca-end":
			ended = true
		}
	}
	if !ended {
		return d, errors.New("the answer of the server has no end")
	}
	return d, nil
}

// realPath is a path that at is a part of, without the links of at.
func (d *directoryState) realPath(name string) string {
	return path.Join(d.real, strings.TrimPrefix(name, d.at))
}

// mountOf is the mount that a path is in now.
func (d *directoryState) mountOf(name string) mount {
	var res mount
	for _, m := range d.mounts {
		if isBelow(name, m.at) && len(m.at) >= len(res.at) { // a later one covers one before it
			res = m
		}
	}
	return res
}

func (d *directoryState) readOnly() bool { return d.mountOf(d.real).readOnly }

// missingMount is the place of a mount of /etc/fstab that a path would be in and is not, "" for
// none.
func (d *directoryState) missingMount(name string) string {
	var want string
	for _, at := range d.fstab {
		if isBelow(name, at) && len(at) > len(want) {
			want = at
		}
	}
	if len(want) > len(d.mountOf(name).at) {
		return want
	}
	return ""
}

// isBelow says whether a path is a directory or in it.
func isBelow(name, dir string) bool {
	return name == dir || strings.HasPrefix(name, strings.TrimSuffix(dir, "/")+"/")
}

var mountEscapeRe = regexp.MustCompile(`\\[0-3][0-7]{2}`)

// unescapeMount reads the signs that the tables of mounts have as their octal number, such as a
// space.
func unescapeMount(s string) string {
	return mountEscapeRe.ReplaceAllStringFunc(s, func(e string) string {
		n, _ := strconv.ParseUint(e[1:], 8, 8)
		return string([]byte{byte(n)})
	})
}
