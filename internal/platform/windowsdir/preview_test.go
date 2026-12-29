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

// writerRe finds what changes a node: the methods and the commands of
// PowerShell that write, and the functions that call them. An access list in
// the memory may change (SetOwner, SetAccessRuleProtection).
var writerRe = regexp.MustCompile(`(?i)SetAccessControl\(|CreateDirectory|Move\(|Delete\(|Write[A-Za-z]*\(\$p|\b(?:Remove|New|Set|Move|Copy|Rename|Clear|Add|Start|Stop|Restart|Invoke)-(?:Item|Content|Acl|Service|Expression|Process)|\bdiscard \$|\bown_file\b|\bset_owner\b|\bicacls\b|\btakeown\b`)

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
		if m := writerRe.FindString(cmd); m != "" {
			t.Errorf("a preview has %q: %s", m, cmd)
		}
	}
	// The pattern finds the writers of the apply.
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
		if !writerRe.MatchString(text) {
			t.Errorf("the pattern does not find the writer in %s: %s", f, text)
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
