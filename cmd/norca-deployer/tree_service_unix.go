//go:build !windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/spf13/cobra"
)

// systemdUnitDir is where the units of the administrator are.
const systemdUnitDir = "/etc/systemd/system"

// runService runs the watcher until SIGINT or SIGTERM. Only Windows has
// services that talk to the process; serviceName is not used here.
func runService(_ string, run func(ctx context.Context) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx)
}

// systemctl runs systemctl with args and returns its output.
func systemctl(cmd *cobra.Command, args ...string) (string, error) {
	out, err := exec.CommandContext(cmd.Context(), "systemctl", args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func needSystemd() error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("tree service manages systemd units on Linux and services on Windows, not on %s: tree service install --print prints the unit", runtime.GOOS)
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		return errors.New("systemctl is not found: tree service install --print prints the unit to install by hand")
	}
	return nil
}

func installService(cmd *cobra.Command, s *serviceSpec) error {
	if err := needSystemd(); err != nil {
		return err
	}
	if s.User != "" {
		if _, err := user.Lookup(s.User); err != nil {
			return fmt.Errorf("the user %s: %w (create it first, e.g. useradd --system --no-create-home --shell /usr/sbin/nologin %s)", s.User, err, s.User)
		}
	}
	if _, err := os.Stat(s.Config); err != nil {
		return fmt.Errorf("--config: %w", err)
	}
	if s.EnvFile != "" {
		info, err := os.Stat(s.EnvFile)
		if err != nil {
			return fmt.Errorf("--env-file: %w", err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] %s can be read by others (mode %o): it holds the master key and the tokens; chmod 600 it\n", s.EnvFile, info.Mode().Perm())
		}
	}

	path := filepath.Join(systemdUnitDir, s.Name+".service")
	if err := os.WriteFile(path, []byte(systemdUnit(s)), 0o644); err != nil { //nolint:gosec // G306: a unit file is read by systemd and holds no secret
		return err
	}
	if out, err := systemctl(cmd, "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w: %s", err, out)
	}
	if out, err := systemctl(cmd, "enable", s.Name+".service"); err != nil {
		return fmt.Errorf("systemctl enable %s: %w: %s", s.Name, err, out)
	}

	w := cmd.OutOrStdout()
	fmt.Fprintf(w, "Installed and enabled %s (not started).\n", path)
	fmt.Fprintf(w, "First see what it would do:  %s %s --mode plan-only\n", s.Binary, strings.Join(s.watchArgs()[:4], " "))
	fmt.Fprintf(w, "Then start it:               systemctl start %s\n", s.Name)
	return nil
}

func uninstallService(cmd *cobra.Command, name string) error {
	if err := needSystemd(); err != nil {
		return err
	}
	path := filepath.Join(systemdUnitDir, name+".service")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s is not installed (%s does not exist)", name, path)
	}
	if out, err := systemctl(cmd, "disable", "--now", name+".service"); err != nil {
		fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] systemctl disable --now %s: %v: %s\n", name, err, out)
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	if out, err := systemctl(cmd, "daemon-reload"); err != nil {
		return fmt.Errorf("systemctl daemon-reload: %w: %s", err, out)
	}
	fmt.Fprintf(cmd.OutOrStdout(), "Stopped, disabled and removed %s.\n", name)
	return nil
}

func serviceStatus(cmd *cobra.Command, name string) error {
	if err := needSystemd(); err != nil {
		return err
	}
	unit := name + ".service"
	// is-enabled and is-active answer with a state and a non-zero exit
	// code for every state but the good one.
	enabled, _ := systemctl(cmd, "is-enabled", unit)
	active, _ := systemctl(cmd, "is-active", unit)
	if enabled == "" {
		enabled = "not-found"
	}
	fmt.Fprintf(cmd.OutOrStdout(), "%s: %s, %s\n", name, enabled, active)
	return nil
}
