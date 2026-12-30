// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// Where a file of a machine really is. The deployer writes there as an administrator, and the
// directory can belong to a user. So a link counts only when nobody else could have made it.

// remoteFile is a file as a machine has it.
type remoteFile struct {
	// path is where the file really is, without a link on the way.
	path string
	// linked: a link led there. link: the last name of the path that was asked for is one.
	linked, link bool
	// there: the file exists. Its directory does in any case.
	there bool
	// open: a restart is open since the last change.
	open bool
	// left are the files of runs that were cut off. One can be a private key.
	left []string
	// readers can read the file, beside its owner and the administrators.
	readers bool
	// data is what the file had when it was read, nil when nobody read it.
	data []byte
}

// mark is the file that says that a restart is open since the last change of the file.
func (f remoteFile) mark() string { return f.path + openSuffix }

// lookPosix goes along the path name by name and says of each link who could change it: the owners
// of the directories on the way, and others who can write to one of them. The group of root counts as
// root, but not with an access list, which is the "+" after the mode: ls shows no more of it. In a
// directory such as /tmp only the owner of a name can change it.
const lookPosix = `norca_who() (
  set -f
  norca_entry=$1/$2
  set -- $(ls -ldn "${1:-/}" 2>/dev/null)
  if [ -z "$4" ]; then echo any; exit 0; fi
  echo "$3"
  case $1 in
    ????????w*) ;;
    ?????w*+) ;;
    ?????w*) if [ "$4" = 0 ]; then exit 0; fi ;;
    *) exit 0 ;;
  esac
  case $1 in ?????????[tT]*) set -- $(ls -ldn "$norca_entry" 2>/dev/null); echo "${3:-any}" ;; *) echo any ;; esac
)
norca_walk() {
  norca_at=
  norca_by=
  norca_links=0
  norca_todo=$norca_file
  while [ -n "$norca_todo" ]; do
    norca_name=${norca_todo%%/*}
    case $norca_todo in */*) norca_todo=${norca_todo#*/} ;; *) norca_todo= ;; esac
    case $norca_name in ''|.) continue ;; ..) norca_at=${norca_at%/*}; continue ;; esac
    if [ "$1" = say ]; then norca_by="$norca_by $(norca_who "$norca_at" "$norca_name")"; fi
    if [ -L "$norca_at/$norca_name" ]; then
      norca_links=$((norca_links + 1))
      if [ "$norca_links" -gt 40 ]; then echo 'norca-is nowhere'; exit 0; fi
      if [ "$1" = say ]; then printf 'norca-link %s\n' "$norca_at/$norca_name"; echo norca-by $norca_by; fi
      norca_to=$(readlink "$norca_at/$norca_name")
      case $norca_to in /*) norca_at= ;; esac
      norca_todo=$norca_to/$norca_todo
    else norca_at=$norca_at/$norca_name; fi
  done
}
norca_walk quiet
if [ "$norca_links" -gt 0 ]; then norca_walk say; fi
norca_dir=${norca_at%/*}/
norca_owner=$norca_at
printf 'norca-at %s\n' "$norca_at"
if [ -L "$norca_file" ]; then echo 'norca-is link'; fi
if [ -d "$norca_at" ]; then echo 'norca-is directory'
elif [ -f "$norca_at" ]; then echo 'norca-is file'
elif [ -e "$norca_at" ]; then echo 'norca-is other'
elif [ -d "$norca_dir" ]; then echo 'norca-is new'; norca_owner=$norca_dir
else echo 'norca-is nowhere'; exit 0; fi
if [ -e "$norca_at` + openSuffix + `" ]; then echo 'norca-is open'; fi
echo "norca-me $(id -u)"
( set -f; set -- $(ls -ldn "$norca_owner"); echo "norca-owner $3"; case $1 in ????r*|???????r*) echo 'norca-reader any' ;; esac )
norca_left "$norca_at"
`

// lookWindows is lookPosix for Windows. A link there can have the owner of what it leads to, so
// those count who can make or remove a name in its directory.
var lookWindows = unindent(leftWindows + `$sid = [Security.Principal.SecurityIdentifier]
$path = [IO.Path]::GetFullPath($file)
for ($n = 0; $n -lt 40; $n++) {
  $names = @(); for ($p = $path; $p; $p = [IO.Path]::GetDirectoryName($p)) { $names = @($p) + $names }
  $to = $null; $by = @()
  foreach ($p in $names) {
    $item = Get-Item -Force -LiteralPath $p -ea 0
    if (-not $item) { break }
    $dir = [IO.Path]::GetDirectoryName($p)
    if ($dir) { $by += Owner $dir }
    if ($dir -and @('SymbolicLink', 'Junction') -contains $item.LinkType -and @($item.Target)[0] -notlike '*Volume{*') {
      foreach ($rule in (Get-Item -Force -LiteralPath $dir).GetAccessControl('Access').GetAccessRules($true, $true, $sid)) {
        if ("$($rule.AccessControlType)" -eq 'Allow' -and -not ([int]$rule.PropagationFlags -band 2) -and [int]$rule.FileSystemRights -band 0x500C0046) { $by += $rule.IdentityReference.Value }
      }
      $to = [IO.Path]::GetFullPath([IO.Path]::Combine($dir, @($item.Target)[0])).TrimEnd('\') + $path.Substring($p.Length)
      'norca-link ' + $p; 'norca-by ' + $by
      if ($n -eq 0 -and $p -eq $path) { 'norca-is link' }
      break
    }
  }
  if (-not $to) { break }
  $path = $to
}
'norca-at ' + $path
$item = Get-Item -Force -LiteralPath $path -ea 0
$dir = [IO.Path]::GetDirectoryName($path)
if ($to) { 'norca-is nowhere' }
elseif ($item -and $item.PSIsContainer) { 'norca-is directory' }
elseif ($item) { 'norca-is file'; 'norca-owner ' + (Owner $path) }
elseif ($dir -and (Test-Path -PathType Container -LiteralPath $dir)) { 'norca-is new'; 'norca-owner ' + (Owner $dir) }
else { 'norca-is nowhere' }
if ($item -and -not $to) { foreach ($rule in $item.GetAccessControl('Access').GetAccessRules($true, $true, $sid)) {
  if ("$($rule.AccessControlType)" -eq 'Allow' -and [int]$rule.FileSystemRights -band 0x90000001) { 'norca-reader ' + $rule.IdentityReference.Value } } }
$left = @(Uploads $temp)
if ($dir) { $left += @(Left $dir ([IO.Path]::GetFileName($path))) }
$left | ForEach-Object { 'norca-left ' + $_.FullName }
if (Test-Path -LiteralPath ($path + '` + openSuffix + `')) { 'norca-is open' }
'norca-me ' + [Security.Principal.WindowsIdentity]::GetCurrent().User.Value`)

// unindent makes a script shorter, as a command line has little room. None of its texts has a line end.
func unindent(script string) string { return regexp.MustCompile(`\n +`).ReplaceAllString(script, "\n") }

// trustedOwners are those who can do everything on a machine anyway.
var trustedOwners = []string{"0", "S-1-5-32-544", "S-1-5-18", "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"}

// remoteLink is a link on the way to a file.
type remoteLink struct {
	path string
	// by are the users that can change it, "any" for users that nobody can name.
	by []string
}

// look finds a file. A path that nobody can write to is an error, and so is a link that somebody
// else than an administrator, the login or the owner of the file could change: they would say
// which file of the machine an administrator writes.
func (m remoteFiles) look(path string) (remoteFile, error) {
	var out string
	var err error
	if m.windows {
		out, err = connector.Query(m.conn, windowsStops+"$file = "+m.quote(path)+"; $temp = "+m.windowsTemp()+"\n"+lookWindows)
	} else {
		out, err = connector.QueryStdout(m.conn, "norca_file="+m.quote(path)+"\nnorca_temp="+m.quote(m.tempDir())+"\n"+leftPosix+lookPosix)
	}
	f := remoteFile{path: path}
	if err != nil {
		return f, fmt.Errorf("%s: %w", path, err)
	}
	var is, me, owner string
	var links []remoteLink
	var readers []string
	for line := range strings.Lines(out) {
		what, value, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		switch what {
		case "norca-at":
			f.path = value
		case "norca-link":
			links = append(links, remoteLink{path: value})
		case "norca-by":
			if len(links) > 0 {
				links[len(links)-1].by = strings.Fields(value)
			}
		case "norca-left":
			f.left = append(f.left, value)
		case "norca-reader":
			readers = append(readers, value)
		case "norca-me":
			me = value
		case "norca-owner":
			owner = value
		case "norca-is":
			switch value {
			case "open":
				f.open = true
			case "link":
				f.link = true
			default:
				is = value
			}
		}
	}
	f.linked = len(links) > 0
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
	known := append([]string{me, owner}, trustedOwners...)
	stranger := func(who string) bool { return !slices.Contains(known, who) }
	f.readers = slices.ContainsFunc(readers, stranger)
	for _, l := range links {
		if len(l.by) == 0 || slices.ContainsFunc(l.by, stranger) {
			return f, fmt.Errorf("%s stays as it is: %s is a link, and somebody else than an administrator or the owner of the file "+
				"could change where it leads. Name the file without this link", path, l.path)
		}
	}
	return f, nil
}
