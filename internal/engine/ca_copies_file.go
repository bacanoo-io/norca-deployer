// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"errors"
	"fmt"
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

// remoteFiles are the files of a machine.
type remoteFiles struct {
	conn    connector.Connector
	windows bool
	// temp is the directory for uploads, "" for the usual one. Windows has always that of the login.
	temp string
	// seen is the server that an agent saw as the leader before its files change. The mark for the
	// restart has it, so a later run knows of which cluster the client is.
	seen string
}

func (m remoteFiles) quote(s string) string {
	if m.windows {
		return connector.PSQuote(s)
	}
	return connector.ShellQuote(s)
}

// windowsStops makes every error of a script one of the command.
const windowsStops = "$ErrorActionPreference='Stop'; "

// holdWindows makes a directory the current one of the script, and nobody can rename or remove it or
// one above it for so long. So it stays without a link on the way, as the look found it. Place moves
// a file within it. Move-Item would go into a directory that somebody puts there under that name.
const holdWindows = windowsStops + `function Hold($dir) {
  [IO.Directory]::SetCurrentDirectory($dir)
  for ($d = Get-Item -Force -LiteralPath $dir; $d; $d = $d.Parent) {
    if (@('SymbolicLink', 'Junction') -contains $d.LinkType -and @($d.Target)[0] -notlike '*Volume{*') { throw ('somebody made a link of ' + $d.FullName) }
  }
}
function Drop($p) { if (Test-Path -LiteralPath $p) { Remove-Item -Force -LiteralPath $p } }
function Place($from, $to) { Drop $to; [IO.File]::Move($from, $to) }
`

func (m remoteFiles) hold(p string) string {
	return "Hold " + m.quote(p[:strings.LastIndexAny(p, `\/`)+1]) + "; "
}

// ownerWindows has the login, $me, and a function for the owner of a file or a directory.
const ownerWindows = `$sid = [Security.Principal.SecurityIdentifier]
$me = [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
function Owner($p) { (Get-Item -Force -LiteralPath $p).GetAccessControl('Owner').GetOwner($sid).Value }
`

// putWindows makes a file with the text of another one. Its directory can belong to somebody else,
// who can exchange each name in it. So the file is closed for others from its first moment, and
// nobody can open, rename or remove it before it has its text and its rights. The file $like gives
// its rights, and only the owner, the administrators and the system can open one without it.
const putWindows = ownerWindows + `function Put($from, $to, $like, $owner) {
  $acl = New-Object Security.AccessControl.FileSecurity
  $who = if ($owner) { $owner } else { $me }
  $acl.SetSecurityDescriptorSddlForm("D:P(A;;FA;;;BA)(A;;FA;;;SY)(A;;FA;;;$who)", 'Access')
  $file = New-Object IO.FileStream($to, [IO.FileMode]::CreateNew, [Security.AccessControl.FileSystemRights]::Write, [IO.FileShare]::None, 4096, [IO.FileOptions]::None, $acl)
  try {
    $text = [IO.File]::ReadAllBytes($from)
    $file.Write($text, 0, $text.Length)
    $file.Flush()
    if ($owner -and (Owner $to) -ne $owner) {
      icacls $to /setowner "*$owner" /q | Out-Null
      if ($LASTEXITCODE) { throw 'the CA file there belongs to somebody else, and the pair cannot get its owner' }
    }
    if ($like) {
      $acl = New-Object Security.AccessControl.FileSecurity
      $acl.SetSecurityDescriptorSddlForm((Get-Item -Force -LiteralPath $like).GetAccessControl('Access').GetSecurityDescriptorSddlForm('Access'), 'Access')
      (Get-Item -Force -LiteralPath $to).SetAccessControl($acl)
    }
  } finally { $file.Close() }
}
`

// markWindows makes the mark for the restart, as norca_set_mark does it.
const markWindows = "if ($mark) { Drop $mark; New-Item -ItemType File -Path $mark -Value $seen | Out-Null }\n"

// uploadPlace is the start of the name of the directory of an upload. uploadSuffix is that of the
// directory in which a change is prepared, beside its file, and the parts of it.
const (
	uploadPlace  = "norca-send-ca."
	uploadSuffix = ".norca-"
	hex16        = "[0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f][0-9a-f]"
)

// safePosix are the functions of each script that writes. The scripts run as root, in a directory
// that can belong to somebody else, who can exchange each name in it at any moment. So a script goes
// into the directory and looks where it is: a shell stays in its directory, whoever renames it. It
// prepares each file in a directory of its own there, which nobody else can open, and moves it to
// "..". That is a rename, which never follows a link. It works with a second name of an old file, as
// a copy is no atomic look: cp of busybox can take the rights of one file and the text of another.
const safePosix = `set -e
umask 077
norca_fail() { echo "$1" >&2; exit 1; }
norca_in() {
  cd -P "${1:-/}" || norca_fail "the directory ${1:-/} cannot be opened"
  [ "$(pwd -P)" = "${1:-/}" ] || norca_fail "somebody changes the path ${1:-/} now, and it leads to another directory"
}
norca_own() (
  set -f
  set -- $(ls -ldn .)
  case $1 in drwx------*|drwx--S---*) [ "$3" = "$(id -u)" ] ;; *) false ;; esac
)
norca_back() {
  norca_in "$1/$2"
  norca_own || norca_fail "somebody changes the directory $1 now"
}
norca_stage() {
  norca_in "$1"
  mkdir -m 0700 "./$2"
  norca_back "$1" "$2"
  mkdir norca-old norca-new
}
norca_unstage() (
  norca_in "$1/$2" && norca_own && rm -rf ./norca-old ./norca-new && cd / && rmdir "$1/$2"
) 2>/dev/null
norca_there() { [ -e "../$1" ] || [ -L "../$1" ]; }
norca_links() ( # root can link each file, unless the file system has no such links
  [ "$(id -u)" = 0 ] && : >norca-old/.norca && ln norca-old/.norca norca-old/.norca-link && rm -f norca-old/.norca norca-old/.norca-link
) 2>/dev/null
norca_pin() {
  if [ -L "../$1" ] || [ ! -f "../$1" ]; then norca_fail "$1 is a link now, or no file"; fi
  if ! ln "../$1" "$2" 2>/dev/null; then
    if norca_links; then norca_fail "somebody changes $1 now"; fi
    cp -pP "../$1" "$2"
  fi
  if [ -L "$2" ] || [ ! -f "$2" ]; then norca_fail "$1 is a link now, or no file"; fi
}
norca_put() { # mv refuses two names of one file
  if [ "$1" -ef "../${1##*/}" ]; then rm -f "$1"; else mv -f "$1" ..; fi
}
norca_ids() ( set -f; set -- $(ls -ldn "$1"); echo "$3:$4" )
norca_give() {
  if [ "$(norca_ids "$2")" != "$1" ]; then chown -h "$1" "$2" || norca_fail "$3"; fi
}
norca_set_mark() ( norca_in "$1"; rm -f "./$2"; set -C; printf %s "$norca_seen" >"./$2" )
trap 'exit 1' HUP INT TERM
`

// place is the directory of a file and its name there. The root directory is "".
func place(p string) (dir, name string) {
	i := strings.LastIndex(p, "/")
	return p[:max(i, 0)], p[i+1:]
}

// vars gives a script its values.
func (m remoteFiles) vars(values ...[2]string) string {
	line := "norca_%s=%s\n"
	if m.windows {
		line = "$%s = %s\n"
	}
	var res strings.Builder
	for _, v := range values {
		fmt.Fprintf(&res, line, v[0], m.quote(v[1]))
	}
	return res.String()
}

// uploadScript is the name of a script in an upload. cmd.exe, the usual shell of SSH on Windows,
// takes 8191 characters, and the scripts there are longer.
const uploadScript = "run.ps1"

// runUpload runs the script of an upload, which finds the other parts in $up, and removes them all. A
// scanner can have one of them open for a moment, so it tries that twice.
func (m remoteFiles) runUpload(what, up string) error {
	cmd := windowsStops + "$up = " + m.quote(up) + "; try { & ([scriptblock]::Create([IO.File]::ReadAllText(\"$up\\" + uploadScript + "\"))) } " +
		"finally { Remove-Item -Force -Recurse -ErrorAction SilentlyContinue -LiteralPath $up; " +
		"if (Test-Path -LiteralPath $up) { Start-Sleep 1; Remove-Item -Force -Recurse -LiteralPath $up } }"
	if out, err := connector.Change(m.conn, what, cmd); err != nil {
		return errors.Join(fmt.Errorf("%w (output: %s)", err, strings.TrimSpace(out)), m.removeUpload(up))
	}
	return nil
}

// uploadPart is a file of an upload.
type uploadPart struct {
	name    string
	content []byte
}

// upload puts files into a new directory that only the login can open, and the administrators, away
// from the directories of others. The scripts take them from there.
func (m remoteFiles) upload(parts ...uploadPart) (string, error) {
	cmd := "umask 077\nnorca_dir=$(mktemp -d " + m.quote(m.tempDir()+"/"+uploadPlace+"XXXXXX") + ") && cd -P \"$norca_dir\" && printf 'norca-up %s\\n' \"$(pwd -P)\""
	sep := "/"
	if m.windows {
		sep = `\`
		cmd = windowsStops + "$dir = " + windowsTemp + " + '" + uploadPlace + callName() + `'
$acl = New-Object Security.AccessControl.DirectorySecurity
$acl.SetSecurityDescriptorSddlForm("D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;FA;;;$([Security.Principal.WindowsIdentity]::GetCurrent().User.Value))", 'Access')
[IO.Directory]::CreateDirectory($dir, $acl) | Out-Null
'norca-up ' + $dir`
	}
	out, err := connector.ChangeStdout(m.conn, "a directory for an upload is made", cmd)
	if err != nil {
		return "", fmt.Errorf("the machine has no place for an upload: %w (output: %s)", err, strings.TrimSpace(out))
	}
	_, up, ok := strings.Cut(strings.TrimRight(out, "\r\n"), "norca-up ")
	if !ok || !strings.HasPrefix(up, "/") && !m.windows {
		return "", errors.New("the machine has no place for an upload: it gave no answer")
	}
	for _, p := range parts {
		if err := m.conn.CopyFile(bytes.NewReader(p.content), up+sep+p.name, 0o600); err != nil {
			return "", errors.Join(err, m.removeUpload(up))
		}
	}
	return up, nil
}

func (m remoteFiles) removeUpload(up string) error {
	cmd := "rm -rf " + m.quote(up)
	if m.windows {
		cmd = windowsStops + "if (Test-Path -LiteralPath " + m.quote(up) + ") { Remove-Item -Force -Recurse -LiteralPath " + m.quote(up) + " }"
	}
	if out, err := connector.Change(m.conn, up+" is removed", cmd); err != nil {
		return fmt.Errorf("%s cannot be removed: %w (output: %s)", up, err, strings.TrimSpace(out))
	}
	return nil
}

func (m remoteFiles) tempDir() string {
	if m.temp != "" {
		return m.temp
	}
	return connector.CopyTempDir
}

// windowsTemp is the temporary directory of the login, with a "\" at the end. Each login can make a
// directory in that of the system, but only an administrator can see and remove it there.
const windowsTemp = "[IO.Path]::GetTempPath()"

// keep puts a copy of each file beside it, in the place of an older copy. The old copies go together
// at the end, so all of them are of one moment, and a client can go back to them.
func (m remoteFiles) keep(paths ...string) error {
	if !m.windows {
		return m.keepPosix(paths)
	}
	var copies, moves, tmps []string
	for _, p := range paths {
		from, tmp, to := m.quote(p), m.quote(p+keptSuffix+"-"+callName()), m.quote(p+keptSuffix)
		tmps = append(tmps, tmp)
		copies = append(copies, putWindows+m.hold(p)+"Put "+from+" "+tmp+" "+from)
		moves = append(moves, m.hold(p)+"Place "+tmp+" "+to)
	}
	// The shell takes no longer command, so each copy is one.
	for _, cmd := range append(copies, strings.Join(moves, "; ")) {
		if out, err := connector.Change(m.conn, "a copy of "+strings.Join(paths, ", ")+" is kept", holdWindows+cmd); err != nil {
			_, _ = connector.Change(m.conn, "the copies that are not whole are removed",
				windowsStops+"Remove-Item -Force -ErrorAction SilentlyContinue -LiteralPath "+strings.Join(tmps, ", "))
			return fmt.Errorf("a copy of the old file cannot be kept: %w (output: %s)", err, strings.TrimSpace(out))
		}
	}
	return nil
}

func (m remoteFiles) keepPosix(paths []string) error {
	var ends, copies, moves strings.Builder
	for _, p := range paths {
		dir, name := place(p)
		stage := name + uploadSuffix + callName()
		fmt.Fprintf(&ends, " norca_unstage %s %s || :;", m.quote(dir), m.quote(stage))
		fmt.Fprintf(&copies, "norca_copy %s %s %s\n", m.quote(dir), m.quote(stage), m.quote(name))
		fmt.Fprintf(&moves, "norca_kept %s %s %s\n", m.quote(dir), m.quote(stage), m.quote(name))
	}
	cmd := safePosix + "norca_end() { cd /;" + ends.String() + " }\ntrap norca_end EXIT\n" +
		`norca_copy() { norca_stage "$1" "$2"; norca_pin "$3" "norca-old/$3"; cp -p "norca-old/$3" "norca-new/$3` + keptSuffix + `"; }` + "\n" +
		`norca_kept() { norca_back "$1" "$2"; norca_put "norca-new/$3` + keptSuffix + `"; }` + "\n" + copies.String() + moves.String()
	if out, err := connector.Change(m.conn, "a copy of "+strings.Join(paths, ", ")+" is kept", cmd); err != nil {
		return fmt.Errorf("a copy of the old file cannot be kept: %w (output: %s)", err, strings.TrimSpace(out))
	}
	return nil
}

// leftPosix names what runs that were cut off left there: the directories beside a file, and those
// of an upload with the file that a copy with sudo has under the name of its user.
const leftPosix = `norca_left() {
  for norca_old in "$1` + uploadSuffix + `"` + hex16 + ` "$norca_temp/` + uploadPlace + `"??????; do
    if [ -d "$norca_old" ] && [ ! -L "$norca_old" ]; then
      case $norca_old in "$1` + uploadSuffix + `"*) ;; *) [ -O "$norca_old" ] || continue ;; esac
      printf 'norca-left %s\n' "$norca_old"
    fi
  done
  for norca_old in "$norca_temp/` + connector.CopyTempPrefix + `"` + hex16 + `; do
    if [ -f "$norca_old" ] && [ "$(set -f; set -- $(ls -ldn "$norca_old"); echo "$3")" = "${SUDO_UID:-$(id -u)}" ]; then
      printf 'norca-left %s\n' "$norca_old"
    fi
  done
}
`

const cleanPosix = `set +e
norca_older() { [ -n "$(find "$1" -prune -mmin +60 2>/dev/null)" ]; }
norca_clean() (
  norca_in "$1"
  for norca_old in "./$2` + uploadSuffix + `"` + hex16 + `; do
    norca_old=${norca_old#./}
    if ( norca_in "$1/$norca_old" && norca_own && norca_older . ); then norca_unstage "$1" "$norca_old"; fi
  done
) 2>/dev/null
for norca_old in "$norca_temp/` + uploadPlace + `"??????; do
  if [ -d "$norca_old" ] && [ ! -L "$norca_old" ] && [ -O "$norca_old" ] && norca_older "$norca_old"; then rm -rf "$norca_old"; fi
done
for norca_old in "$norca_temp/` + connector.CopyTempPrefix + `"` + hex16 + `; do
  if [ -f "$norca_old" ] && norca_older "$norca_old"; then rm -f "$norca_old"; fi
done
`

// leftWindows are functions that find what runs that were cut off left there: Left the files beside a
// file, and Uploads the directories of uploads. If the login may not see what is there, that is an
// error, as one of them can be a private key. The place can be one where everybody can make a directory
// or a link with such a name, so it has to be a directory of the administrators or of the login. A
// command line has little room: ? is Where-Object.
const leftWindows = ownerWindows + `function List($dir, $name) {
  if (Test-Path -LiteralPath $dir) { Get-ChildItem -Force -LiteralPath $dir | ? { $_.Name -match $name } }
}
function Left($dir, $name) { List $dir ('^' + [regex]::Escape($name) + '\.(norca|before-send-ca)-[0-9a-f]{16}$') | ? { -not $_.PSIsContainer } }
function Uploads {
  List (` + windowsTemp + `) '^norca-send-ca\.[0-9a-f]{16}$' | ? { $_.PSIsContainer -and -not $_.LinkType -and 'S-1-5-32-544', $me -contains $(try { Owner $_.FullName } catch { }) }
}
`

// cleanWindows removes the old ones. A name that became a link meanwhile is not followed: only the
// directories of uploads, which are closed for others, go with what is in them.
const cleanWindows = `foreach ($item in $left) {
  if ($item.LastWriteTime -lt (Get-Date).AddHours(-1)) { Remove-Item -Force -Recurse:$item.PSIsContainer -ea 0 -LiteralPath $item.FullName }
  if (Test-Path -LiteralPath $item.FullName) { 'norca-left ' + $item.FullName }
}
`

// clean removes the files of its own that earlier runs left beside these when their connection
// broke: one of them can be a private key. Those of a run that works now are younger. It returns
// what is still there.
func (m remoteFiles) clean(paths ...string) ([]string, error) {
	var cmd strings.Builder
	if m.windows {
		cmd.WriteString(windowsStops + leftWindows + "$left = @(Uploads)\n")
		for _, p := range paths {
			i := strings.LastIndexAny(p, `\/`) + 1
			fmt.Fprintf(&cmd, "$left += @(Left %s %s)\n", m.quote(p[:i]), m.quote(p[i:]))
		}
		cmd.WriteString(cleanWindows)
	} else {
		cmd.WriteString("norca_temp=" + m.quote(m.tempDir()) + "\n" + safePosix + leftPosix + cleanPosix)
		for _, p := range paths {
			dir, name := place(p)
			fmt.Fprintf(&cmd, "norca_clean %s %s\nnorca_left %s\n", m.quote(dir), m.quote(name), m.quote(p))
		}
	}
	cmd.WriteString("echo norca-end")
	out, err := connector.ChangeStdout(m.conn, "files of an earlier run that was cut off are removed", cmd.String())
	if err != nil {
		return nil, fmt.Errorf("the files of an earlier run cannot be removed: %w (output: %s)", err, strings.TrimSpace(out))
	}
	var left []string
	for line := range strings.Lines(out) {
		if name, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "norca-left "); ok && !slices.Contains(left, name) {
			left = append(left, name)
		}
	}
	if !strings.Contains(out, "norca-end") {
		return nil, errors.New("the files of an earlier run cannot be removed: the machine gave no answer")
	}
	return left, nil
}

// replacePosix puts the upload in the place of the file. The new file begins as a copy of the old
// one, which has its owner, mode, access list and label, also where stat has other flags. The old
// file has to be the one that the deployer read: a part of its text goes into the new one, and that
// must not be the text of a file that its owner could not read.
const replacePosix = `norca_staged=
norca_end() { cd /; if [ -n "$norca_staged" ]; then norca_unstage "$norca_dir" "$norca_stage" || :; fi; rm -rf "$norca_up"; }
trap norca_end EXIT
norca_staged=yes
norca_stage "$norca_dir" "$norca_stage"
norca_new=norca-new/$norca_name
if [ "$norca_there" = yes ]; then
  norca_file=norca-old/$norca_name
  norca_pin "$norca_name" "$norca_file"
  if [ -e "$norca_up/was" ] && [ "$(cat "$norca_file"; echo x)" != "$(cat "$norca_up/was"; echo x)" ]; then
    norca_fail 'somebody changed the file since it was read. Run the command again'
  fi
  norca_mode=$(stat -c %a "$norca_file" 2>/dev/null) || norca_mode=$(stat -f %Lp "$norca_file")
  cp -p "$norca_file" "$norca_new"
  norca_give "$(norca_ids "$norca_file")" "$norca_new" 'the file belongs to somebody else, and its owner cannot be kept'
  chmod u+w "$norca_new"
  cat "$norca_up/new" >"$norca_new"
  chmod "$norca_mode" "$norca_new"
  chcon --reference="$norca_file" "$norca_new" 2>/dev/null || :
else
  if norca_there "$norca_name"; then norca_fail 'somebody made the file since the look at it. Run the command again'; fi
  ( set -C; cat "$norca_up/new" >"$norca_new" )
  chmod 0644 "$norca_new"
fi
if [ -n "$norca_mark" ]; then norca_set_mark "$norca_mark_dir" "$norca_mark"; fi
norca_put "$norca_new"`

// replaceWindows is replacePosix for Windows. IO.File.Replace gives the new file the access list of
// the old one. The upload goes at the end, also after an error.
const replaceWindows = `
  if ($there) {
    if (Test-Path -LiteralPath "$up\was") {
      $texts = @($path, "$up\was") | ForEach-Object { [Convert]::ToBase64String([IO.File]::ReadAllBytes($_)) }
      if ($texts[0] -cne $texts[1]) { throw 'somebody changed the file since it was read. Run the command again' }
    }
    Put "$up\new" $new $path
  } else { [IO.File]::WriteAllBytes($new, [IO.File]::ReadAllBytes("$up\new")) }
  ` + markWindows + `
  if ($there) { [IO.File]::Replace($new, $path, [NullString]::Value) } else { [IO.File]::Move($new, $path) }
} finally { Drop $new }`

// replace writes a file, whole or not at all. If a service has to restart then, mark is the file
// that says so. It is there before the new file is.
func (m remoteFiles) replace(f remoteFile, content []byte, mark string) error {
	if err := m.replaceNow(f, content, mark); err != nil {
		return fmt.Errorf("%s cannot be written: %w", f.path, err)
	}
	return nil
}

func (m remoteFiles) replaceNow(f remoteFile, content []byte, mark string) error {
	parts, there := []uploadPart{{"new", content}}, ""
	if f.data != nil {
		parts = append(parts, uploadPart{"was", f.data})
	}
	if f.there {
		there = "yes"
	}
	if m.windows {
		script := holdWindows + putWindows + m.vars([2]string{"path", f.path}, [2]string{"new", f.path + uploadSuffix + callName()},
			[2]string{"there", there}, [2]string{"mark", mark}, [2]string{"seen", m.seen}) + "try {\n" + m.hold(f.path) + replaceWindows
		up, err := m.upload(append(parts, uploadPart{uploadScript, []byte(script)})...)
		if err != nil {
			return err
		}
		return m.runUpload(f.path+" is written", up)
	}
	up, err := m.upload(parts...)
	if err != nil {
		return err
	}
	dir, name := place(f.path)
	markDir, markName := place(mark)
	cmd := safePosix + m.vars([2]string{"dir", dir}, [2]string{"name", name}, [2]string{"there", there}, [2]string{"up", up},
		[2]string{"mark_dir", markDir}, [2]string{"mark", markName}, [2]string{"seen", m.seen}, [2]string{"stage", name + uploadSuffix + callName()}) + replacePosix
	if out, err := connector.Change(m.conn, f.path+" is written", cmd); err != nil {
		return errors.Join(fmt.Errorf("%w (output: %s)", err, strings.TrimSpace(out)), m.removeUpload(up))
	}
	return nil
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
