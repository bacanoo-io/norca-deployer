// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package scripts

import (
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

var update = flag.Bool("update", false, "rewrite the golden files of testdata")

func testPlan() *config.DeploymentPlan {
	return &config.DeploymentPlan{
		Scripts: []config.ScriptConfig{
			{Name: "disk", Phase: config.PhasePreInstall, Inline: "echo disk\n", Env: map[string]string{"DEV": "/dev/sdb"}},
			{Name: "redis-tune", Phase: config.PhasePostPackages, Inline: "echo tune\n", Roles: []string{config.RoleClient}},
			{Name: "check", Phase: config.PhasePostInstall, Inline: "echo check\n", Always: true},
		},
	}
}

func TestRunOnceUntilChanged(t *testing.T) {
	plan := testPlan()
	node := &config.NodeConfig{Host: "10.0.0.1", Platform: "linux"}
	conn := connector.NewFakeConnector()

	if err := Run(conn, plan, config.PhasePreInstall, Target{Node: node, IsMaster: false, Family: "debian"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := len(conn.CommandsWithPrefix("set -a\n")); got != 1 {
		t.Fatalf("first apply: %d runs, want 1", got)
	}
	if string(conn.Files[ScriptPath("disk")]) != "echo disk\n" || conn.Modes[ScriptPath("disk")] != 0700 {
		t.Fatalf("script not uploaded correctly")
	}
	if env := string(conn.Files[StateDir+"/disk.env"]); env != "DEV='/dev/sdb'\n" || conn.Modes[StateDir+"/disk.env"] != 0600 {
		t.Fatalf("env file = %q", env)
	}

	// Second apply with the same script and env: skipped.
	if err := Run(conn, plan, config.PhasePreInstall, Target{Node: node, IsMaster: false, Family: "debian"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := len(conn.CommandsWithPrefix("set -a\n")); got != 1 {
		t.Fatalf("unchanged script ran again (%d runs)", got)
	}

	// A changed env value re-runs it.
	plan.Scripts[0].Env["DEV"] = "/dev/sdc"
	if err := Run(conn, plan, config.PhasePreInstall, Target{Node: node, IsMaster: false, Family: "debian"}, nil); err != nil {
		t.Fatal(err)
	}
	if got := len(conn.CommandsWithPrefix("set -a\n")); got != 2 {
		t.Fatalf("changed env did not re-run the script (%d runs)", got)
	}
}

func TestAlwaysAndRoles(t *testing.T) {
	plan := testPlan()
	node := &config.NodeConfig{Host: "10.0.0.1", Platform: "linux"}
	conn := connector.NewFakeConnector()

	for range 2 {
		if err := Run(conn, plan, config.PhasePostInstall, Target{Node: node, IsMaster: true, Family: "debian"}, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(conn.CommandsWithPrefix("set -a\n")); got != 2 {
		t.Fatalf("always script: %d runs, want 2", got)
	}

	// redis-tune is client-only.
	if err := Run(conn, plan, config.PhasePostPackages, Target{Node: node, IsMaster: true, Family: "debian"}, nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := conn.Files[ScriptPath("redis-tune")]; ok {
		t.Fatalf("client-only script ran on a master")
	}
}

func TestFailureKeepsMarkerUnset(t *testing.T) {
	plan := testPlan()
	node := &config.NodeConfig{Host: "10.0.0.1", Platform: "linux"}
	conn := connector.NewFakeConnector()
	conn.Failures["set -a\n"] = errBoom{}

	err := Run(conn, plan, config.PhasePreInstall, Target{Node: node, IsMaster: false, Family: "debian"}, nil)
	if err == nil || !strings.Contains(err.Error(), `script "disk" failed`) {
		t.Fatalf("expected failure, got %v", err)
	}
	if _, ok := conn.Files[MarkerPath("disk")]; ok {
		t.Fatalf("marker written for a failed run")
	}
	if rm := conn.CommandsWithPrefix("rm -f"); len(rm) != 1 {
		t.Fatalf("env file not removed after failure: %v", conn.Commands)
	}
}

// The command is POSIX sh: timeout with -k, which busybox has too.
func TestCommandIsPortable(t *testing.T) {
	p := &Prepared{Config: &config.ScriptConfig{Name: "prep", Timeout: 30}}
	got := Command(p, "/var/lib/norca-deployer/scripts/prep.env")
	want := "set -a\n# shellcheck source=/dev/null\n. '/var/lib/norca-deployer/scripts/prep.env'\nset +a\ntimeout -k 10 30 bash '/var/lib/norca-deployer/scripts/prep.sh'"
	if got != want {
		t.Fatalf("Command = %s\nwant      %s", got, want)
	}
}

// A script of the other platform is skipped without a word: a bash or sh
// script on a Windows node, a powershell script on a Linux node.
func TestOtherPlatformSkipped(t *testing.T) {
	plan := &config.DeploymentPlan{Scripts: []config.ScriptConfig{
		{Name: "bash", Phase: config.PhasePreInstall, Inline: "echo bash\n", Interpreter: config.InterpreterBash},
		{Name: "sh", Phase: config.PhasePreInstall, Inline: "echo sh\n", Interpreter: config.InterpreterSh},
		{Name: "ps", Phase: config.PhasePreInstall, Inline: "Write-Output ps\n", Interpreter: config.InterpreterPowerShell},
	}}
	tests := []struct {
		name, platform, family, runs string
	}{
		{"windows node", "windows", config.FamilyWindows, "ps"},
		{"linux node", "linux", config.FamilyDebian, "bash,sh"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			node := &config.NodeConfig{Host: "10.0.0.9", Platform: tt.platform}
			var names []string
			for _, s := range Select(plan.Scripts, config.PhasePreInstall, Target{Node: node, Family: tt.family}) {
				names = append(names, s.Name)
			}
			if got := strings.Join(names, ","); got != tt.runs {
				t.Fatalf("selected %q, want %q", got, tt.runs)
			}
		})
	}

	// Only scripts of the other platform: nothing is run, and nothing is
	// said.
	linuxOnly := &config.DeploymentPlan{Scripts: plan.Scripts[:2]}
	conn := connector.NewFakeConnector()
	node := &config.NodeConfig{Host: "10.0.0.9", Platform: "windows"}
	out := captureStdout(t, func() {
		if err := Run(conn, linuxOnly, config.PhasePreInstall, Target{Node: node, Family: config.FamilyWindows}, nil); err != nil {
			t.Error(err)
		}
	})
	if len(conn.Commands) != 0 || len(conn.Files) != 0 || out != "" {
		t.Fatalf("bash scripts on a Windows node: commands %q, files %d, output %q", conn.Commands, len(conn.Files), out)
	}
}

// A script without an interpreter runs with powershell on a Windows node:
// the state directory gets its access list first, the script and the
// environment file are uploaded as PowerShell files with a BOM, the
// command runs the script, and the environment file is removed after it.
func TestWindowsRun(t *testing.T) {
	plan := &config.DeploymentPlan{Scripts: []config.ScriptConfig{{
		Name: "prep", Phase: config.PhasePreInstall, Inline: "Write-Output $env:DEV\n", Timeout: 30,
		Env: map[string]string{"DEV": "D:", "TOKEN": "!enc:v1:aes-gcm:abc"},
	}}}
	resolve := func(v string) (string, error) {
		if strings.HasPrefix(v, "!enc:") {
			return "s3cr'et", nil
		}
		return v, nil
	}
	node := &config.NodeConfig{Host: "10.0.0.9", Platform: "windows"}
	conn := newOrderedConn()
	if err := Run(conn, plan, config.PhasePreInstall, Target{Node: node, Family: config.FamilyWindows}, resolve); err != nil {
		t.Fatal(err)
	}
	const dir = `C:\ProgramData\norca-deployer\scripts`
	secure := windowsdir.SecureCommands(`C:\ProgramData\norca-deployer`, dir)
	if len(conn.Commands) != len(secure)+4 {
		t.Fatalf("commands: %q", conn.Commands)
	}
	if !slices.Equal(conn.Commands[:len(secure)], secure) {
		t.Errorf("first commands %q, want the directory to be secured", conn.Commands[:len(secure)])
	}
	commands := conn.Commands[len(secure):]
	p, err := Prepare(plan, &plan.Scripts[0], resolve, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The next login of the deployer can be another one, so the files belong to
	// the Administrators: the two of the run before it, the marker at the end.
	if want := windowsdir.OwnCommand(dir+`\prep.ps1`, dir+`\prep.env.ps1`); commands[0] != want {
		t.Errorf("the owner of the uploads: %q, want %q", commands[0], want)
	}
	if want := windowsdir.OwnCommand(dir + `\prep.sha256`); commands[3] != want {
		t.Errorf("the owner of the marker: %q, want %q", commands[3], want)
	}
	if want := []string{"command", "command", `prep.ps1`, `prep.env.ps1`, "command", "command", "command", `prep.sha256`, "command"}; !slices.Equal(conn.order, want) {
		t.Errorf("the order is %q, want %q", conn.order, want)
	}
	commands = commands[1:]
	if want := WindowsCommand(p, dir+`\prep.ps1`, dir+`\prep.env.ps1`); commands[0] != want {
		t.Errorf("run command %q, want %q", commands[0], want)
	}
	if want := `Remove-Item -Force -ErrorAction SilentlyContinue -LiteralPath 'C:\ProgramData\norca-deployer\scripts\prep.env.ps1'`; commands[1] != want {
		t.Errorf("cleanup %q, want %q", commands[1], want)
	}
	if got := string(conn.Files[dir+`\prep.ps1`]); got != "\ufeffWrite-Output $env:DEV\n" {
		t.Errorf("script %q", got)
	}
	if got := string(conn.Files[dir+`\prep.env.ps1`]); got != "\ufeff$env:DEV = 'D:'\n$env:TOKEN = 's3cr''et'\n" {
		t.Errorf("environment file %q", got)
	}
	if got := string(conn.Files[dir+`\prep.sha256`]); got != p.Digest+"\n" {
		t.Errorf("marker %q", got)
	}
	if strings.Contains(commands[0], "s3cr") {
		t.Errorf("secret in the command line")
	}

	// The same script again: the marker skips it.
	conn.Commands = nil
	if err := Run(conn, plan, config.PhasePreInstall, Target{Node: node, Family: config.FamilyWindows}, resolve); err != nil {
		t.Fatal(err)
	}
	if len(conn.Commands) != len(secure) {
		t.Fatalf("unchanged script ran again: %q", conn.Commands)
	}
}

// orderedConn notes the uploads and the commands in their order.
type orderedConn struct {
	*connector.FakeConnector
	order []string
}

func newOrderedConn() *orderedConn { return &orderedConn{FakeConnector: connector.NewFakeConnector()} }

func (c *orderedConn) CopyFile(src io.Reader, dest string, mode os.FileMode) error {
	c.order = append(c.order, dest[strings.LastIndex(dest, `\`)+1:])
	return c.FakeConnector.CopyFile(src, dest, mode)
}

func (c *orderedConn) ExecuteCommand(cmd string) (string, error) {
	c.order = append(c.order, "command")
	return c.FakeConnector.ExecuteCommand(cmd)
}

// A script whose files stay those of the login does not run, and its
// environment file is removed.
func TestWindowsOwnerNotSet(t *testing.T) {
	plan := &config.DeploymentPlan{Scripts: []config.ScriptConfig{{Name: "prep", Phase: config.PhasePreInstall, Inline: "exit 0"}}}
	node := &config.NodeConfig{Host: "10.0.0.9", Platform: "windows"}
	for file, runs := range map[string]int{"prep.ps1": 0, "prep.sha256": 1} {
		conn := connector.NewFakeConnector()
		conn.Handler = func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, "own_file '") && strings.Contains(cmd, file) {
				return "", errBoom{}, true
			}
			return "", nil, false
		}
		err := Run(conn, plan, config.PhasePreInstall, Target{Node: node, Family: config.FamilyWindows}, nil)
		if err == nil || !strings.Contains(err.Error(), `script "prep"`) {
			t.Errorf("%s: err %v", file, err)
		}
		if got := conn.CommandsWithPrefix(". 'C:"); len(got) != runs {
			t.Errorf("%s: the script ran %d times, want %d", file, len(got), runs)
		}
		if got := conn.CommandsWithPrefix("Remove-Item"); len(got) != 1 {
			t.Errorf("%s: environment file not removed: %q", file, conn.Commands)
		}
	}
}

// Nothing is uploaded into a directory that is not safe.
func TestWindowsUnsafeDirectory(t *testing.T) {
	plan := &config.DeploymentPlan{Scripts: []config.ScriptConfig{{Name: "prep", Phase: config.PhasePreInstall, Inline: "exit 0"}}}
	node := &config.NodeConfig{Host: "10.0.0.9", Platform: "windows"}
	conn := connector.NewFakeConnector()
	const why = `C:\ProgramData\norca-deployer\scripts belongs to a user`
	conn.Handler = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "secure_dir '") {
			return "error " + why + "\r\n", errBoom{}, true
		}
		return "", nil, false
	}
	err := Run(conn, plan, config.PhasePreInstall, Target{Node: node, Family: config.FamilyWindows}, nil)
	if err == nil || !strings.Contains(err.Error(), why) || !strings.Contains(err.Error(), "takeown /a") {
		t.Errorf("err %v", err)
	}
	if len(conn.Files) != 0 || len(conn.Commands) != 2 {
		t.Errorf("files %v, commands %q", conn.Files, conn.Commands)
	}
}

// A failing Windows script fails the node, keeps its marker unset, and its
// environment file is removed all the same.
func TestWindowsFailure(t *testing.T) {
	plan := &config.DeploymentPlan{Scripts: []config.ScriptConfig{{Name: "prep", Phase: config.PhasePreInstall, Inline: "exit 3"}}}
	node := &config.NodeConfig{Host: "10.0.0.9", Platform: "windows"}
	conn := connector.NewFakeConnector()
	conn.Failures[". 'C:"] = errBoom{}
	err := Run(conn, plan, config.PhasePreInstall, Target{Node: node, Family: config.FamilyWindows}, nil)
	if err == nil || !strings.Contains(err.Error(), `script "prep" failed`) {
		t.Fatalf("err %v", err)
	}
	if _, ok := conn.Files[`C:\ProgramData\norca-deployer\scripts\prep.sha256`]; ok {
		t.Fatalf("marker written for a failed run")
	}
	if rm := conn.CommandsWithPrefix("Remove-Item"); len(rm) != 1 {
		t.Fatalf("environment file not removed: %q", conn.Commands)
	}
}

// The PowerShell of a Windows node, against golden files: the access list
// of the state directory, the environment file and the command that runs
// a script with its timeout.
func TestWindowsGolden(t *testing.T) {
	dir := windowsdir.SecureCommands(WindowsDeployerDir, WindowsStateDir)
	golden(t, "windows_dir.golden", strings.Join(dir, "\n\n")+"\n")
	for _, cmd := range dir {
		// cmd.exe of the node takes 8191 characters.
		if l := len(connector.PowerShellCommand(cmd)); l > 8000 {
			t.Errorf("the command of the directory has %d characters", l)
		}
	}
	golden(t, "windows_env.golden", RenderPowerShellEnvFile(map[string]string{
		"PLAIN":    "/dev/sdb",
		"QUOTE":    "it's",
		"DOLLAR":   "$HOME $(Get-Date) ${x}",
		"BACKTICK": "a`nb`",
		"NEWLINE":  "line1\nline2",
		"TYPO":     "\u2018a\u2019 \u201ab\u201b",
		"EMPTY":    "",
	}))
	p := &Prepared{Config: &config.ScriptConfig{Name: "prep", Timeout: 30}}
	golden(t, "windows_command.golden", WindowsCommand(p, WindowsStateDir+`\prep.ps1`, WindowsStateDir+`\prep.env.ps1`)+"\n")
	p.Config.Timeout = 0
	if got := WindowsCommand(p, `C:\s.ps1`, `C:\e.ps1`); !strings.Contains(got, "WaitForExit(600000)") || !strings.Contains(got, "timeout of 600 s") {
		t.Errorf("default timeout: %s", got)
	}
	p.Config.Timeout = 3_000_000
	if got := WindowsCommand(p, `C:\s.ps1`, `C:\e.ps1`); !strings.Contains(got, "WaitForExit(2147483647)") {
		t.Errorf("a timeout beyond Int32 milliseconds: %s", got)
	}
}

// golden compares got with testdata/<name>, or writes it with -update.
func golden(t *testing.T, name, got string) {
	t.Helper()
	file := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(got), 0o600); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("%v (run the test with -update to write it)", err)
	}
	if got != strings.ReplaceAll(string(want), "\r\n", "\n") {
		t.Fatalf("%s differs (run with -update after checking the change):\n got: %q\nwant: %q", name, got, want)
	}
}

// captureStdout returns what fn prints.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	fn()
	os.Stdout = stdout
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestSecretEnv(t *testing.T) {
	plan := testPlan()
	plan.Scripts[0].Env["TOKEN"] = "!enc:v1:aes-gcm:abc"
	resolve := func(v string) (string, error) {
		if strings.HasPrefix(v, "!enc:") {
			return "s3cr'et", nil
		}
		return v, nil
	}
	p, err := Prepare(plan, &plan.Scripts[0], resolve, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := RenderEnvFile(p.Env); !strings.Contains(got, `TOKEN='s3cr'\''et'`) {
		t.Fatalf("env file = %q", got)
	}
	if strings.Contains(Command(p, "/x.env"), "s3cr") {
		t.Fatalf("secret leaked into the command line")
	}
}

type errBoom struct{}

func (errBoom) Error() string { return "boom" }

// A script runs with its interpreter, and only on the nodes of its
// families.
func TestInterpreterAndFamilies(t *testing.T) {
	sh := &Prepared{Config: &config.ScriptConfig{Name: "prep", Interpreter: config.InterpreterSh}}
	if got := Command(sh, "/e"); !strings.HasSuffix(got, "timeout -k 10 600 sh '/var/lib/norca-deployer/scripts/prep.sh'") {
		t.Fatalf("Command = %s", got)
	}
	all := []config.ScriptConfig{
		{Name: "any", Phase: config.PhasePreInstall, Inline: "true"},
		{Name: "rhel-only", Phase: config.PhasePreInstall, Inline: "true", Families: []string{config.FamilyRHEL}},
		{Name: "debian-and-alpine", Phase: config.PhasePreInstall, Inline: "true", Families: []string{config.FamilyDebian, config.FamilyAlpine}},
	}
	node := &config.NodeConfig{Host: "10.0.0.1", Platform: "linux"}
	names := func(family string) string {
		var res []string
		for _, s := range Select(all, config.PhasePreInstall, Target{Node: node, Family: family}) {
			res = append(res, s.Name)
		}
		return strings.Join(res, ",")
	}
	if got := names(config.FamilyDebian); got != "any,debian-and-alpine" {
		t.Errorf("debian: %s", got)
	}
	if got := names(config.FamilyRHEL); got != "any,rhel-only" {
		t.Errorf("rhel: %s", got)
	}
}

// Only the programs that a script names are part of its digest, and a script
// without the key keeps the digest that it has on the nodes of today.
func TestDigestOfPrograms(t *testing.T) {
	env := map[string]string{"A": "1"}
	sum := func(names []string, programs map[string]string) string { return digest("body", env, names, programs) }
	const today = "1bc570993efa53ec90d0bcebaf3d75b0e44f2050b83bdacf2a574f68fb48f7d4"
	if got := sum(nil, map[string]string{"tool": "aa"}); got != today {
		t.Errorf("without programs: %s", got)
	}
	first := sum([]string{"tool", "other"}, map[string]string{"tool": "aa", "other": "bb"})
	for name, got := range map[string]string{
		"a new version":   sum([]string{"tool", "other"}, map[string]string{"tool": "ab", "other": "bb"}),
		"a program less":  sum([]string{"tool", "other"}, map[string]string{"tool": "aa"}),
		"another name":    sum([]string{"tool"}, map[string]string{"tool": "aa", "other": "bb"}),
		"without the key": sum(nil, nil),
		"digests swapped": sum([]string{"tool", "other"}, map[string]string{"tool": "bb", "other": "aa"}),
	} {
		if got == first {
			t.Errorf("%s does not change the digest", name)
		}
	}
	if got := sum([]string{"other", "tool"}, map[string]string{"tool": "aa", "other": "bb", "third": "cc"}); got != first {
		t.Error("the order of the names, or a program that is not named, changes the digest")
	}
}
