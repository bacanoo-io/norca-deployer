// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package windowsdir

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// NorcaDirs are the directories of Norca on a Windows node. An empty one is
// left out.
type NorcaDirs struct {
	Config, TLS, Data, Log string
	// Service is the SID of the account that the service of Norca runs with,
	// empty for SYSTEM.
	Service string
	// Jobs are directories that jobs use, such as host volumes. One of them in
	// a directory above keeps the rights that it has, as data\alloc does.
	Jobs []string
}

// norcaRule are the rights of one directory. The Administrators and SYSTEM
// have all rights everywhere.
type norcaRule struct {
	path string
	// full: the service has all rights and not only the right to read.
	full bool
	// users: the users can read the directory, but not what is in it.
	users bool
	// search: every file in the directory is tested too.
	search bool
	// agent: only the agent uses the directory, so nothing of a job is in it.
	agent bool
}

// more are the entries of the rule beside those of the Administrators and
// SYSTEM, as an argument of PowerShell. $svc is the account of the service.
func (r norcaRule) more(service string) string {
	var s string
	if r.users {
		s = "(A;;0x1200a9;;;BU)"
	}
	switch {
	case service == "":
	case r.full:
		s += "(A;OICI;FA;;;$svc)"
	default:
		s += "(A;OICI;0x1200a9;;;$svc)"
	}
	return `"` + s + `"`
}

// norcaRules are the rules of the directories, the outer ones first. Two rules
// for the same directory are one: the service gets the wider right, and the
// users the narrower one.
func (d NorcaDirs) norcaRules() []norcaRule {
	data := cleanDir(d.Data)
	rules := []norcaRule{
		{path: cleanDir(d.Config), search: true},
		{path: cleanDir(d.TLS), search: true},
		{path: data, full: true, users: true},
	}
	if data != "" {
		for _, name := range []string{"server", "client", "plugins"} {
			rules = append(rules, norcaRule{path: data + `\` + name, full: true, search: true, agent: true})
		}
	}
	rules = append(rules, norcaRule{path: cleanDir(d.Log), full: true, search: true})
	var res []norcaRule
	for _, r := range rules {
		if r.path == "" {
			continue
		}
		i := slices.IndexFunc(res, func(o norcaRule) bool { return strings.EqualFold(o.path, r.path) })
		if i < 0 {
			res = append(res, r)
			continue
		}
		o := &res[i]
		o.full, o.users, o.search = o.full || r.full, o.users && r.users, o.search || r.search
	}
	slices.SortStableFunc(res, func(a, b norcaRule) int { return strings.Count(a.path, `\`) - strings.Count(b.path, `\`) })
	return res
}

// cleanDir is an absolute path of Windows as the node gives it back.
func cleanDir(p string) string {
	names := strings.FieldsFunc(p, func(r rune) bool { return r == '\\' || r == '/' })
	return strings.Join(slices.DeleteFunc(names, func(n string) bool { return n == "." }), `\`)
}

// within reports whether p is in dir. Both are clean.
func within(p, dir string) bool {
	return len(p) > len(dir) && strings.EqualFold(p[:len(dir)+1], dir+`\`)
}

// parentsOf are the directories above a clean path, the root of the drive
// first.
func parentsOf(p string) []string {
	var res []string
	for i, c := range p {
		switch {
		case c != '\\':
		case len(res) == 0:
			res = append(res, p[:i+1])
		default:
			res = append(res, p[:i])
		}
	}
	return res
}

// NorcaCommands are the commands that give the directories of Norca their
// rights. A node can stop after each of them: no directory is open then that
// was closed before, and the next run goes on. A command prints a line
// "changed <path>" for a directory that it made or that got other rights, and
// "warn <account> loses its access to <path>" for an entry that somebody gave
// by hand.
//
// A path can be so long that a command with it has no room on the command line
// of Windows. Then there are no commands but an error.
func NorcaCommands(d NorcaDirs) ([]string, error) {
	return packCommands("$svc = "+connector.PSQuote(d.Service), norcaSteps(d))
}

// norcaSteps are the calls in their order:
//
//  1. The parents are tested, so that nobody can put another directory in the
//     place of one that passed. Then the directories are made or tested.
//  2. The directories of jobs in them, data\alloc first of all, get a copy of
//     their present rights as their own. Nothing reaches them from above then.
//  3. What is in the directories is tested. One that is closed already is left
//     for step 5.
//  4. The directories get their rights, the outer ones first.
//  5. What is in them is tested again, now that nobody can add a file.
//  6. What is in them loses the entries that do not come from the directory.
func norcaSteps(d NorcaDirs) []string {
	rules, q := d.norcaRules(), connector.PSQuote
	var calls []string
	call := func(name, path string, args ...string) {
		calls = append(calls, strings.Join(append([]string{name, q(path)}, args...), " "))
	}

	var tested []string
	for _, r := range rules {
		for _, p := range parentsOf(r.path) {
			// A parent that is searched is tested with its rule.
			covered := slices.ContainsFunc(rules, func(o norcaRule) bool {
				return strings.EqualFold(p, o.path) || o.search && within(p, o.path)
			})
			if !covered && !hasDir(tested, p) {
				tested = append(tested, p)
				call("base_dir", p, "1")
			}
		}
		call("own_dir", r.path, r.more(d.Service), flag(r.full))
	}

	// What has rights of its own in the directories.
	var own []string
	if data := cleanDir(d.Data); data != "" {
		call("keep_dir", data, "'alloc'", "1")
		// The directory of the CLI has narrower rights (cli.go).
		own = append(own, data+`\alloc`, data+`\deployer`)
	}
	for _, j := range d.Jobs {
		p := cleanDir(j)
		in := innermost(rules, p)
		if in == nil || in.agent || hasDir(own, p) || slices.ContainsFunc(own, func(o string) bool { return within(p, o) }) ||
			slices.ContainsFunc(rules, func(r norcaRule) bool { return strings.EqualFold(r.path, p) }) {
			continue
		}
		call("keep_dir", in.path, q(p[len(in.path)+1:]), "0")
		own = append(own, p)
	}
	for _, r := range rules {
		// The service must not lose its right to write here while the directory
		// above, where it only reads, gets its rights.
		if d.Service != "" && r.full && slices.ContainsFunc(rules, func(o norcaRule) bool { return !o.full && within(r.path, o.path) }) {
			dir, name := r.path[:strings.LastIndexByte(r.path, '\\')], r.path[strings.LastIndexByte(r.path, '\\')+1:]
			call("keep_dir", dir, q(name), "0")
		}
		own = append(own, r.path)
	}

	each := func(name string, args func(r norcaRule) []string) {
		for _, r := range rules {
			if r.search {
				call(name, r.path, append(args(r), flag(r.full), namesIn(r.path, own))...)
			}
		}
	}
	each("test_dir", func(norcaRule) []string { return []string{"0xD0040"} })
	for _, r := range rules {
		call("lock_dir", r.path, r.more(d.Service), flag(r.full))
	}
	each("test_dir", func(norcaRule) []string { return []string{"0xD0156"} })
	each("close_dir", func(norcaRule) []string { return nil })
	return calls
}

// flag is an argument of PowerShell that is true or false.
func flag(b bool) string {
	if b {
		return "1"
	}
	return "0"
}

func hasDir(dirs []string, p string) bool {
	return slices.ContainsFunc(dirs, func(o string) bool { return strings.EqualFold(o, p) })
}

// namesIn are the outermost of dirs that are in dir, by their paths from there,
// as a list of PowerShell.
func namesIn(dir string, dirs []string) string {
	var res []string
	for _, p := range dirs {
		outer := slices.ContainsFunc(dirs, func(o string) bool { return within(o, dir) && within(p, o) })
		if within(p, dir) && !outer {
			res = append(res, connector.PSQuote(p[len(dir)+1:]))
		}
	}
	return "@(" + strings.Join(res, ", ") + ")"
}

// innermost is the rule of the directory that p is in, the one with the
// longest path.
func innermost(rules []norcaRule, p string) *norcaRule {
	var res *norcaRule
	for i := range rules {
		if within(p, rules[i].path) {
			res = &rules[i] // the outer ones come first
		}
	}
	return res
}

// packCommands puts as many calls into a command as it has room for: each
// command is a program that starts on the node.
func packCommands(first string, calls []string) ([]string, error) {
	var cmds []string
	var cur string
	var body []string
	for _, c := range calls {
		if l := len(connector.PowerShellCommand(Script([]string{first, c}, norcaFunctions...))); l > MaxCommand {
			return nil, fmt.Errorf("the paths are too long for the command line of Windows, which takes %d characters: %s has %d. "+
				"Set shorter paths in the plan", MaxCommand, c, l)
		}
		next := append(slices.Clone(body), c)
		cmd := Script(slices.Concat([]string{first}, next), norcaFunctions...)
		if len(body) > 0 && len(connector.PowerShellCommand(cmd)) > MaxCommand {
			cmds = append(cmds, cur)
			next = []string{c}
			cmd = Script([]string{first, c}, norcaFunctions...)
		}
		body, cur = next, cmd
	}
	if len(body) > 0 {
		cmds = append(cmds, cur)
	}
	return cmds, nil
}

var serviceRe = regexp.MustCompile(`(?m)^service (SYSTEM|S-1-[0-9-]+)\r?$`)

// ServiceAccount is the SID of the account that a service of the node runs
// with, or empty for SYSTEM and when there is no such service. Without an
// answer it is an error: rules without the account would stop the agent.
func ServiceAccount(conn connector.Connector, name string) (string, error) {
	out, err := conn.ExecuteCommand(Script([]string{"service_account " + connector.PSQuote(name)}, norcaFunctions...))
	if text, ok := strings.CutPrefix(strings.TrimSpace(out), "error "); ok {
		return "", errors.New(text)
	}
	if err != nil {
		return "", fmt.Errorf("the account of the service %s cannot be read: %w (output: %s)", name, err, strings.TrimSpace(out))
	}
	m := serviceRe.FindStringSubmatch(out)
	switch {
	case m == nil:
		return "", fmt.Errorf("the account of the service %s cannot be read: the node gave no answer (output: %s)", name, strings.TrimSpace(out))
	case m[1] == "SYSTEM":
		return "", nil
	}
	return m[1], nil
}

// norcaFunctions are the functions that only the directories of Norca need.
// $full is for the directories in which the service writes: its account can
// own what is there. In the others it cannot, but a right that somebody gave
// it is no error: the rules replace it.
var norcaFunctions = []Function{
	{Name: "service_account", Text: `function service_account($n) {
  $s = Get-CimInstance Win32_Service -Filter "Name='$n'"
  $a = if ($s) { $s.StartName }
  if (-not $a -or $a -eq 'LocalSystem') { return 'service SYSTEM' }
  $s = try { ([Security.Principal.NTAccount]($a -replace '^\.\\', "$env:COMPUTERNAME\")).Translate($sid).Value } catch { }
  if (-not $s) { die "the service $n runs with the account $a, and the node does not know it. Give the service an account that exists. An account of a domain needs a domain controller that answers" }
  if ($s -eq 'S-1-5-18') { $s = 'SYSTEM' }
  "service $s"
}`},
	{Name: "own_dir", Text: `function own_dir($d, $more, $full) {
  trust_login
  if ($full) { $ok = $ok + $svc }
  if (new_dir $d (rights $false $more)) { "changed $d" }
  check_owner $d 0
}`},
	// The rights that a directory of jobs has stay when those above it change.
	// A new one gets what it would get without the rules: the rights of its
	// parent, or those of C:\ProgramData when the parent is closed already.
	{Name: "keep_dir", Text: `function keep_dir($in, $n, $alloc) {
  $d = "$in\$n"
  if (-not (item $d)) {
    if ((item $in).GetAccessControl(2).AreAccessRulesProtected) {
      $a = (item $env:ProgramData).GetAccessControl(2)
      $a.SetAccessRuleProtection($true, $true); $a.SetOwner($sid::new($me))
      if (new_dir $d $a) { "changed $d" }
    } else { [void][IO.Directory]::CreateDirectory($d) }
  }
  if ($alloc) { trust_login; $ok = $ok + $svc; check_owner $d 0 }
  $i = item $d; $a = $i.GetAccessControl(2)
  if ($i.LinkType -or $a.AreAccessRulesProtected) { return }
  $a.SetAccessRuleProtection($true, $true)
  $i.SetAccessControl($a); "changed $d"
}`},
	// The users have the right to make files in every directory that has its
	// rights from C:\ProgramData. That is no error before the directory is
	// locked, so $mask is for the directories in it. The agent can delete a
	// file meanwhile.
	{Name: "test_dir", Text: `function test_dir($d, $mask, $full, $skip) {
  trust_login
  if ($full) { $ok = $ok + $svc }
  if ($mask -eq 0xD0040 -and -not (foreign (item $d).GetAccessControl(2) 1)) { return }
  items $d ($skip | % { "$d\$_" }) | % {
    $i = $_; $bad = ''
    try { $bad = unsafe $i $(if ($i.PSIsContainer) { $mask } else { 0xD0156 }) } catch { if (item $i.FullName) { throw } }
    if ($bad) { die "$($i.FullName) $bad" }
  }
}`},
	{Name: "lock_dir", Text: `function lock_dir($d, $more, $full) {
  trust_login
  if ($full) { $ok = $ok + $svc }
  $i = item $d; $a = rights $false $more; $was = $i.GetAccessControl(6)
  if ((entries $was) -eq (entries $a)) { return }
  $script:told = @(foreign $a)
  lost (foreign $was) $d
  $i.SetAccessControl($a); "changed $d"
}`},
	// Only the rights of the directory are left on what is in it.
	{Name: "close_dir", Text: `function close_dir($d, $full, $skip) {
  trust_login
  if ($full) { $ok = $ok + $svc }
  $script:told = @()
  items $d ($skip | % { "$d\$_" }) | % {
    $i = $_
    try {
      $a = $i.GetAccessControl(2); $f = @(foreign $a)
      if ($f -or $a.AreAccessRulesProtected) {
        lost $f $i.FullName
        $a = New-Object $a.GetType()
        $a.SetAccessRuleProtection($false, $false)
        $i.SetAccessControl($a)
      }
    } catch { if (item $i.FullName) { throw } }
  }
}`},
	// What is in a directory, without what is in $skip and behind links.
	{Name: "items", Text: `function items($d, $skip) {
  $l = try { Get-ChildItem -Force -LiteralPath $d } catch { if (item $d) { throw } }
  foreach ($i in $l) {
    if ($skip -contains $i.FullName) { continue }
    $i
    if ($i.PSIsContainer -and -not $i.LinkType) { items $i.FullName $skip }
  }
}`},
	// The accounts with an entry of their own, or with $all also those with one
	// from above.
	{Name: "foreign", Text: `function foreign($a, $all) {
  foreach ($r in $a.GetAccessRules(1, $all, $sid)) {
    $s = $r.IdentityReference.Value
    if ($r.AccessControlType -eq 'Allow' -and -not (trusted $s)) { $s }
  }
}`},
	// S-1-3 are no accounts but stand for one, such as the owner of a new file.
	// $told are the accounts that are named already or that keep a right.
	{Name: "lost", Text: `function lost($f, $p) {
  foreach ($s in $f) {
    if ($s -ne $svc -and $s -notlike 'S-1-3-*' -and $told -notcontains $s) { $script:told += $s; "warn $(who $s) loses its access to $p" }
  }
}`},
	// Windows adds a flag of its own to the access list.
	{Name: "entries", Text: `function entries($a) { $a.GetSecurityDescriptorSddlForm(6) -replace 'D:P[A-Z]*', 'D:P' }`},
}
