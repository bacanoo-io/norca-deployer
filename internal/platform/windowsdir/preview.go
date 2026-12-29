// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package windowsdir

import (
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
)

// readOnly are the places where the functions write, by their function, each
// with what stands there in a preview. The rest of the text is the same, so
// that a preview decides as the apply does. In an apply a directory that a call
// needs was made by an earlier one; in a preview it can be missing, and then
// the call that would make it says so and the others are silent.
var readOnly = map[string][]struct{ writes, reads string }{
	"new_dir": {{`  $t = "$p." + [guid]::NewGuid().ToString('N')
  [void][IO.Directory]::CreateDirectory($t, $a)
  try { [IO.Directory]::Move($t, $p); 'dir made' }
  catch { discard $t; if (-not (item $p)) { throw } }
`, "  'dir made'\n"}},
	"base_dir": {{`{ "changed $d" }`, `{ "changed $d"; return }`}},
	"own_dir":  {{`{ "changed $d" }`, `{ "changed $d"; return }`}},
	// secure_dir says nothing in an apply. The files of a directory that others
	// can still open are tested after it got its rights.
	"secure_dir": {
		{`[void](new_dir $d $a)`, `if (new_dir $d $a) { "changed $d"; return }`},
		{`  (item $d).SetAccessControl($a)
`, `  if ((entries (item $d).GetAccessControl(6)) -ne (entries $a)) { "changed $d"; return }
`},
	},
	"is_closed": {{`(item $d).GetAccessControl(2)`, `$i = item $d; $i -and $i.GetAccessControl(2)`}},
	"make_open": {
		{`  if (-not $closed) { [void][IO.Directory]::CreateDirectory($d); return }
  $a = (item $env:ProgramData).GetAccessControl(2)
  $a.SetAccessRuleProtection($true, $true); $a.SetOwner($sid::new($me))
  if (new_dir $d $a) { "changed $d" }
`, "  \"changed $d\"\n"},
	},
	"keep_dir": {
		{`  $i = item $d; $a =`, `  $i = item $d
  if (-not $i) { return }
  $a =`},
		{`$i.SetAccessControl($a); "changed $d"`, `"changed $d"`},
	},
	"test_alloc": {{`  $p = alloc_of $d
`, `  if (-not (item $d)) { return }
  $p = alloc_of $d
`}},
	"keep_alloc": {
		{`  $p = alloc_of $d
`, `  if (-not (item $d)) { return }
  $p = alloc_of $d
`},
		{`$i.SetAccessControl($a); "changed $p"`, `"changed $p"`},
	},
	// The second test comes after the directory got its rights. As long as
	// others have an entry there, what is in it can have that one too, and the
	// apply takes it away before it tests.
	"test_dir": {{`  if ($mask -eq 0xD0040 -and -not (foreign (item $d).GetAccessControl(2) 1)) { return }
`, `  if (-not (item $d)) { return }
  $f = foreign (item $d).GetAccessControl(2) 1
  if ($mask -eq 0xD0040) { if (-not $f) { return } } elseif ($f | ? { $_ -ne $svc }) { return }
`}},
	"tell_dir": {{`  $a = rights $more; $was =`, `  if (-not (item $d)) { return }
  $a = rights $more; $was =`}},
	"lock_dir": {
		{`  check_owner $d 0
  $i = item $d;`, `  $i = item $d
  if (-not $i) { return }
  check_owner $d 0
 `},
		{`$i.SetAccessControl($a); "changed $d"
  check_owner $d 0
`, "\"changed $d\"\n"},
	},
	"shut_dir": {
		{`  check_owner $d 0
  $i = item $d;`, `  $i = item $d
  if (-not $i) { return }
  check_owner $d 0
 `},
		{`$i.SetAccessControl($a); "changed $d"
  check_owner $d 0
  $n = @(items $d $s | % { $_.FullName } | ? { $l.FullName -notcontains $_ })
  $n | % { try { [IO.Directory]::Move($_, "$_.$(Get-Random).refused") } catch { } }
  if ($n) { die "$n came meanwhile" }
`, "\"changed $d\"\n"},
	},
	// An apply says nothing of the files. In a plan an entry that somebody gave
	// to a file by hand is a difference.
	"close_dir": {{`        $a = New-Object $a.GetType()
        $a.SetAccessRuleProtection($false, $false)
        $i.SetAccessControl($a)
`, "        \"changed $($i.FullName)\"\n"}},
	// $me is the login only in the tests.
	"own_uploads": {{`if ($o -eq $login) { own_file $_.FullName }`, `if ($o -eq $login -and $o -ne $me) { "changed $($_.FullName)" }`}},
}

// previewFunctions are all functions as a preview needs them. A text that
// readOnly does not find is an error of this package, which its tests find: a
// function that somebody changes must get its preview again.
var previewFunctions = func() []Function {
	res := slices.Concat(Functions, norcaFunctions)
	for i := range res {
		for _, r := range readOnly[res[i].Name] {
			if strings.Count(res[i].Text, r.writes) != 1 {
				panic("windowsdir: the preview of " + res[i].Name + " does not find: " + r.writes)
			}
			res[i].Text = strings.Replace(res[i].Text, r.writes, r.reads, 1)
		}
	}
	return res
}()

// NorcaPreviews are the commands that say what NorcaCommands would do and
// change nothing. They print the same lines, and a line "changed <path>" also
// for a file that would lose an entry of its own.
func NorcaPreviews(d NorcaDirs) ([]string, error) {
	return packCommands("$svc="+connector.PSQuote(d.Service), norcaSteps(d), previewFunctions)
}

// OwnUploadsPreviews are the commands that say which files OwnUploads would
// give to the Administrators.
func OwnUploadsPreviews(d NorcaDirs) ([]string, error) {
	return packCommands("$svc=''", uploadCalls(d), previewFunctions)
}

// PreviewStep is the step of such a command. It only reads, also as Apply.
func PreviewStep(name, cmd string) step.Step {
	return step.Step{Name: name, PowerShell: true, Lines: true, Apply: cmd, Preview: cmd}
}
