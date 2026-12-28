// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package programs

import (
	"github.com/bacanoo-io/norca-deployer/internal/platform/scripts"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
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

// windowsFunctions are the commands on a Windows node that windowsdir does not
// have. The numbers are explained there.
var windowsFunctions = []windowsdir.Function{
	{Name: "real_dir", Text: `function real_dir($how, $p) {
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
	{Name: "system_dirs", Text: `function system_dirs {
  foreach ($p in $env:SystemRoot, $env:ProgramFiles, ${env:ProgramFiles(x86)}, $env:ProgramData, [IO.Path]::GetDirectoryName($env:PUBLIC)) {
    if ($p) { real_dir 'system' $p }
  }
}`},
	{Name: "dir_state", Text: `function dir_state($d) { if (item $d) { 'dir ok' } else { 'dir none' } }`},
	{Name: "file_state", Text: `function file_state($d, $n) {
  $f = "$d\$n.exe"; $i = item $f; $h = '-'; $r = '-'
  $o = if (item "$f.old") { 'old' } else { '-' }
  $k = if (-not $i) { 'none' } elseif ($i.LinkType -and $i.LinkType -ne 'HardLink') { 'link' } elseif ($i.PSIsContainer) { 'other' } else { 'program' }
  if ($k -eq 'program') {
    $h = (Get-FileHash -Algorithm SHA256 -LiteralPath $f).Hash.ToLower()
    $r = if (unsafe $i 0xD0156) { 'other' } else { 'ok' }
  }
  "file $k $h $r $o"
}`},
	// A user can make directories in C:\ProgramData. So the record counts only
	// when the directory and the file belong to an administrator.
	{Name: "check_record", Text: `function check_record($d) {
  if (-not (item $d)) { return }
  check_owner $d 0
  $i = item "$d\programs.json"
  if (-not $i) { return }
  if ($i.PSIsContainer -or $i.LinkType) { die "$d\programs.json is no file" }
  $bad = unsafe $i 0xD0156
  if ($bad) { die "$d\programs.json $bad" }
}`},
	{Name: "move_record", Text: `function move_record($f) {
  if (Test-Path -LiteralPath $f) { [IO.File]::Replace("$f.norca-new", $f, [NullString]::Value) } else { [IO.File]::Move("$f.norca-new", $f) }
}`},
	{Name: "remove_record", Text: `function remove_record($f) { if (Test-Path -LiteralPath $f) { Remove-Item -Force -LiteralPath $f } }`},
	{Name: "clean", Text: `function clean($d, $n) { discard "$d\.$n.exe.norca-new"; discard "$d\$n.exe.old" }`},
	// own gives a file of the deployer its rights, those of its directory.
	{Name: "own", Text: `function own($d, $n) { own_file "$d\$n.exe" }`},
	{Name: "own_file", Text: `function own_file($p) {
  $a = New-Object Security.AccessControl.FileSecurity
  $a.SetOwner((sid $me)); $a.SetAccessRuleProtection($false, $false)
  (Get-Item -Force -LiteralPath $p).SetAccessControl($a)
}`},
	// Windows cannot overwrite a program that runs, but it can rename it.
	{Name: "place", Text: `function place($d, $n, $s) {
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
	{Name: "remove", Text: `function remove($d, $n) {
  $t = "$d\$n.exe"
  $i = item $t; $had = $i -or (item "$t.old")
  if ($i.PSIsContainer) { die "$t is a directory, which the deployer did not make" }
  discard "$d\.$n.exe.norca-new"; discard "$t.old"; discard $t
  if ((Test-Path -LiteralPath $t) -and -not (Test-Path -LiteralPath "$t.old")) { [IO.File]::Move($t, "$t.old") }
  if ((Test-Path -LiteralPath $t) -or (Test-Path -LiteralPath "$t.old")) { "warn $t still runs: the next apply deletes it"; 'remove kept' }
  else { if ($had) { "log program $t deleted" }; 'remove done' }
}`},
	{Name: "remove_dir", Text: `function remove_dir($d) { if ((Test-Path -LiteralPath $d) -and -not (Get-ChildItem -Force -LiteralPath $d)) { Remove-Item -Force -LiteralPath $d } }`},
}

// windowsScript is the PowerShell of calls with the functions that they use.
func windowsScript(calls []string) string { return windowsdir.Script(calls, windowsFunctions...) }
