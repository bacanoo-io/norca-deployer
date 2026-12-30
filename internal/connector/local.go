// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"
)

// LocalConnector executes commands and file operations directly on the local operating system.
type LocalConnector struct {
	ctx context.Context
	// MaxAnswer is as in SSHOptions.
	MaxAnswer int64
}

// NewLocalConnector returns a connector for this machine. The commands it
// starts are killed when ctx is done; a nil ctx never ends them.
func NewLocalConnector(ctx context.Context) *LocalConnector {
	if ctx == nil {
		ctx = context.Background()
	}
	return &LocalConnector{ctx: ctx}
}

func (l *LocalConnector) ExecuteCommand(cmd string) (string, error) {
	stdout, stderr, err := l.run(l.ctx, cmd)
	return localOutput(stdout, stderr, err)
}

// ExecuteStdout implements StdoutRunner.
func (l *LocalConnector) ExecuteStdout(cmd string) (string, error) {
	stdout, stderr, err := l.run(l.ctx, cmd)
	if err != nil {
		_, err = localOutput(stdout, stderr, err)
	}
	return stdout, err
}

// localOutput joins stdout and stderr; a failed command's error carries
// them.
func localOutput(stdout, stderr string, err error) (string, error) {
	if errors.Is(err, ErrTooLarge) {
		return "", err
	}
	output := stdout
	if stderr != "" {
		if output != "" {
			output += "\n"
		}
		output += stderr
	}

	if err != nil {
		return output, fmt.Errorf("command execution failed: %w (output: %s)", err, output)
	}
	return output, nil
}

// run runs a command and returns its standard output and error apart.
func (l *LocalConnector) run(ctx context.Context, cmd string) (string, string, error) {
	var execCmd *exec.Cmd
	ctx, kill := context.WithCancel(ctx)
	defer kill()

	if runtime.GOOS == "windows" {
		execCmd = exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", cmd)
	} else {
		// The POSIX dialect: sh, as on a node over SSH.
		execCmd = exec.CommandContext(ctx, "sh", "-c", cmd)
		killGroup(execCmd)
	}
	// After an abort the wait for the output ends even when a process
	// that was not killed holds the pipes.
	execCmd.WaitDelay = 5 * time.Second

	stdout := answer{limit: l.MaxAnswer, full: kill}
	stderr := stdout
	execCmd.Stdout = &stdout
	execCmd.Stderr = &stderr

	err := execCmd.Run()
	if stdout.over || stderr.over {
		return "", "", tooLarge(l.MaxAnswer)
	}
	return stdout.buf.String(), stderr.buf.String(), err
}

// CopyFile implements Connector: the content goes to a private temporary
// file next to the destination, gets the mode (whatever the umask) and is
// renamed into place, so that a broken write never leaves a cut file. On Windows
// an empty file that is there is written in place, as over SSH: somebody made it
// for its access list, which a new file would not have.
func (l *LocalConnector) CopyFile(srcReader io.Reader, destPath string, mode os.FileMode) error {
	if runtime.GOOS == "windows" {
		if info, err := os.Lstat(destPath); err == nil && info.Mode().IsRegular() && info.Size() == 0 {
			return writeInPlace(srcReader, destPath)
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(destPath), "."+filepath.Base(destPath)+".norca-tmp-*")
	if err != nil {
		return fmt.Errorf("failed to create destination file (%s): %w", destPath, err)
	}
	discard := func() { _ = os.Remove(tmp.Name()) }

	_, copyErr := io.Copy(tmp, srcReader)
	if closeErr := tmp.Close(); copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		discard()
		return fmt.Errorf("failed to copy file contents (%s): %w", destPath, copyErr)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(tmp.Name(), mode.Perm()); err != nil {
			discard()
			return fmt.Errorf("failed to set the mode of %s: %w", destPath, err)
		}
	}
	if err := os.Rename(tmp.Name(), destPath); err != nil {
		discard()
		return fmt.Errorf("failed to move %s into place: %w", destPath, err)
	}
	return nil
}

func writeInPlace(srcReader io.Reader, destPath string) error {
	file, err := os.OpenFile(destPath, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return fmt.Errorf("failed to open the destination file (%s): %w", destPath, err)
	}
	_, err = io.Copy(file, srcReader)
	if err = errors.Join(err, file.Close()); err != nil {
		return fmt.Errorf("failed to copy file contents (%s): %w", destPath, err)
	}
	return nil
}

func (l *LocalConnector) ReadFile(path string) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return readAnswer(file, l.MaxAnswer)
}

func (l *LocalConnector) FileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

var _ Chmoder = (*LocalConnector)(nil)

// FileMode implements Chmoder.
func (l *LocalConnector) FileMode(path string) (os.FileMode, error) {
	if runtime.GOOS == "windows" {
		return 0, errors.ErrUnsupported
	}
	fi, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	return chmodMode(fi.Mode()), nil
}

// Chmod implements Chmoder.
func (l *LocalConnector) Chmod(path string, mode os.FileMode) error {
	if runtime.GOOS == "windows" {
		return errors.ErrUnsupported
	}
	return os.Chmod(path, mode.Perm())
}

// MkdirAll implements Connector: the directory is created and gets the mode,
// with its setuid, setgid and sticky bits, whatever the umask, also when it
// exists; mode 0 only creates it. Windows has no POSIX modes.
func (l *LocalConnector) MkdirAll(dirPath string, mode os.FileMode) error {
	if mode == 0 {
		return os.MkdirAll(dirPath, 0o755) //nolint:gosec // G301: mode 0 means the documented default 0755 for a new directory
	}
	if err := os.MkdirAll(dirPath, mode.Perm()); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		return nil
	}
	return os.Chmod(dirPath, chmodMode(mode))
}

func (l *LocalConnector) Close() error {
	return nil
}
