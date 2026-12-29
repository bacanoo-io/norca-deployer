// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package windowsdir

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// What a preview may do. Anything else counts as a change of the node, so a new
// way to write needs no name here. An access list in the memory may change.
var (
	readMethods = []string{
		".GetAccessControl", ".GetAccessRules", ".GetOwner", ".GetSecurityDescriptorSddlForm", ".Translate", ".Split",
		".AddAccessRule", ".SetAccessRuleProtection", ".SetSecurityDescriptorSddlForm",
		"$sid::new", "[Security.AccessControl.FileSystemAccessRule]::new", "[Security.Principal.WindowsIdentity]::GetCurrent",
		"[IO.Path]::Combine", "[IO.Path]::GetDirectoryName", "[IO.Path]::GetFullPath",
	}
	readCommands = []string{"Get-Item", "Get-ChildItem", "New-Object"}
	keywords     = []string{"function", "if", "elseif", "else", "foreach", "while", "try", "catch", "return", "exit", "in"}

	quotedRe = regexp.MustCompile(`'(?:[^']|\'\')*'|"[^"]*"`)
	insideRe = regexp.MustCompile(`\$\([^()]*\)`)
	methodRe = regexp.MustCompile(`((?:\[[\w.]+\]|\$\w+)::|\.)([A-Za-z]\w*)\(`)
	// commandRe finds a word where a command can stand.
	commandRe = regexp.MustCompile(`(?:^|[;{}|(=\n])\s*([A-Za-z_][\w.-]*)`)
	afterRe   = regexp.MustCompile(`\b(?:return|in)\s+([A-Za-z_][\w.-]*)`)
	verbRe    = regexp.MustCompile(`\b[A-Za-z]+-[A-Za-z]+\b`)
	// otherRe finds a redirection, the call operator, a call by the name of a
	// file, a value that a property gets, a method that is called by % or by a
	// text (a quoted text is gone here), and an object of another program.
	otherRe = regexp.MustCompile(`>|&|(?:^|[;{}|(=\n]\s*)\.\s|(?:\.|::)[A-Za-z]\w*\s*[-+*/%]?=|\|\s*[%?]\s*[^\s{]|(?:\.|::)[$(]|(?i:-com\w*)`)
)

// notRead are the things in a script that a preview may not do, with the
// functions of the package that do such a thing.
func notRead(script string) []string {
	return notReadBut(script, func(f Function) bool {
		return len(notReadBut(f.Text, func(Function) bool { return true })) == 0
	})
}

// notReadBut is notRead for a caller that knows which functions only read.
func notReadBut(script string, reads func(Function) bool) []string {
	// Two calls have a part that is no name: the output, and a question to the
	// directory of the accounts.
	script = strings.NewReplacer("[Console]::Out.WriteLine(", "(", ".Invoke('Members')", "").Replace(script)
	var res []string
	// Only what a text calculates counts of it.
	script = quotedRe.ReplaceAllStringFunc(script, func(s string) string {
		if s[0] != '"' {
			return ""
		}
		inside := insideRe.FindAllString(s, -1)
		if len(inside) != strings.Count(s, "$(") {
			res = append(res, s) // brackets in brackets are not read
		}
		return strings.Join(inside, "")
	})
	for _, m := range methodRe.FindAllStringSubmatch(script, -1) {
		if name := m[1] + m[2]; !slices.Contains(readMethods, name) {
			res = append(res, name)
		}
	}
	command := func(name string) {
		own := slices.ContainsFunc(previewFunctions, func(f Function) bool { return f.Name == name && reads(f) })
		if !own && !slices.Contains(readCommands, name) && !slices.Contains(keywords, name) {
			res = append(res, name)
		}
	}
	for _, m := range slices.Concat(commandRe.FindAllStringSubmatch(script, -1), afterRe.FindAllStringSubmatch(script, -1)) {
		command(m[1])
	}
	for _, name := range verbRe.FindAllString(script, -1) {
		command(name)
	}
	return append(res, otherRe.FindAllString(script, -1)...)
}

// previewsOf are all commands of the previews for directories with every kind
// of call.
func previewsOf(t *testing.T) []string {
	t.Helper()
	d := defaultDirs()
	d.Service = testService
	d.Jobs = []string{d.Data + `\volumes\pg`, `C:\ProgramData\norca\apps`}
	cmds, err := NorcaPreviews(d)
	if err != nil {
		t.Fatal(err)
	}
	uploads, err := OwnUploadsPreviews(d)
	if err != nil {
		t.Fatal(err)
	}
	return slices.Concat(cmds, uploads, secureCommands(`C:\ProgramData\norca-deployer`, `C:\ProgramData\norca-deployer\scripts`, previewFunctions))
}

func TestPreviews_OnlyRead(t *testing.T) {
	for _, cmd := range previewsOf(t) {
		if found := notRead(cmd); len(found) != 0 {
			t.Errorf("a preview has %q: %s", found, cmd)
		}
	}
	for _, line := range []string{
		"'x' | Out-File $p", "'x' > $p", "'x'>>$p", "$i.MoveTo($p)", "[void][IO.File]::Create($p)", "[IO.File]::Copy($p, $d)",
		"[IO.File]::WriteAllText(\"$d\\x\", 'x')", "$i.CreateSubdirectory('x')", "$i.Attributes = 'Hidden'", "$i.LastWriteTime=0",
		"sc.exe stop norca", "if ($i) { icacls $p }", "$o = takeown /f $p", "ri $p", "& $p", ". $p", "$p | % { del $_ }",
		"([ADSI]$n).Invoke('Add', $s)", "(item $p).SetAccessControl($a)", "\"$(Remove-Item $p)\"", "return ni $p", "iex $p",
		"$i.Delete()", "Set-Content $p 'x'", "[Environment]::CurrentDirectory = $p", "$k = [Microsoft.Win32.Registry]::SetValue($p, 'x', 1)",
		"Get-Item $p | % Delete", "Get-Item $p | % MoveTo $q", "Get-Item $p | %{ $_ } | % 'Delete'", "\"$((Get-Item $p).Delete())\"",
		"$o = New-Object -ComObject Scripting.FileSystemObject", "$i.'Delete'()", "$i.$m()", "[IO.File]::$m($p)",
	} {
		if len(notRead("function f($p) { "+line+" }")) == 0 {
			t.Errorf("not found: %s", line)
		}
	}
	// The writers of the apply are found.
	cmds, err := NorcaCommands(defaultDirs())
	if err != nil {
		t.Fatal(err)
	}
	uploads, err := OwnUploads(defaultDirs())
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(slices.Concat(cmds, uploads, SecureCommands("", `C:\x`)), "\n")
	for _, f := range []string{"new_dir", "make_open", "keep_alloc", "lock_dir", "shut_dir", "close_dir", "own_uploads", "own_file", "secure_dir"} {
		_, text, ok := strings.Cut(all, "\nfunction "+f+"(")
		if !ok {
			t.Fatalf("no function %s", f)
		}
		text, _, _ = strings.Cut(text, "\nfunction ")
		if len(notRead(text)) == 0 {
			t.Errorf("the writer in %s is not found: %s", f, text)
		}
	}
}

// Every function that writes has its place in readOnly, and the calls are those
// of the apply.
func TestPreviews_SameCalls(t *testing.T) {
	d := defaultDirs()
	d.Jobs = []string{d.Data + `\volumes\pg`}
	cmds, err := NorcaPreviews(d)
	if err != nil {
		t.Fatal(err)
	}
	var calls []string
	for _, cmd := range cmds {
		if l := len(connector.PowerShellCommand(cmd)); l > MaxCommand {
			t.Errorf("a preview has %d characters", l)
		}
		_, body, _ := strings.Cut(cmd, "\n$svc=")
		calls = append(calls, strings.Split(body, "\n")[1:]...)
	}
	if want := norcaCalls(t, d); !slices.Equal(calls, want) {
		t.Errorf("calls %q, want %q", calls, want)
	}
	for name := range readOnly {
		if !slices.ContainsFunc(previewFunctions, func(f Function) bool { return f.Name == name }) {
			t.Errorf("no function %s", name)
		}
	}
}

// A path that has room in a command of the apply has room in its preview, or a
// plan would fail where the apply does not.
func TestPreviews_Length(t *testing.T) {
	d := defaultDirs()
	d.Service = testService
	d.Jobs = []string{d.Data + `\volumes\pg`}
	longest := func(functions []Function, calls []string) (res int) {
		for _, c := range calls {
			res = max(res, len(connector.PowerShellCommand(script([]string{"$svc=" + connector.PSQuote(d.Service), c}, functions))))
		}
		return res
	}
	for name, calls := range map[string][]string{"rights": norcaSteps(d), "uploads": uploadCalls(d)} {
		apply, preview := longest(slices.Concat(Functions, norcaFunctions), calls), longest(previewFunctions, calls)
		if preview > apply {
			t.Errorf("%s: a call of the preview has %d characters, one of the apply %d", name, preview, apply)
		}
	}
}
