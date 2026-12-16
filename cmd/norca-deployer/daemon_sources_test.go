// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/spf13/cobra"
)

// subcommand is the subcommand name of cmd.
func subcommand(t *testing.T, cmd *cobra.Command, name string) *cobra.Command {
	t.Helper()

	for _, c := range cmd.Commands() {
		if c.Name() == name {
			return c
		}
	}

	t.Fatalf("%s has no subcommand %s", cmd.Name(), name)

	return nil
}

// The daemons run unattended, from webhooks: by default they fetch the
// sources of their stacks with the credentials of the bindings and of the
// environment only, not with those of the person who runs them (rigger
// login, the ssh agent), and read no source on their machine: whoever can
// push would read it. --use-login-credentials and --allow-local-sources
// add those. A command a person runs takes them.
func TestDaemonSources_ByDefault(t *testing.T) {
	for _, cmd := range []*cobra.Command{subcommand(t, newGitOpsCmd(), "daemon"), newTreeWatchCmd()} {
		for _, name := range []string{"use-login-credentials", "allow-local-sources"} {
			f := cmd.Flags().Lookup(name)
			if f == nil || f.DefValue != "false" {
				t.Errorf("%s: --%s %+v, want a flag that is off by default", cmd.CommandPath(), name, f)
			}
		}
	}

	if s := daemonSources(false, false); s.Login || s.AllowLocal || !s.Environment || s.LocalFlag != "--allow-local-sources" {
		t.Errorf("the sources of a daemon: %+v, want the environment only", s)
	}
	if s := daemonSources(true, false); !s.Login || s.AllowLocal {
		t.Errorf("--use-login-credentials: %+v, want login", s)
	}
	if s := daemonSources(false, true); s.Login || !s.AllowLocal {
		t.Errorf("--allow-local-sources: %+v, want local sources", s)
	}
	if s := cliSources(); !s.Login || !s.Environment || !s.AllowLocal {
		t.Errorf("the sources of the CLI: %+v, want all", s)
	}
}
