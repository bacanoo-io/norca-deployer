// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package service

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/shelltest"
)

// The preview of the removal names the files of the service that the node has,
// and nothing on a node without the service.
func TestRemoveStepsPreview(t *testing.T) {
	for name, tc := range map[string]struct {
		m     Manager
		files []string
	}{
		"systemd": {Systemd{}, []string{UnitPath}},
		"openrc":  {OpenRC{}, []string{runlevelLink, InitScriptPath}},
	} {
		t.Run(name, func(t *testing.T) {
			s := tc.m.RemoveSteps(testPaths)[0]
			// shellcheck refuses a loop over one value (SC2043).
			if loop := regexp.MustCompile(`for \w+ in \S+; do`).FindString(step.PreviewCommand(&s)); loop != "" {
				t.Errorf("a loop with one round: %s", loop)
			}
			shelltest.Each(t, func(t *testing.T, shell []string) {
				root := t.TempDir()
				cmd := strings.ReplaceAll(step.PreviewCommand(&s), "/etc/", shelltest.Path(root)+"/etc/")
				if out, err := shelltest.Run(t, shell, "", cmd); err != nil || out != "" {
					t.Errorf("without the service: %v\n%s", err, out)
				}
				var want strings.Builder
				for _, f := range tc.files {
					if err := os.MkdirAll(filepath.Join(root, filepath.Dir(f)), 0o750); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(root, f), nil, 0o600); err != nil {
						t.Fatal(err)
					}
					want.WriteString("removed " + shelltest.Path(root) + f + "\n")
				}
				want.WriteString("log the norca service stops\n")
				if out, err := shelltest.Run(t, shell, "", cmd); err != nil || out != want.String() {
					t.Errorf("with the service: %v\n%s\nwant:\n%s", err, out, want.String())
				}
			})
		})
	}
}

// Apply of the Windows service, as it was before it got a preview: the two
// share their text, and the preview has none of the changes.
func TestWindowsInstallPreview(t *testing.T) {
	paths := &storage.ResolvedPaths{Platform: "windows", BinDir: `C:\norca\bin`, ConfigDir: `C:\norca\config`}
	s := Windows{}.InstallSteps(paths, Unit{})[0]
	image := "'" + WindowsImagePath(paths) + "'"
	apply := `$svc = Get-Service -Name norca -ErrorAction SilentlyContinue
if (-not $svc) {
  New-Service -Name norca -DisplayName 'Norca Orchestration Agent' -BinaryPathName ` + image + ` -StartupType Automatic | Out-Null
  'changed norca service'
} else {
  $key = 'HKLM:\SYSTEM\CurrentControlSet\Services\norca'
  if ((Get-ItemProperty -Path $key).ImagePath -ne ` + image + `) {
    Set-ItemProperty -Path $key -Name ImagePath -Value ` + image + `
    'changed norca service'
  }
  Set-Service -Name norca -StartupType Automatic
}
sc.exe failure norca reset= 86400 actions= restart/5000/restart/10000// | Out-Null`
	if s.Apply != apply {
		t.Errorf("apply:\n%s\nwant:\n%s", s.Apply, apply)
	}
	var preview strings.Builder
	for line := range strings.SplitSeq(apply, "\n") {
		if strings.Contains(line, "New-Service") || strings.Contains(line, "Set-") || strings.Contains(line, "sc.exe") {
			continue
		}
		preview.WriteString(line + "\n")
	}
	if s.Preview+"\n" != preview.String() {
		t.Errorf("preview:\n%s\nwant:\n%s", s.Preview, preview.String())
	}
}

// A preview asks whether the agent runs, and tells of a restart and a stop
// without a command on the node.
func TestManagerPreview(t *testing.T) {
	for name, m := range map[string]Manager{"systemd": Systemd{}, "openrc": OpenRC{}, "windows": Windows{}} {
		t.Run(name, func(t *testing.T) {
			n := connector.NewFakeConnector()
			n.Responses["(Get-Service"] = "Running"
			p := connector.Preview(n)
			if !m.IsRunning(p) || len(n.Commands) != 1 {
				t.Fatalf("a running agent looks stopped: %q", n.Commands)
			}
			if err := m.Restart(p, &storage.ResolvedPaths{BinDir: "/opt/norca/bin"}); err != nil {
				t.Error(err)
			}
			if err := m.Stop(p); err != nil {
				t.Error(err)
			}
			if len(n.Commands) != 1 {
				t.Errorf("the preview ran %q", n.Commands[1:])
			}
			var got []string
			for _, c := range p.Changes() {
				got = append(got, string(c.Kind)+": "+c.What)
			}
			if want := []string{"run: the norca service restarts", "run: the norca service stops"}; !slices.Equal(got, want) {
				t.Errorf("got %q, want %q", got, want)
			}
		})
	}
}
