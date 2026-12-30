// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package disks

import (
	"fmt"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The marker lines of the part of the deployer in /etc/fstab.
const (
	fstabBegin = "# BEGIN norca-deployer storage"
	fstabEnd   = "# END norca-deployer storage"
)

// fstabLine mounts a file system by its UUID. With nofail a node starts also
// when the disk is gone. systemd then does not wait for the mount, except
// before the agent. OpenRC mounts all of fstab before any service that needs
// the network, as the agent does.
func fstabLine(e *Entry, systemd bool) string {
	options, pass := "defaults,nofail", "0"
	if systemd {
		options += ",x-systemd.before=norca.service"
	}
	if e.Filesystem == config.FilesystemExt4 {
		pass = "2" // XFS repairs itself at the mount
	}
	return fmt.Sprintf("UUID=%s %s %s %s 0 %s", e.UUID, e.Mount, e.Filesystem, options, pass)
}

// ReadFstab reads /etc/fstab, "" for a node without one.
func ReadFstab(conn connector.Connector) (string, error) {
	there, err := conn.FileExists(FstabPath)
	if err == nil && !there {
		return "", nil
	}
	var text []byte
	if err == nil {
		text, err = conn.ReadFile(FstabPath)
	}
	if err != nil {
		return "", fmt.Errorf("%s cannot be read: %w", FstabPath, err)
	}
	return string(text), nil
}

// Fstab returns the text of /etc/fstab with the part of the deployer for the
// entries that are formatted, none for no such entry. The other lines stay as
// they are. A line of somebody else for the same file system or directory is
// an error: the system would mount one of the two.
func Fstab(text string, entries []Entry, systemd bool) (string, error) {
	var part []string
	for i := range entries {
		if e := &entries[i]; e.Formatted {
			part = append(part, fstabLine(e, systemd))
		}
	}
	var out strings.Builder
	inside, done := false, false
	write := func() {
		if len(part) > 0 && !done {
			out.WriteString(fstabBegin + "\n" +
				"# Managed by norca-deployer (the storage block of the plan): an apply writes these lines again.\n" +
				strings.Join(part, "\n") + "\n" + fstabEnd + "\n")
		}
		done = true
	}
	for line := range strings.Lines(text) {
		switch bare := strings.TrimRight(line, "\r\n"); {
		case bare == fstabBegin && inside:
			return "", fstabBroken()
		case bare == fstabBegin:
			inside = true
		case bare == fstabEnd && inside:
			inside = false
			write()
		case inside:
		default:
			if err := foreignLine(bare, entries); err != nil {
				return "", err
			}
			out.WriteString(line)
			if !strings.HasSuffix(line, "\n") {
				out.WriteString("\n")
			}
		}
	}
	if inside {
		return "", fstabBroken()
	}
	write()
	res := out.String()
	if len(part) == 0 && !strings.Contains(text, fstabBegin) {
		return text, nil // also without a line break at its end
	}
	return res, nil
}

// FstabEntries are the file systems that the part of the deployer in
// /etc/fstab names: what is left when both records are lost. It is no proof of
// a format, so only a removal asks for it.
func FstabEntries(text string) []Entry {
	var res []Entry
	inside := false
	for line := range strings.Lines(text) {
		switch f := strings.Fields(line); {
		case strings.TrimRight(line, "\r\n") == fstabBegin:
			inside = true
		case strings.TrimRight(line, "\r\n") == fstabEnd:
			inside = false
		case inside && len(f) > 2 && strings.HasPrefix(f[0], "UUID="):
			res = append(res, Entry{Name: f[1], UUID: strings.TrimPrefix(f[0], "UUID="), Mount: f[1], Filesystem: f[2], Formatted: true})
		}
	}
	return res
}

func fstabBroken() error {
	return fmt.Errorf("%s: the lines %q and %q do not belong together any more: put them back around the lines of the deployer, or delete all of them",
		FstabPath, fstabBegin, fstabEnd)
}

func foreignLine(line string, entries []Entry) error {
	f := strings.Fields(line)
	if len(f) < 2 || strings.HasPrefix(f[0], "#") {
		return nil
	}
	for i := range entries {
		e := &entries[i]
		source := strings.ReplaceAll(f[0], `"`, "")
		if f[1] != e.Mount && strings.TrimRight(f[1], "/") != e.Mount && source != e.Device &&
			(e.UUID == "" || source != "UUID="+e.UUID && source != "/dev/disk/by-uuid/"+e.UUID) {
			continue
		}
		return fmt.Errorf("%s has a line of its own for storage[%s]: %q. Remove this line, then the deployer writes one", FstabPath, e.Name, line)
	}
	return nil
}
