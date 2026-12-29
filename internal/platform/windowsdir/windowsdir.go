// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package windowsdir makes the directories of a Windows node whose files the
// deployer runs or trusts. Windows lets every user make directories in the
// root of a drive and in C:\ProgramData, so a directory that is there can
// belong to anybody: it is tested before it is used. The functions are
// PowerShell 5.1.
package windowsdir

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
)

// The accounts by their SIDs, which do not depend on the language of Windows.
const (
	sidAdministrators   = "S-1-5-32-544"
	sidSystem           = "S-1-5-18"
	sidTrustedInstaller = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
)

// MaxCommand is the longest command that cmd.exe takes, the shell of the
// OpenSSH server of Windows, less some room for its own part. It holds for the
// command as connector.PowerShellCommand writes it.
const MaxCommand = 8000

// The accounts of the functions. Only tests on a machine without administrator
// rights change them.
var (
	// Trusted are the accounts that can own and change the directories.
	Trusted = []string{sidAdministrators, sidSystem, sidTrustedInstaller}
	// Owner owns what the deployer makes, and Administrators has all rights
	// there, as SYSTEM has.
	Owner, Administrators = sidAdministrators, sidAdministrators
)

// Function is a function of PowerShell with its name.
type Function struct{ Name, Text string }

// Functions are those of this package, the ones that others use first. They
// are short: a command line has little room. -ea 0 is -ErrorAction
// SilentlyContinue, and 6 stands for the owner and the access list.
//
// The rights in the numbers: 0xD0156 is every right to change a file or a
// directory, or what is in it (write and append data and attributes, delete,
// delete children, change the rights and the owner). In the root of a drive
// Windows lets the users make directories, which changes none of the present
// ones: 0xD0040 leaves that out. 0x50000000 are the generic rights to write
// and to do all.
//
// $svc is the account of the service, which only the rules of the directories
// of Norca set (norca.go).
var Functions = []Function{
	{Name: "die", Text: `function die($m) { [Console]::Out.WriteLine("error $m"); exit 1 }`},
	{Name: "item", Text: `function item($p) { Get-Item -Force -ea 0 -LiteralPath $p }`},
	{Name: "discard", Text: `function discard($p) { Remove-Item -Force -ea 0 -LiteralPath $p }`},
	// The current user is the administrator that the deployer logs in as.
	{Name: "trust_login", Text: `function trust_login { $script:ok += [Security.Principal.WindowsIdentity]::GetCurrent().User.Value }`},
	{Name: "unsafe", Text: `function unsafe($i, $mask) {
  try { $a = $i.GetAccessControl(6) } catch { return 'cannot be read' }
  $o = $a.GetOwner($sid).Value
  if (-not (trusted $o)) { return "belongs to $(who $o)" }
  foreach ($r in $a.GetAccessRules(1, 1, $sid)) {
    $s = $r.IdentityReference.Value
    if ($r.AccessControlType -eq 'Allow' -and [int]$r.PropagationFlags -lt 2 -and ([int]$r.FileSystemRights -band ($mask -bor 0x50000000)) -and $s -ne $svc -and -not (trusted $s)) { return "can be changed by $(who $s)" }
  }
}`},
	// An administrator can change everything on the node anyway, so another one
	// than the present login is trusted too, as an owner and with rights. $adms
	// has a first entry of its own, so that the members are read once. A list
	// that breaks off counts as empty.
	{Name: "trusted", Text: `function trusted($s) {
  if ($ok -contains $s) { return 1 }
  if (-not $adms) { $script:adms = @('-'); try { $script:adms += @(members) } catch { } }
  $adms -contains $s
}`},
	// The direct members of the group, without one that cannot be read, such as
	// an account that was deleted. Get-LocalGroupMember gives none at all then.
	{Name: "members", Text: `function members {
  $n = (who $adm).Split('\')[-1]
  foreach ($m in ([ADSI]"WinNT://./$n,group").Invoke('Members')) { try { $sid::new(([ADSI]$m).objectSid.Value, 0).Value } catch { } }
}`},
	{Name: "who", Text: `function who($s) { try { $sid::new($s).Translate([Security.Principal.NTAccount]).Value } catch { $s } }`},
	// The test of one directory of a path, which must be there.
	{Name: "check_dir", Text: `function check_dir($p) {
  $i = item $p
  if (-not $i.PSIsContainer) { die "$p is no directory" }
  $bad = unsafe $i $(if ($p.Length -gt 3) { 0xD0156 } else { 0xD0040 })
  if ($bad) { die "$p $bad" }
}`},
	// The test of everything in a directory. An upload belongs to the login
	// user until it is placed. $ok is a new variable here, which += would not
	// fill. A file that is gone meanwhile is no error: another run removes the
	// files of its calls.
	{Name: "check_files", Text: `function check_files($d, $mask) {
  $ok = $ok + [Security.Principal.WindowsIdentity]::GetCurrent().User.Value
  foreach ($i in Get-ChildItem -Force -Recurse -LiteralPath $d) {
    $bad = unsafe $i $mask
    if ($bad -and (item $i.FullName)) { die "$($i.FullName) $bad" }
  }
}`},
	// The rights of a directory of the deployer. $more are entries of others.
	{Name: "rights", Text: `function rights($more) {
  $a = New-Object Security.AccessControl.DirectorySecurity
  $a.SetSecurityDescriptorSddlForm("O:${me}D:P(A;OICI;FA;;;$adm)(A;OICI;FA;;;SY)$more", 6)
  $a
}`},
	// Every user can make directories in the root of a drive. So a new one is
	// made under a name that nobody can know, with its rights, and then gets
	// its own name, which fails when that is taken.
	{Name: "new_dir", Text: `function new_dir($p, $a) {
  if (item $p) { return }
  $t = "$p." + [guid]::NewGuid().ToString('N')
  [void][IO.Directory]::CreateDirectory($t, $a)
  try { [IO.Directory]::Move($t, $p); 'dir made' }
  catch { discard $t; if (-not (item $p)) { throw } }
}`},
	// make_dir makes a directory that all can read and run, with its parents. It
	// tests one that is there, with what is in it, before it changes the
	// rights. It says when it made the directory.
	{Name: "make_dir", Text: `function make_dir($d) {
  $a = rights '(A;OICI;0x1200a9;;;BU)'; $cur = ''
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
	// The test of a directory in C:\ProgramData, where the users have rights in
	// every directory that has none of its own. Its owner counts, and the
	// rights in $mask.
	{Name: "check_owner", Text: `function check_owner($d, $mask) {
  trust_login
  $i = item $d
  if ($i.LinkType -or -not $i.PSIsContainer) { die "$d is no directory" }
  check_item $i $mask
}`},
	// check_item tests a file, or a directory with the rights in $mask. One that
	// is gone meanwhile is no error: the agent works on.
	{Name: "check_item", Text: `function check_item($i, $mask) {
  $p = $i.FullName
  $bad = unsafe $i $(if ($i.PSIsContainer) { $mask } else { 0xD0156 })
  if ($bad -and (item $p)) { die "$p $bad" }
}`},
	// base_dir is for a parent of such a directory. Users can have the right
	// to make files in it, but none to rename or delete what is there. When it
	// is made, $users says whether they can read it. The right to delete the
	// root of a drive means nothing: Windows does not do it.
	{Name: "base_dir", Text: `function base_dir($d, $users) {
  if (new_dir $d (rights $(if ($users) { '(A;OICI;0x1200a9;;;BU)' }))) { "changed $d" }
  check_owner $d $(if ($d.Length -gt 3) { 0xD0040 } else { 0xC0040 })
}`},
	// secure_dir makes a directory that only the Administrators and SYSTEM can
	// open. The owner decides whether one that is there is used. When it has
	// its rights nobody else can add a file, so the files are tested last.
	{Name: "secure_dir", Text: `function secure_dir($d) {
  $a = rights
  [void](new_dir $d $a)
  check_owner $d 0
  (item $d).SetAccessControl($a)
  check_files $d 0
}`},
	// An upload belongs to the login. own_file gives it to the Administrators,
	// with the rights of its directory, which must have passed the test.
	{Name: "own_file", Text: `function own_file($p) {
  $a = New-Object Security.AccessControl.FileSecurity
  $a.SetOwner($sid::new($me)); $a.SetAccessRuleProtection($false, $false)
  (Get-Item -Force -LiteralPath $p).SetAccessControl($a)
}`},
	{Name: "set_owner", Text: `function set_owner($p) {
  $a = New-Object Security.AccessControl.FileSecurity
  $a.SetOwner($sid::new($me))
  (Get-Item -Force -LiteralPath $p).SetAccessControl($a)
}`},
}

var (
	wordRe = regexp.MustCompile(`[A-Za-z_]+`)
	// spaceRe is a text of PowerShell in quotes, or what a function needs only
	// for the reader: the indent, the line ends inside a brace, and spaces beside
	// the characters that end a word anyway. Before a bracket a space can mean another argument, so only
	// those after a keyword or an operator go.
	spaceRe = regexp.MustCompile(`'[^']*'|"[^"]*"|\n *} *| *{ *\n *|\n +| *([=;,{}|+]) *|\b(if|in|foreach|while|not|and|band|bor|eq) \(`)
)

// shorten takes the spaces out of a function that PowerShell does not need,
// because a command line has little room.
func shorten(text string) string {
	return spaceRe.ReplaceAllStringFunc(text, func(m string) string {
		switch m[0] {
		case '\'', '"':
			return m
		case '\n':
			if !strings.Contains(m, "}") {
				return "\n"
			}
		}
		return strings.NewReplacer(" ", "", "\n", "").Replace(m)
	})
}

// Script is the PowerShell of calls with the functions that they use, those
// of this package and more.
func Script(calls []string, more ...Function) string {
	return script(calls, slices.Concat(Functions, more))
}

func script(calls []string, functions []Function) string {
	body := strings.Join(calls, "\n")
	used := map[string]bool{}
	var visit func(text string)
	visit = func(text string) {
		for _, w := range wordRe.FindAllString(text, -1) {
			if used[w] {
				continue
			}
			for _, f := range functions {
				if f.Name == w {
					used[w] = true
					visit(f.Text)
				}
			}
		}
	}
	visit(body)
	trusted := make([]string, 0, len(Trusted))
	for _, s := range Trusted {
		trusted = append(trusted, connector.PSQuote(s))
	}
	var b strings.Builder
	// The connector sets this too, but not on the machine of the deployer.
	b.WriteString("$ErrorActionPreference='Stop';$ok=@(" + strings.Join(trusted, ",") + ");$me=" + connector.PSQuote(Owner) +
		";$adm=" + connector.PSQuote(Administrators) + ";$sid=[Security.Principal.SecurityIdentifier]\n")
	for _, f := range functions {
		if used[f.Name] {
			b.WriteString(shorten(f.Text) + "\n")
		}
	}
	return b.String() + body
}

// SecureCommands are the commands that make dir a directory that only the
// Administrators and SYSTEM can open. base, when set, is its parent, a
// directory of the deployer too. They are two: a command line has little room,
// and nobody can swap what is below a parent that passed.
func SecureCommands(base, dir string) []string { return secureCommands(base, dir, Functions) }

func secureCommands(base, dir string, functions []Function) []string {
	var cmds []string
	if base != "" {
		cmds = append(cmds, script([]string{"base_dir " + connector.PSQuote(base)}, functions))
	}
	return append(cmds, script([]string{"secure_dir " + connector.PSQuote(dir)}, functions))
}

// Secure runs SecureCommands on a node. Over a preview it says which of the
// two directories would be made or get other rights.
func Secure(conn connector.Connector, base, dir string) error {
	_, preview := conn.(*connector.PreviewConn)
	functions := Functions
	if preview {
		functions = previewFunctions
	}
	ex := &step.Executor{Conn: conn, Windows: true}
	for _, cmd := range secureCommands(base, dir, functions) {
		s := step.Step{Name: "directory " + dir, PowerShell: true, Apply: cmd, EveryTime: true}
		if preview {
			s = PreviewStep("rights", cmd)
		}
		if _, err := ex.Run(context.Background(), &s); err != nil {
			return Advise(err)
		}
	}
	return nil
}

// OwnCommand is the command that gives files in a directory that is secured to
// the Administrators, with the rights of the directory. The deployer may log in
// as another administrator the next time.
func OwnCommand(paths ...string) string { return fileCommand("own_file", paths) }

// OwnFiles runs OwnCommand on a node.
func OwnFiles(conn connector.Connector, paths ...string) error {
	return run(conn, strings.Join(paths, ", "), OwnCommand(paths...))
}

// SetOwner gives a file to the Administrators and changes no rights, for a file
// in a directory that was not tested: its rights can be those of anybody.
func SetOwner(conn connector.Connector, path string) error {
	return run(conn, path, fileCommand("set_owner", []string{path}))
}

func fileCommand(function string, paths []string) string {
	calls := make([]string, 0, len(paths))
	for _, p := range paths {
		calls = append(calls, function+" "+connector.PSQuote(p))
	}
	return Script(calls)
}

func run(conn connector.Connector, files, cmd string) error {
	if out, err := connector.Change(conn, "the Administrators own "+files, cmd); err != nil {
		return fmt.Errorf("the owner of an upload cannot be set: %w (output: %s)", err, strings.TrimSpace(out))
	}
	return nil
}

// Advise adds to the error of a test what helps. The path is not in the
// command: somebody else may have chosen the name, and the text may be pasted
// into a shell.
func Advise(err error) error { return advise(err, rightsAdvice) }

// AdviseNorca is Advise for the directories of Norca, where the agent could run
// what somebody else changed.
func AdviseNorca(err error) error {
	return advise(err, "Others could change the files of Norca on this node. First compare them with their source, or replace them: "+
		"data_dir\\plugins, bin_dir and the configuration. Then take the right away: "+takeRight)
}

func advise(err error, rights string) error {
	if err == nil {
		return nil
	}
	for _, a := range []struct{ text, advice string }{
		{" belongs to ", OwnerAdvice}, {" can be changed by ", rights}, {" is no directory", linkAdvice},
		{" cannot be read", readAdvice}, {" cannot get its rights", readAdvice}, {" came meanwhile", cameAdvice},
	} {
		if strings.Contains(err.Error(), a.text) {
			return fmt.Errorf("%w. %s", err, a.advice)
		}
	}
	return err
}

// OwnerAdvice is what helps when a file or a directory has the wrong owner.
const OwnerAdvice = "It must belong to the Administrators or SYSTEM. Look at it. If the deployer put it there with another login, give it to the Administrators: takeown /a /f <path>"

const (
	// rightsAdvice is what helps when others can change a file or a directory.
	rightsAdvice = "Look at it and at who changed it. If it is as it should be, take the right away: " + takeRight
	takeRight    = "icacls <path> /inheritance:d, then icacls <path> /remove:g <account>"
	// readAdvice is what helps when the login of the deployer cannot see or
	// change the rights. The SID is the group of the Administrators, which has
	// another name in other languages.
	readAdvice = "Take it over and give the Administrators all rights: takeown /a /f <path>, then icacls <path> /grant *S-1-5-32-544:F"
	// cameAdvice is for a file that came between the test of a directory and its
	// new rights.
	cameAdvice = "It came while the directory got its rights. It has a name that ends with .refused now, and the agent does not use it. Look at it, and delete it when you do not know it. " +
		"If you put it there, give it its name back and apply again"
	// linkAdvice is what helps when a file or a link is where a directory
	// should be.
	linkAdvice = "A file or a link is there. The deployer follows no link: set the path of the directory itself in the plan, " +
		"and give a volume that is mounted there a drive letter"
)
