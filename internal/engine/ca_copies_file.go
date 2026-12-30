// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// The files of a machine that is no node. Their owners, their rights and the directories are not
// those of the deployer, so it keeps all of them. The paths are data: they are quoted, and no
// script has one in another place.

const (
	// keptSuffix is the end of the name of the one copy of the file from before the last change.
	keptSuffix = ".before-send-ca"
	// openSuffix is the end of the name of the mark for a service that did not restart yet after a
	// change of its file. Without it the next run would find the right file and restart nothing.
	openSuffix = ".send-ca-restart"
)

// SendCASuffixes are the ends of the names of what pki send-ca leaves beside a file.
func SendCASuffixes() []string { return []string{keptSuffix, openSuffix} }

// remoteFile is a file as a machine has it.
type remoteFile struct {
	// path is where the file really is: a link stays, and what it leads to changes.
	path string
	// there: the file exists. Its directory does in any case.
	there bool
	// open: a restart is open since the last change.
	open bool
}

// mark is the file that says that a restart is open since the last change of the file.
func (f remoteFile) mark() string { return f.path + openSuffix }

// remoteFiles are the files of a machine.
type remoteFiles struct {
	conn    connector.Connector
	windows bool
}

func (m remoteFiles) quote(s string) string {
	if m.windows {
		return connector.PSQuote(s)
	}
	return connector.ShellQuote(s)
}

const lookPosix = `norca_path=$norca_file
if [ -L "$norca_file" ]; then
  norca_path=$(readlink -f "$norca_file" 2>/dev/null) || norca_path=
  [ -n "$norca_path" ] || { echo 'norca-is nowhere'; exit 0; }
  printf 'norca-at %s\n' "$norca_path"
fi
if [ -d "$norca_path" ]; then echo 'norca-is directory'
elif [ -f "$norca_path" ]; then echo 'norca-is file'
elif [ -e "$norca_path" ]; then echo 'norca-is other'
elif [ -d "${norca_path%/*}/" ]; then echo 'norca-is new'
else echo 'norca-is nowhere'; fi
if [ -e "$norca_path` + openSuffix + `" ]; then echo 'norca-is open'; fi`

const lookWindows = `$path = $file
$item = Get-Item -Force -LiteralPath $path -ErrorAction SilentlyContinue
for ($n = 0; $item -and $item.LinkType -eq 'SymbolicLink' -and $n -lt 20; $n++) {
  $path = [IO.Path]::GetFullPath([IO.Path]::Combine([IO.Path]::GetDirectoryName($path), @($item.Target)[0]))
  $item = Get-Item -Force -LiteralPath $path -ErrorAction SilentlyContinue
}
if ($path -ne $file) { 'norca-at ' + $path }
if ($item -and $item.PSIsContainer) { 'norca-is directory' }
elseif ($item) { 'norca-is file' }
elseif (Test-Path -PathType Container -LiteralPath ([IO.Path]::GetDirectoryName($path))) { 'norca-is new' }
else { 'norca-is nowhere' }
if (Test-Path -LiteralPath ($path + '` + openSuffix + `')) { 'norca-is open' }`

// windowsStops makes every error of a script one of the command.
const windowsStops = "$ErrorActionPreference='Stop'; "

// look finds a file. A path that nobody can write to is an error.
func (m remoteFiles) look(path string) (remoteFile, error) {
	var out string
	var err error
	if m.windows {
		out, err = connector.Query(m.conn, windowsStops+"$file = "+m.quote(path)+"\n"+lookWindows)
	} else {
		out, err = connector.QueryStdout(m.conn, "norca_file="+m.quote(path)+"\n"+lookPosix)
	}
	f := remoteFile{path: path}
	if err != nil {
		return f, fmt.Errorf("%s: %w", path, err)
	}
	is := ""
	for line := range strings.Lines(out) {
		line = strings.TrimRight(line, "\r\n")
		if at, ok := strings.CutPrefix(line, "norca-at "); ok {
			f.path = at
		} else if v, ok := strings.CutPrefix(line, "norca-is "); ok && v == "open" {
			f.open = true
		} else if ok {
			is = v
		}
	}
	switch is {
	case "file":
		f.there = true
	case "new":
	case "directory":
		return f, fmt.Errorf("%s is a directory", path)
	case "nowhere":
		return f, fmt.Errorf("the directory of %s is not there", f.path)
	case "other":
		return f, fmt.Errorf("%s is not a file", path)
	default:
		return f, fmt.Errorf("%s: the machine gave no answer", path)
	}
	return f, nil
}

// keep puts a copy of each file beside it, in the place of an older copy. The old copies go together
// at the end, so all of them are of one moment, and a client can go back to them.
func (m remoteFiles) keep(paths ...string) error {
	var copies, moves, tmps []string
	for _, p := range paths {
		from, tmp, to := m.quote(p), m.quote(p+keptSuffix+"-"+callName()), m.quote(p+keptSuffix)
		tmps = append(tmps, tmp)
		if m.windows {
			copies = append(copies, "New-Item -ItemType File -Path "+tmp+" | Out-Null; "+sameRights(from, tmp)+
				"\n[IO.File]::WriteAllBytes("+tmp+", [IO.File]::ReadAllBytes("+from+"))")
			moves = append(moves, "Move-Item -Force -LiteralPath "+tmp+" -Destination "+to)
		} else {
			copies = append(copies, "cp -p "+from+" "+tmp)
			moves = append(moves, "mv -f "+tmp+" "+to)
		}
	}
	// cmd.exe, the usual shell of SSH on Windows, takes 8191 characters. So each copy is a command.
	commands := []string{windowsStops + strings.Join(moves, "; ")}
	for i := len(copies) - 1; m.windows && i >= 0; i-- {
		commands = slices.Insert(commands, 0, windowsStops+copies[i])
	}
	undo := windowsStops + "Remove-Item -Force -ErrorAction SilentlyContinue -LiteralPath " + strings.Join(tmps, ", ")
	if !m.windows {
		undo = "rm -f " + strings.Join(tmps, " ")
		commands = []string{"set -e\n" + strings.Join(slices.Concat(copies, moves), "\n")}
	}
	for _, cmd := range commands {
		if out, err := connector.Change(m.conn, "a copy of "+strings.Join(paths, ", ")+" is kept", cmd); err != nil {
			_, _ = connector.Change(m.conn, "the copies that are not whole are removed", undo)
			return fmt.Errorf("a copy of the old file cannot be kept: %w (output: %s)", err, strings.TrimSpace(out))
		}
	}
	return nil
}

// clean removes the files of its own that an earlier run left beside these when its connection
// broke: one of them can be a private key. Those of a run that works now are younger. It is no
// reason to stop when that fails.
func (m remoteFiles) clean(paths ...string) {
	const hex = "[0-9a-f]"
	var cmd strings.Builder
	if m.windows {
		for _, p := range paths {
			dir, name := p[:strings.LastIndexAny(p, `\\/`)+1], p[strings.LastIndexAny(p, `\\/`)+1:]
			fmt.Fprintf(&cmd, "Get-ChildItem -Force -File -ErrorAction SilentlyContinue -LiteralPath %s | Where-Object { $_.Name -match %s -and "+
				"$_.LastWriteTime -lt (Get-Date).AddHours(-1) } | Remove-Item -Force -ErrorAction SilentlyContinue\n",
				m.quote(dir), m.quote(`^`+regexp.QuoteMeta(name)+`\.(norca|before-send-ca)-`+hex+`{16}(-new)?$`))
		}
	} else {
		id := strings.Repeat(hex, 16)
		for _, p := range paths {
			fmt.Fprintf(&cmd, "for norca_old in %[1]s.norca-%[2]s %[1]s.norca-%[2]s-new %[1]s%[3]s-%[2]s; do\n"+
				"  if [ -f \"$norca_old\" ]; then find \"$norca_old\" -mmin +60 -exec rm -f {} \\; 2>/dev/null || :; fi\ndone\n", m.quote(p), id, keptSuffix)
		}
	}
	_, _ = connector.Change(m.conn, "files of an earlier run that was cut off are removed", cmd.String())
}

// sameRights gives a file of Windows the access list of another one. SetAccessControl writes only
// what was set in its argument, so that has to be a new list and not the one that was read.
func sameRights(from, to string) string {
	return "$acl = New-Object Security.AccessControl.FileSecurity; $acl.SetSecurityDescriptorSddlForm((Get-Item -Force -LiteralPath " + from +
		").GetAccessControl('Access').GetSecurityDescriptorSddlForm('Access'), 'Access'); (Get-Item -Force -LiteralPath " + to + ").SetAccessControl($acl)"
}

// replacePosix puts the upload in the place of the file. The new file begins as a copy of the old
// one, which has its owner, mode, access list and label, also where stat has other flags.
const replacePosix = `set -e
trap 'rm -f "$norca_up" "$norca_new"' EXIT
norca_ids() ( set -f; set -- $(ls -ldn "$1"); echo "$3:$4" )
if [ -e "$norca_file" ]; then
  norca_mode=$(stat -c %a "$norca_file" 2>/dev/null) || norca_mode=$(stat -f %Lp "$norca_file")
  norca_owner=$(norca_ids "$norca_file")
  cp -p "$norca_file" "$norca_new"
  if [ "$(norca_ids "$norca_new")" != "$norca_owner" ]; then
    chown "$norca_owner" "$norca_new" || { echo 'the file belongs to somebody else, and its owner cannot be kept' >&2; exit 1; }
  fi
  chmod u+w "$norca_new"
  cat "$norca_up" >"$norca_new"
  chmod "$norca_mode" "$norca_new"
  chcon --reference="$norca_file" "$norca_new" 2>/dev/null || :
else
  ( set -C; cat "$norca_up" >"$norca_new" )
  chmod 0644 "$norca_new"
fi`

// replace writes a file, whole or not at all. If a service has to restart then, mark is the file
// that says so. It is there before the new file is.
func (m remoteFiles) replace(f remoteFile, content []byte, mark string) error {
	up := f.path + ".norca-" + callName()
	if m.windows && f.there {
		// The upload of a key must not have the rights of the directory. The copy writes into the
		// file that is there.
		cmd := windowsStops + "New-Item -ItemType File -Path " + m.quote(up) + " | Out-Null; " + sameRights(m.quote(f.path), m.quote(up))
		if out, err := connector.Change(m.conn, "a file beside "+f.path+" is made", cmd); err != nil {
			return fmt.Errorf("%s cannot be written: %w (output: %s)", f.path, err, strings.TrimSpace(out))
		}
	}
	err := m.conn.CopyFile(bytes.NewReader(content), up, 0o600)
	if err == nil {
		var out string
		if out, err = connector.Change(m.conn, f.path+" is written", m.replaceCommand(f, up, mark)); err == nil {
			return nil
		}
		err = fmt.Errorf("%w (output: %s)", err, strings.TrimSpace(out))
	}
	return errors.Join(fmt.Errorf("%s cannot be written: %w", f.path, err), m.remove(up))
}

func (m remoteFiles) replaceCommand(f remoteFile, up, mark string) string {
	if m.windows {
		cmd := windowsStops
		if mark != "" {
			cmd += "New-Item -Force -ItemType File -Path " + m.quote(mark) + " | Out-Null; "
		}
		if f.there { // it keeps the access list of the old file
			return cmd + "[IO.File]::Replace(" + m.quote(up) + ", " + m.quote(f.path) + ", [NullString]::Value)"
		}
		return cmd + "Move-Item -LiteralPath " + m.quote(up) + " -Destination " + m.quote(f.path)
	}
	cmd := "norca_file=" + m.quote(f.path) + "; norca_up=" + m.quote(up) + "; norca_new=\"$norca_up-new\"\n" + replacePosix
	if mark != "" { // others may write to the directory, so an old link is no place for it
		cmd += "\nnorca_mark=" + m.quote(mark) + "; rm -f \"$norca_mark\"; ( set -C; : >\"$norca_mark\" )"
	}
	return cmd + "\nmv -f \"$norca_new\" \"$norca_file\""
}

// remove removes a file of send-ca, if it is there.
func (m remoteFiles) remove(path string) error {
	cmd := "rm -f " + m.quote(path)
	if m.windows {
		cmd = windowsStops + "if (Test-Path -LiteralPath " + m.quote(path) + ") { Remove-Item -Force -LiteralPath " + m.quote(path) + " }"
	}
	if out, err := connector.Change(m.conn, path+" is removed", cmd); err != nil {
		return fmt.Errorf("%s cannot be removed: %w (output: %s)", path, err, strings.TrimSpace(out))
	}
	return nil
}

// restarted notes that the service has the file.
func (m remoteFiles) restarted(f remoteFile) error { return m.remove(f.mark()) }
