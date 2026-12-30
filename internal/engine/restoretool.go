// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	"github.com/bacanoo-io/norca-deployer/internal/backupstore"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A restore runs the norca program on the machine of the operator: it copies the backup from its
// store and asks the restored server through a forwarded port, where no node could help.

// giveTool is the way on when the deployer finds no program itself.
const giveTool = "give the norca program for this machine with --norca-binary"

// norcaTool finds the norca program for this machine: the one of the flag --norca-binary, else
// the one on the PATH, else the release of the plan. It has the version of the plan, because the
// program that reads a backup must know what the servers wrote.
//
// A package or a local file is for the nodes, and the plan does not know its version. So the
// operator gives the program then. The release is asked for after the binaries of the nodes: one
// checksum in the plan belongs to the first platform that somebody asks for.
func (r *Runner) norcaTool(ctx context.Context, flag string) (path string, err error) {
	if path, err = r.findTool(ctx, flag); err != nil {
		return "", err
	}
	// It gets the identity that opens the backup and the management token.
	r.printf("    The norca program of this machine: %s\n", path)
	return path, nil
}

func (r *Runner) findTool(ctx context.Context, flag string) (path string, err error) {
	rel := r.plan.Release
	promised := rel.Source == config.ReleaseOfficial || rel.Source == config.ReleaseCustomURL
	if flag != "" {
		if path, err = filepath.Abs(flag); err != nil {
			return "", fmt.Errorf("--norca-binary %s: %w", flag, err)
		}
		version, err := r.toolVersion(ctx, path)
		if err == nil && promised && !sameVersion(version, rel.Version) {
			err = otherVersion(path, version, rel.Version)
		}
		if err != nil {
			return "", fmt.Errorf("--norca-binary: %w", err)
		}
		return path, nil
	}
	if !promised {
		return "", fmt.Errorf("release.source %s says nothing of the version of the servers: %s", rel.Source, giveTool)
	}

	if path, err = exec.LookPath("norca"); err == nil {
		version, err := r.toolVersion(ctx, path)
		if err == nil && sameVersion(version, rel.Version) {
			return filepath.Abs(path)
		}
		if err == nil {
			err = otherVersion(path, version, rel.Version)
		}
		if ctx.Err() != nil {
			return "", err
		}
		r.printf("    The norca program on the PATH is not used: %v\n", err)
	}

	f, err := r.artifacts.NorcaBinary(ctx, runtime.GOOS, runtime.GOARCH, machineLibc())
	if err != nil {
		return "", fmt.Errorf("the norca program for this machine (%s/%s): %w; %s", runtime.GOOS, runtime.GOARCH, err, giveTool)
	}
	return filepath.Abs(f.Path)
}

func otherVersion(path, version, plan string) error {
	return fmt.Errorf("%s is Norca %s, and the plan has %s", path, withV(version), withV(plan))
}

// machineLibc is the C library of this machine, by the one of its shell.
func machineLibc() string {
	if artifacts.BinaryLibc("/bin/sh") == artifacts.LibcMusl {
		return artifacts.LibcMusl
	}
	return artifacts.LibcGlibc
}

// versionLimit is how long the norca program may take to say its version.
const versionLimit = time.Minute

// toolVersion asks a norca program for its version. Nobody knows yet that it is one, so it does
// not get the login to the store of the backups.
func (r *Runner) toolVersion(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, versionLimit)
	defer cancel()
	out, _, err := r.runTool(ctx, path, toolAccess{noStore: true}, "version")
	if err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	version := norcaVersion(out)
	if version == "" {
		return "", fmt.Errorf("%s is not the norca program: it does not say its version", path)
	}
	return version, nil
}

// norcaVersion is the version in the answer of `norca version`, "" for any other answer.
func norcaVersion(out string) string {
	first, _, _ := strings.Cut(out, "\n")
	version, ok := strings.CutPrefix(strings.TrimSpace(first), "Norca ")
	if !ok {
		return ""
	}
	return version
}

// toolAccess is how a call of the norca program reaches a cluster. The zero value is for a call
// that needs none.
type toolAccess struct {
	Addr, Token, Region string
	// Files on this machine.
	CACert, ClientCert, ClientKey string
	// ServerName is the name that the certificate of the server must have. The address of a
	// forwarded port is no name of it.
	ServerName string
	// noStore: the call gets no login to the store of the backups. store is that of the plan, nil
	// for the one of this machine.
	noStore bool
	store   *backupstore.Login
}

// env is the environment of a call: that of the deployer, which can have the login to the store of
// the backups, without the variables of norca. Those are for another cluster, and one of them
// switches the check of the certificate off. The login of the plan stands alone: a session token
// beside it would be of another one.
func (a *toolAccess) env() []string {
	var res []string
	leaveOut := []string{"NORCA_"}
	if a.noStore || a.store != nil {
		leaveOut = append(leaveOut, "AWS_", "MINIO_")
	}
	for _, e := range os.Environ() {
		if !slices.ContainsFunc(leaveOut, func(p string) bool { return strings.HasPrefix(strings.ToUpper(e), p) }) {
			res = append(res, e)
		}
	}
	login := cmp.Or(a.store, &backupstore.Login{})
	for _, v := range [][2]string{
		{"AWS_ACCESS_KEY_ID", login.AccessKey}, {"AWS_SECRET_ACCESS_KEY", login.SecretKey}, {"AWS_SESSION_TOKEN", login.SessionToken},
		{"NORCA_ADDR", a.Addr}, {"NORCA_TOKEN", a.Token}, {"NORCA_REGION", a.Region}, {"NORCA_CACERT", a.CACert},
		{"NORCA_CLIENT_CERT", a.ClientCert}, {"NORCA_CLIENT_KEY", a.ClientKey}, {"NORCA_TLS_SERVER_NAME", a.ServerName},
	} {
		if v[1] != "" {
			res = append(res, v[0]+"="+v[1])
		}
	}
	return res
}

// storeSecrets are the variables from which the norca program takes a secret of its login to the
// store of the backups.
var storeSecrets = []string{"AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY", "AWS_SESSION_TOKEN", "AWS_CONTAINER_AUTHORIZATION_TOKEN",
	"MINIO_SECRET_KEY", "MINIO_ROOT_PASSWORD"}

// secrets are the values that no output, error or argument of a call may have.
func (a *toolAccess) secrets() []string {
	res := []string{a.Token}
	for _, name := range storeSecrets {
		res = append(res, os.Getenv(name))
	}
	if a.store != nil {
		res = append(res, a.store.SecretKey, a.store.SessionToken)
	}
	return res
}

// toolPatience is how long the norca program may clean up after an interrupt. The copy of a
// backup ends its requests first and then removes its files, which takes up to 65 seconds.
var toolPatience = 90 * time.Second

// runTool runs the norca program on this machine and returns its standard output. The standard
// error is in the error, and the lines of a program that succeeds are warnings. ctx is the gentle end, as in Apply: the program gets the interrupt and
// cleans up. Runner.Abort ends it at once.
//
// The secrets are in the environment. A value that is one is refused as an argument, because
// every user of the machine sees the arguments of a program.
func (r *Runner) runTool(ctx context.Context, path string, access toolAccess, args ...string) (stdout string, warnings []string, err error) {
	words := args
	if i := slices.IndexFunc(args, func(a string) bool { return strings.HasPrefix(a, "-") }); i >= 0 {
		words = args[:i]
	}
	what := "norca " + strings.Join(words, " ")
	secrets := access.secrets()
	for _, s := range secrets {
		if s != "" && strings.Contains(strings.Join(args, "\n"), s) {
			return "", nil, errors.New("a call of the norca program has a secret in its arguments")
		}
	}

	var out, errOut bytes.Buffer
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env, cmd.Stdout, cmd.Stderr = access.env(), &out, &errOut
	ownGroup(cmd)
	cmd.Cancel = func() error {
		if err := interrupt(cmd.Process); err != nil {
			return cmd.Process.Kill()
		}
		return nil
	}
	cmd.WaitDelay = toolPatience
	if err = cmd.Start(); err == nil {
		stop := context.AfterFunc(r.abortCtx(), func() { _ = cmd.Process.Kill() })
		err = cmd.Wait()
		stop()
		if err != nil && cmd.ProcessState != nil && cmd.ProcessState.Success() && ctx.Err() != nil {
			err = nil // the interrupt came when the work was done
		}
	}
	stdout = out.String()
	if err != nil {
		if ctx.Err() != nil {
			err = fmt.Errorf("interrupted: %w (%w)", ctx.Err(), err)
		}
		if said := strings.TrimSpace(errOut.String()); said != "" {
			err = fmt.Errorf("%w: %s", err, said)
		}
		err = fmt.Errorf("%s: %w", what, err)
	}
	red := newRedactor(secrets, append(r.accessKeys(), cmp.Or(access.store, &backupstore.Login{}).AccessKey)...)
	if err == nil {
		// The text goes through as one, for a secret that goes over the end of a line.
		for line := range strings.Lines(red.text(errOut.String())) {
			if line = strings.TrimSpace(line); line != "" {
				warnings = append(warnings, line)
			}
		}
	}
	return red.known(stdout, true), warnings, red.err(err)
}
