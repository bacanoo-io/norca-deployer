// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/backupstore"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Where a restore reads the backup: a destination of the plan, with the login and the CA that the
// servers get for it, or another place that the user names.

// prefixIn is the part of the bucket or of the directory that a destination has for the region.
func (s *restoreRun) prefixIn(d *config.BackupDestinationConfig) string {
	prefix := cmp.Or(d.Prefix, backupstore.DefaultPrefix)
	return strings.Trim(strings.ReplaceAll(prefix, "${region}", s.r.plan.Metadata.Region), "/")
}

// store finds the S3 destination of the plan that the backup comes from, nil for none. ofPlan says
// that its bucket is that of from. Another bucket is looked for at the first endpoint of the plan,
// and it gets no login: that of the plan is for its own buckets.
func (s *restoreRun) store(from *url.URL) (d *config.BackupDestinationConfig, ofPlan bool) {
	var first, sameBucket *config.BackupDestinationConfig
	all := s.r.plan.Backup.AllDestinations()
	for i := range all {
		d := &all[i]
		if !d.IsS3() {
			continue
		}
		first = cmp.Or(first, d)
		if d.Bucket != from.Host {
			continue
		}
		sameBucket = cmp.Or(sameBucket, d)
		if prefix := s.prefixIn(d); prefix == "" || isBelow(strings.Trim(from.Path, "/"), prefix) {
			return d, true
		}
	}
	return cmp.Or(sameBucket, first), sameBucket != nil
}

// storeAccess is what the norca program needs for an S3 store: its arguments, and the login of the
// plan, nil for the one of this machine. The flags of the user come before the plan.
func (s *restoreRun) storeAccess(from *url.URL) (args []string, login *backupstore.Login, err error) {
	r, o := s.r, &s.o.S3
	region, ca := o.Region, o.CAFile
	add := func(flag, value string) {
		if value != "" {
			args = append(args, flag, value)
		}
	}
	if d, ofPlan := s.store(from); d != nil {
		add("-endpoint", d.Endpoint)
		if d.ForcePathStyle {
			args = append(args, "-force-path-style")
		}
		if d.CAFile != "" && ca == "" {
			text, err := readCertificates(r.store, r.plan.ResolveLocalPath(d.CAFile))
			if err != nil {
				return nil, nil, fmt.Errorf("the ca_file of the backup destination %q: %w", d.Name, err)
			}
			ca = s.copyFile(storeCAFile)
			if err := os.WriteFile(ca, text, 0o600); err != nil {
				return nil, nil, fmt.Errorf("the CA of the backup store: %w", err)
			}
		}
		if ofPlan {
			region = cmp.Or(region, d.Region)
		}
		if ofPlan && o.CredentialsFile == "" && o.Profile == "" {
			if login, err = resolveBackupLogin(r.plan, r.store, r.vault, d); err != nil {
				return nil, nil, fmt.Errorf("the login of the backup destination %q: auth.%w", d.Name, err)
			}
			if login != nil {
				r.printf("    The login to the store is that of the backup destination %q of the plan\n", d.Name)
			}
		}
	}
	add("-s3-region", region)
	add("-credentials-file", o.CredentialsFile)
	add("-profile", o.Profile)
	add("-ca-file", ca)
	return args, login, nil
}

// sourceMounted refuses a directory of this machine whose file system is not mounted: it would
// look like a store without a backup.
func (s *restoreRun) sourceMounted(ctx context.Context, from *url.URL) error {
	if from.Scheme != "file" || from.Host != "" {
		return nil
	}
	dir := path.Clean(from.Path)
	missing, err := s.r.tools.missingMount(ctx, dir)
	if err != nil {
		return fmt.Errorf("the directory %s with the backups: %w", dir, err)
	}
	if missing != "" {
		return fmt.Errorf("the backups are in %s, and %s has a mount at %s, which is not mounted now. Mount it, and run the restore again", dir, disks.FstabPath, missing)
	}
	for _, t := range slices.Concat(s.masters, s.clients) {
		if !strings.EqualFold(t.node.Connection.Mode, "local") {
			continue // its disks are not of this machine
		}
		list, err := s.r.unmounted(t, []string{dir})
		if err != nil {
			return fmt.Errorf("%s: %w", config.NodeKey(t.node), err)
		}
		if len(list) > 0 {
			return fmt.Errorf("the backups are in %s, and %s is not mounted at %s. Mount it by hand, as `mount DEVICE DIRECTORY`, and run the restore again", dir, list[0].device, list[0].mount)
		}
	}
	return nil
}

// missingMount is the place of a mount in the fstab of this machine that a directory would be in
// and is not, "" for none.
func missingMount(ctx context.Context, dir string) (string, error) {
	if runtime.GOOS != "linux" {
		return "", nil
	}
	d, err := askDirectory(connector.NewLocalConnector(ctx), directoryQuestion(dir))
	switch {
	case errors.Is(err, errLateDirectory):
		return "", err
	case err != nil:
		return "", nil //nolint:nilerr // the norca program says what is wrong with the directory
	}
	return d.missingMount(d.realPath(dir)), nil
}

// otherDestinations names the destinations of the plan after the first one, each with the command that
// restores from it. The newest backup of each can be another one, so a person chooses.
func (s *restoreRun) otherDestinations() string {
	all := s.r.plan.Backup.AllDestinations()
	if len(all) < 2 {
		return ""
	}
	var text strings.Builder
	text.WriteString("\nThe plan has other destinations. The restore does not take one by itself, because its newest backup can be another one:")
	for i := range all[1:] {
		d := &all[i+1]
		from, name, note := s.address(d), cmp.Or(d.Name, s.r.plan.Backup.DestinationAt(i+1)), ""
		if !d.IsS3() {
			note = " (this machine needs the directory)"
		} else if found, _ := s.store(from); *found != *d {
			fmt.Fprintf(&text, "\n - %s: --from cannot name it, because %s has the same bucket and prefix. To use it, put it first in the plan", name, found.Name)
			continue
		} else if d.Auth == nil || d.Auth.Type == config.BackupAuthNode {
			note = " (the plan has no login for it: put one into the environment, or add --credentials-file)"
		}
		fmt.Fprintf(&text, "\n - %s%s:\n     %s", name, note, s.o.Again(from.String()))
	}
	return text.String() + "\nChoose one, and run its command"
}

// whereBackupsAre helps when this machine cannot read the destination of the plan. The directory of
// a destination is on the servers, or on a share that they mount.
func (s *restoreRun) whereBackupsAre() string {
	const bring = "bring the folder of the backup here and name it with --from file:///DIRECTORY"
	all := s.r.plan.Backup.AllDestinations()
	if len(all) == 0 || all[0].IsS3() {
		return "If this machine does not reach the destination of the plan, " + bring
	}
	text := fmt.Sprintf("The directory %s of the plan is one of the servers. If this machine does not have it too, %s", all[0].Path, bring)
	var lines []string
	for _, t := range s.masters {
		list, err := s.r.unmounted(t, []string{path.Clean(all[0].Path)})
		if err != nil {
			continue // it is only a hint
		}
		for _, a := range list {
			lines = append(lines, fmt.Sprintf("%s: %s is not mounted at %s", config.NodeKey(t.node), a.device, a.mount))
		}
	}
	if len(lines) > 0 {
		slices.Sort(lines)
		text += "\nThese servers have a file system for this directory that is not mounted, so mount it before you look for the backups there:\n - " + strings.Join(lines, "\n - ")
	}
	return text
}
