// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package programs

import (
	"regexp"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/scripts"
)

const (
	// WindowsDir is the directory of the record on a Windows node.
	WindowsDir = scripts.WindowsDeployerDir
	// WindowsRecordPath is the record on a Windows node.
	WindowsRecordPath = WindowsDir + `\programs.json`

	// maxWindowsCommand is the longest command that cmd.exe takes, the shell
	// of the OpenSSH server of Windows, less some room for its own part.
	maxWindowsCommand = 8000

	// The longest path of a file and of a new directory, and what new_dir
	// adds to a name: a dot and 32 characters.
	maxWindowsPath = 259
	maxWindowsDir  = 247
	newDirSuffix   = 33
)

// The accounts by their SIDs, which do not depend on the language of Windows.
const (
	sidAdministrators   = "S-1-5-32-544"
	sidSystem           = "S-1-5-18"
	sidUsers            = "S-1-5-32-545"
	sidTrustedInstaller = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
)

var (
	// windowsTrusted are the accounts that can own and change the
	// directories, and windowsOwner owns what the deployer makes. The tests
	// on a machine without administrator rights change them.
	windowsTrusted = []string{sidAdministrators, sidSystem, sidTrustedInstaller}
	windowsOwner   = sidAdministrators
)

// windowsFunction is a function of PowerShell with its name.
type windowsFunction struct{ name, text string }

// windowsFunctions are the commands on a Windows node, those that others use
// first. They are short: a command line has little room.
//
// The rights in the numbers: 0xD0156 is every right to change a file or a
// directory, or what is in it (write and append data and attributes, delete,
// delete children, change the rights and the owner). In the root of a drive
// Windows lets the users make directories, which changes none of the present
// ones: 0xD0040 leaves that out. 0x50000000 are the generic rights to write
// and to do all.
var windowsFunctions = []windowsFunction{
	{"die", `function die($m) { [Console]::Out.WriteLine("error $m"); exit 1 }`},
	{"item", `function item($p) { Get-Item -Force -ErrorAction SilentlyContinue -LiteralPath $p }`},
	{"discard", `function discard($p) { Remove-Item -Force -ErrorAction SilentlyContinue -LiteralPath $p }`},
	{"sid", `function sid($s) { New-Object Security.Principal.SecurityIdentifier $s }`},
	// The current user is the administrator that the deployer logs in as.
	{"trust_login", `function trust_login { $script:ok += [Security.Principal.WindowsIdentity]::GetCurrent().User.Value }`},
	{"unsafe", `function unsafe($i, $mask) {
  $t = [Security.Principal.SecurityIdentifier]
  $a = $i.GetAccessControl('Owner, Access')
  $o = $a.GetOwner($t).Value
  if ($ok -notcontains $o) { return "belongs to $(who $o) and not to the Administrators or SYSTEM" }
  foreach ($r in $a.GetAccessRules($true, $true, $t)) {
    $s = $r.IdentityReference.Value
    if ($r.AccessControlType -eq 'Allow' -and $ok -notcontains $s -and -not ([int]$r.PropagationFlags -band 2) -and ([int]$r.FileSystemRights -band ($mask -bor 0x50000000))) { return "can be changed by $(who $s)" }
  }
}`},
	{"who", `function who($s) { try { (sid $s).Translate([Security.Principal.NTAccount]).Value } catch { $s } }`},
	// The test of one directory of a path, which must be there.
	{"check_dir", `function check_dir($p) {
  $i = item $p
  if (-not $i.PSIsContainer) { die "$p is no directory" }
  $bad = unsafe $i $(if ($p.Length -gt 3) { 0xD0156 } else { 0xD0040 })
  if ($bad) { die "$p $bad" }
}`},
	// The test of everything in a directory. An upload belongs to the login
	// user until it is placed. $ok is a new variable here, which += would not fill.
	{"check_files", `function check_files($d, $mask) {
  $ok = $ok + [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
  foreach ($i in Get-ChildItem -Force -Recurse -LiteralPath $d) {
    $bad = unsafe $i $mask
    if ($bad) { die "$($i.FullName) $bad" }
  }
}`},
	{"real_dir", `function real_dir($how, $p) {
  $rest = $p.Replace('/', '\'); $cur = ''; $links = 0
  while ($rest) {
    $n, $rest = $rest.Split('\', 2)
    if (-not $n -or $n -eq '.') { continue }
    $next = if ($cur) { $cur.TrimEnd('\') + '\' + $n } else { $n + '\' }
    $i = item $next
    if ($i -and $how -eq 'checked') {
      if (-not $cur -and ([IO.DriveInfo]$next).DriveType -ne 'Fixed') { die "$next is no fixed drive" }
      check_dir $next
    }
    if ($i -and 'Junction', 'SymbolicLink' -contains $i.LinkType) {
      $to = [string]@($i.Target)[0] -replace '^\\\\\?\\', ''
      if ($to -like 'Volume{*') {
        if ($how -eq 'checked') { die "$next is the mount point of a volume: use its drive letter" }
      } else {
        if (++$links -gt 40) { die "$p has too many links" }
        $to = [IO.Path]::GetFullPath([IO.Path]::Combine($cur, $to))
        if ($to -notmatch '^[A-Za-z]:') { $cur = $to; break }
        $rest = $to + '\' + $rest; $cur = ''
        continue
      }
    }
    $cur = $next
  }
  $how + ' ' + [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($cur))
}`},
	// The directories of the system where this Windows has them.
	{"system_dirs", `function system_dirs {
  foreach ($p in $env:SystemRoot, $env:ProgramFiles, ${env:ProgramFiles(x86)}, $env:ProgramData, [IO.Path]::GetDirectoryName($env:PUBLIC)) {
    if ($p) { real_dir 'system' $p }
  }
}`},
	{"dir_state", `function dir_state($d) { if (item $d) { 'dir ok' } else { 'dir none' } }`},
	{"file_state", `function file_state($d, $n) {
  $f = "$d\$n.exe"; $i = item $f; $h = '-'; $r = '-'
  $o = if (item "$f.old") { 'old' } else { '-' }
  $k = if (-not $i) { 'none' } elseif ($i.LinkType -and $i.LinkType -ne 'HardLink') { 'link' } elseif ($i.PSIsContainer) { 'other' } else { 'program' }
  if ($k -eq 'program') {
    $h = (Get-FileHash -Algorithm SHA256 -LiteralPath $f).Hash.ToLower()
    $r = if (unsafe $i 0xD0156) { 'other' } else { 'ok' }
  }
  "file $k $h $r $o"
}`},
	// The rights of a directory of the deployer.
	{"rights", `function rights($users) {
  $a = New-Object Security.AccessControl.DirectorySecurity
  $a.SetAccessRuleProtection($true, $false)
  $a.SetOwner((sid $me))
  $all = @(@($me, 'FullControl'), @('S-1-5-18', 'FullControl'))
  if ($users) { $all += , @('S-1-5-32-545', 'ReadAndExecute') }
  foreach ($r in $all) {
    $a.AddAccessRule((New-Object Security.AccessControl.FileSystemAccessRule (sid $r[0]), $r[1], 'ContainerInherit, ObjectInherit', 'None', 'Allow'))
  }
  $a
}`},
	// Every user can make directories in the root of a drive. So a new one is
	// made under a name that nobody can know, with its rights, and then gets
	// its own name, which fails when that is taken.
	{"new_dir", `function new_dir($p, $a) {
  if (item $p) { return }
  $t = "$p." + [guid]::NewGuid().ToString('N')
  [void][IO.Directory]::CreateDirectory($t, $a)
  try { [IO.Directory]::Move($t, $p); 'dir made' }
  catch { discard $t; if (-not (item $p)) { throw } }
}`},
	// make_dir tests a directory that is there, with what is in it, before it
	// changes the rights. It says when it made the directory.
	{"make_dir", `function make_dir($d) {
  $a = rights $true; $cur = ''
  foreach ($n in $d.Split('\')) {
    $cur = if ($cur) { $cur.TrimEnd('\') + '\' + $n } else { $n + '\' }
    $made = new_dir $cur $a
    if ((item $cur).LinkType) { die "$cur is a link" }
    check_dir $cur
  }
  check_files $d 0xD0156
  (item $d).SetAccessControl($a)
  $made
}`},
	// A user can make directories in C:\ProgramData. So the record counts only
	// when the directory and the file belong to an administrator.
	{"check_record", `function check_record($d) {
  trust_login
  $i = item $d
  if (-not $i) { return }
  if ($i.LinkType -or -not $i.PSIsContainer) { die "$d is no directory" }
  $bad = unsafe $i 0
  if ($bad) { die "$d $bad" }
  $i = item "$d\programs.json"
  if (-not $i) { return }
  if ($i.PSIsContainer -or $i.LinkType) { die "$d\programs.json is no file" }
  $bad = unsafe $i 0xD0156
  if ($bad) { die "$d\programs.json $bad" }
}`},
	// The parent of this directory is C:\ProgramData, where every user can make
	// files and directories. Only the owners of what is there count.
	{"secure_dir", `function secure_dir($d) {
  $a = rights $false
  [void](new_dir $d $a)
  check_record $d
  check_files $d 0
  (item $d).SetAccessControl($a)
  discard "$d\programs.json.norca-new"
}`},
	{"move_record", `function move_record($f) {
  if (Test-Path -LiteralPath $f) { [IO.File]::Replace("$f.norca-new", $f, [NullString]::Value) } else { [IO.File]::Move("$f.norca-new", $f) }
}`},
	{"remove_record", `function remove_record($f) { if (Test-Path -LiteralPath $f) { Remove-Item -Force -LiteralPath $f } }`},
	{"clean", `function clean($d, $n) { discard "$d\.$n.exe.norca-new"; discard "$d\$n.exe.old" }`},
	// own gives a file of the deployer its rights, those of its directory.
	{"own", `function own($d, $n) { own_file "$d\$n.exe" }`},
	{"own_file", `function own_file($p) {
  $a = New-Object Security.AccessControl.FileSecurity
  $a.SetOwner((sid $me)); $a.SetAccessRuleProtection($false, $false)
  (Get-Item -Force -LiteralPath $p).SetAccessControl($a)
}`},
	// Windows cannot overwrite a program that runs, but it can rename it.
	{"place", `function place($d, $n, $s) {
  $t = "$d\$n.exe"; $new = "$d\.$n.exe.norca-new"
  own_file $new
  $h = (Get-FileHash -Algorithm SHA256 -LiteralPath $new).Hash.ToLower()
  if ($h -ne $s) { discard $new; die "$n did not arrive whole: its digest is $h and not $s" }
  if (Test-Path -LiteralPath $t) {
    discard "$t.old"
    if (Test-Path -LiteralPath "$t.old") { discard $new; die "$t.old, the version before the present one, still runs: stop it and apply again" }
    [IO.File]::Move($t, "$t.old")
    try { [IO.File]::Move($new, $t) } catch { [IO.File]::Move("$t.old", $t); throw }
    discard "$t.old"
  } else { [IO.File]::Move($new, $t) }
  "log program $t installed"
}`},
	{"remove", `function remove($d, $n) {
  $t = "$d\$n.exe"
  $i = item $t; $had = $i -or (item "$t.old")
  if ($i.PSIsContainer) { die "$t is a directory, which the deployer did not make" }
  discard "$d\.$n.exe.norca-new"; discard "$t.old"; discard $t
  if ((Test-Path -LiteralPath $t) -and -not (Test-Path -LiteralPath "$t.old")) { [IO.File]::Move($t, "$t.old") }
  if ((Test-Path -LiteralPath $t) -or (Test-Path -LiteralPath "$t.old")) { "warn $t still runs: the next apply deletes it"; 'remove kept' }
  else { if ($had) { "log program $t deleted" }; 'remove done' }
}`},
	{"remove_dir", `function remove_dir($d) { if ((Test-Path -LiteralPath $d) -and -not (Get-ChildItem -Force -LiteralPath $d)) { Remove-Item -Force -LiteralPath $d } }`},
}

var (
	wordRe = regexp.MustCompile(`[A-Za-z_]+`)
	// indentRe is what a function needs only for the reader.
	indentRe = regexp.MustCompile(`\n +`)
)

// windowsScript is the PowerShell of calls with the functions that they use.
func windowsScript(calls []string) string {
	body := strings.Join(calls, "\n")
	used := map[string]bool{}
	var visit func(text string)
	visit = func(text string) {
		for _, w := range wordRe.FindAllString(text, -1) {
			if used[w] {
				continue
			}
			for _, f := range windowsFunctions {
				if f.name == w {
					used[w] = true
					visit(f.text)
				}
			}
		}
	}
	visit(body)
	trusted := make([]string, 0, len(windowsTrusted))
	for _, s := range windowsTrusted {
		trusted = append(trusted, connector.PSQuote(s))
	}
	var b strings.Builder
	// The connector sets this too, but not on the machine of the deployer.
	b.WriteString("$ErrorActionPreference = 'Stop'; $ok = @(" + strings.Join(trusted, ", ") + "); $me = " + connector.PSQuote(windowsOwner) + "\n")
	for _, f := range windowsFunctions {
		if used[f.name] {
			b.WriteString(indentRe.ReplaceAllString(f.text, "\n") + "\n")
		}
	}
	return b.String() + body
}
