// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/backupstore"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The files of the backup stores in the TLS directory of the servers.
const (
	// backupCredentialsFile has the logins of all destinations, a profile each.
	backupCredentialsFile = "backup-credentials" //nolint:gosec // G101: the name of a file
	// backupCAFiles are the names of backupCAFileName.
	backupCAFiles = "backup-*-ca.pem"
)

// backupCAHead is the first line of a CA of a store on the servers. A PEM file can have text before
// its blocks.
const backupCAHead = "# The CA of a backup store, " + backupstore.WrittenMark + "\n"

func backupCAFileName(destination string) string { return "backup-" + destination + "-ca.pem" }

// backupStore is what the servers get for a destination of the backups besides norca.hcl.
type backupStore struct {
	name  string             // of the destination
	login *backupstore.Login // nil when the servers find it by themselves
	ca    []byte             // nil without ca_file
}

type backupStores []backupStore

// resolveBackupStores reads the logins and the CAs of the backup destinations on the deployer
// machine, once for every server. A server does not start its backups with a file that it cannot
// read, so a wrong one is an error before any node is changed.
func resolveBackupStores(plan *config.DeploymentPlan, store *state.Store, vault *crypto.Vault) (backupStores, error) {
	if plan.Backup == nil || !plan.Backup.Enabled {
		return nil, nil
	}
	var res backupStores
	for i, d := range plan.Backup.AllDestinations() {
		at := plan.Backup.DestinationAt(i)
		s := backupStore{name: d.Name}
		var err error
		if s.login, err = resolveBackupLogin(plan, store, vault, &d); err != nil {
			return nil, fmt.Errorf("%s.auth.%w", at, err)
		}
		if d.CAFile != "" {
			if s.ca, err = readCertificates(store, plan.ResolveLocalPath(d.CAFile)); err != nil {
				return nil, fmt.Errorf("%s.ca_file: %w", at, err)
			}
			if !bytes.HasPrefix(s.ca, []byte(backupCAHead)) { // an import can have read such a file
				s.ca = append([]byte(backupCAHead), s.ca...)
			}
		}
		res = append(res, s)
	}
	return res, nil
}

// resolveBackupLogin is the login of a backup destination in clear, nil when the plan leaves it
// to the servers. The error begins with a key of auth, and has no part of the login.
func resolveBackupLogin(plan *config.DeploymentPlan, store *state.Store, vault *crypto.Vault, d *config.BackupDestinationConfig) (*backupstore.Login, error) {
	var login backupstore.Login
	switch d.AuthType() {
	case config.BackupAuthKeys:
		for _, k := range []struct {
			key, value string
			into       *string
		}{
			{"access_key", d.Auth.AccessKey, &login.AccessKey}, {"secret_key", d.Auth.SecretKey, &login.SecretKey},
			{"session_token", d.Auth.SessionToken, &login.SessionToken},
		} {
			var err error
			if *k.into, err = resolveSecretWith(vault, k.value); err != nil {
				return nil, fmt.Errorf("%s: %w", k.key, err)
			}
		}
		if err := login.Check(); err != nil {
			return nil, fmt.Errorf("type keys: %w", err)
		}
	case config.BackupAuthFile:
		path := plan.ResolveLocalPath(d.Auth.File)
		text, ok, err := store.ReadUserSecret(path)
		if err != nil {
			return nil, fmt.Errorf("file: %w", err)
		}
		if !ok {
			return nil, fmt.Errorf("file: %s not found", path)
		}
		if login, err = backupstore.ReadProfile([]byte(text), d.Auth.Profile); err != nil {
			return nil, fmt.Errorf("file: %s, profile %q: %w", path, profileName(d.Auth), err)
		}
	default:
		return nil, nil //nolint:nilnil // no login is an answer, not a fault
	}
	return &login, nil
}

func profileName(a *config.BackupAuthConfig) string {
	if a.Profile == "" {
		return backupstore.DefaultProfile
	}
	return a.Profile
}

// profiles are those of backupCredentialsFile.
func (s backupStores) profiles() []backupstore.Profile {
	var res []backupstore.Profile
	for _, one := range s {
		if one.login != nil {
			res = append(res, backupstore.Profile{Name: one.name, Login: *one.login})
		}
	}
	return res
}

// secrets are those of the logins, without the access keys (accessKeys).
func (s backupStores) secrets() []string {
	var res []string
	for _, one := range s {
		if one.login != nil {
			res = append(res, one.login.SecretKey, one.login.SessionToken)
		}
	}
	return res
}

// syncBackupStores writes the logins and the CAs into the TLS directory of a server. It reports
// whether the agent needs a restart for them. The agent reads its login when it first needs it,
// which can be long after its start. So the logins that the plan no longer has stay beside the new
// ones until endBackupStores. A file that somebody else wrote is kept under another name, and say
// tells it.
func syncBackupStores(conn connector.Connector, paths *storage.ResolvedPaths, stores backupStores, say func(string)) (bool, error) {
	changed := false
	if profiles := stores.profiles(); len(profiles) > 0 {
		path := joinPath(paths, paths.TLSDir, backupCredentialsFile)
		before, err := conn.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("reading %s: %w", path, err)
		}
		file := backupstore.CredentialsFile(slices.Concat(profiles, formerProfiles(before, profiles)))
		if err := keepUsersFile(conn, paths, path, before, file, true, say); err != nil {
			return false, err
		}
		if _, err := connector.SyncFile(conn, path, file, 0o600); err != nil {
			return false, err
		}
		changed = !hasProfiles(before, profiles)
	}
	for _, s := range stores {
		if s.ca == nil {
			continue
		}
		path := joinPath(paths, paths.TLSDir, backupCAFileName(s.name))
		before, err := conn.ReadFile(path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("reading %s: %w", path, err)
		}
		if err := keepUsersFile(conn, paths, path, before, s.ca, false, say); err != nil {
			return false, err
		}
		c, err := connector.SyncFile(conn, path, s.ca, 0o644)
		if err != nil {
			return false, err
		}
		changed = changed || c && !onlyMarkLacks(before, s.ca)
	}
	return changed, nil
}

// onlyMarkLacks says whether a file is that of the deployer but for the first line, which has the mark.
func onlyMarkLacks(file, own []byte) bool {
	_, rest, _ := bytes.Cut(own, []byte("\n"))
	return bytes.Equal(bytes.TrimSpace(file), bytes.TrimSpace(rest))
}

// keepUsersFile keeps the file at a path that the deployer is about to write, when somebody else wrote
// it. before is its content, nil without one, and own the new one. An apply that stopped behind the
// copy left one that is used again.
func keepUsersFile(conn connector.Connector, paths *storage.ResolvedPaths, path string, before, own []byte, secret bool, say func(string)) error {
	first, _, _ := bytes.Cut(before, []byte("\n"))
	if before == nil || bytes.Contains(first, []byte(backupstore.WrittenMark)) || onlyMarkLacks(before, own) {
		return nil
	}
	aside := path + ".before-deployer"
	for n := 1; ; n++ {
		there, err := conn.FileExists(aside)
		if err != nil {
			return fmt.Errorf("looking for a name for the present %s: %w", path, err)
		}
		if !there {
			break
		}
		if text, err := conn.ReadFile(aside); err == nil && bytes.Equal(text, before) {
			break
		}
		aside = fmt.Sprintf("%s.before-deployer.%d", path, n)
	}
	what := "a file that norca-deployer did not write goes from " + path + " to " + aside
	cmd := putAsideLinux(path, aside, secret)
	if strings.EqualFold(paths.Platform, "windows") {
		cmd = putAsideWindows(path, aside)
	}
	if _, err := connector.Change(conn, what, cmd); err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	say(what)
	return nil
}

// putAsideLinux copies a file with its owner. The file stays in its place until the new one replaces
// it, because the agent can read it at any time. One at to is left as it is.
func putAsideLinux(from, to string, secret bool) string {
	from, to = connector.ShellQuote(from), connector.ShellQuote(to)
	cmd := "{ [ -e " + to + " ] || cp -p " + from + " " + to + "; }"
	if secret {
		cmd += " && chmod 600 " + to
	}
	return cmd
}

// putAsideWindows moves the file, as only that keeps its owner and its rights, and copies it back.
func putAsideWindows(from, to string) string {
	from, to = connector.PSQuote(from), connector.PSQuote(to)
	return "$ErrorActionPreference='Stop'; if (-not [IO.File]::Exists(" + to + ")) { [IO.File]::Move(" + from + ", " + to + "); [IO.File]::Copy(" + to + ", " + from + ") }"
}

// hasProfiles says whether a credentials file has the logins of all profiles.
func hasProfiles(file []byte, profiles []backupstore.Profile) bool {
	return !slices.ContainsFunc(profiles, func(p backupstore.Profile) bool {
		login, err := backupstore.ReadProfile(file, p.Name)
		return err != nil || login != p.Login
	})
}

// formerProfiles are the profiles of a credentials file under other names than those of the plan.
// One without a login that can be read is of no use to the agent either.
func formerProfiles(file []byte, profiles []backupstore.Profile) []backupstore.Profile {
	var res []backupstore.Profile
	for _, name := range backupstore.ProfileNames(file) {
		if slices.ContainsFunc(profiles, func(p backupstore.Profile) bool { return p.Name == name }) {
			continue
		}
		if login, err := backupstore.ReadProfile(file, name); err == nil {
			res = append(res, backupstore.Profile{Name: name, Login: login})
		}
	}
	return res
}

// endBackupStores takes the logins and the CAs from a node that the plan no longer has for it. It
// runs once no agent uses them. A file goes only when the deployer wrote it, which its first line
// says, and when conf, the norca.hcl of the node, does not name it: an extra can name any file. gone
// says what was removed. Nothing of this needs a restart.
func endBackupStores(conn connector.Connector, paths *storage.ResolvedPaths, stores backupStores, conf string) (gone []string, err error) {
	keep := map[string]bool{}
	if profiles := stores.profiles(); len(profiles) > 0 {
		path := joinPath(paths, paths.TLSDir, backupCredentialsFile)
		keep[backupCredentialsFile] = true
		changed, err := connector.SyncFile(conn, path, backupstore.CredentialsFile(profiles), 0o600)
		if err != nil {
			return nil, err
		}
		if changed {
			gone = append(gone, "the logins of former backup destinations in "+path)
		}
	}
	for _, s := range stores {
		if s.ca != nil {
			keep[backupCAFileName(s.name)] = true
		}
	}
	names, err := writtenBackupFiles(conn, paths)
	if err != nil {
		return gone, err
	}
	for _, name := range names {
		if keep[name] || namesFile(conf, name) {
			continue
		}
		if err := removeTLSFile(conn, paths, name); err != nil {
			return gone, err
		}
		gone = append(gone, joinPath(paths, paths.TLSDir, name))
	}
	return gone, nil
}

// namesFile says whether a configuration has a path to a file with a name. Windows does not tell
// large from small letters.
func namesFile(conf, name string) bool {
	conf, name = strings.ToLower(conf), strings.ToLower(name)
	return strings.Contains(conf, "/"+name) || strings.Contains(conf, `\`+name)
}

// writtenBackupFiles are the names of the files for the backup stores on a node that the deployer
// wrote.
func writtenBackupFiles(conn connector.Connector, paths *storage.ResolvedPaths) ([]string, error) {
	question, separator := linuxBackupFiles(paths)+`printf '%s\n' "$f"; done; true`, "/"
	if strings.EqualFold(paths.Platform, "windows") {
		question, separator = windowsBackupFiles(paths)+" | ForEach-Object { $_.FullName }; exit 0", `\`
	}
	out, err := connector.Query(conn, question)
	if err != nil {
		return nil, fmt.Errorf("looking for the files of former backup stores: %w", connector.WithoutOutput(err))
	}
	var res []string
	for line := range strings.Lines(out) {
		file := strings.TrimSpace(line)
		name := file[strings.LastIndex(file, separator)+1:]
		if ok, _ := path.Match(backupCAFiles, name); ok || name == backupCredentialsFile {
			res = append(res, name)
		}
	}
	return res, nil
}

// linuxBackupFiles begins a loop of the shell over the files for the backup stores that the deployer
// wrote. The caller ends it.
func linuxBackupFiles(paths *storage.ResolvedPaths) string {
	dir := connector.ShellQuote(paths.TLSDir)
	return "for f in " + dir + "/" + backupCredentialsFile + " " + dir + "/" + backupCAFiles + "; do " +
		`{ [ -f "$f" ] && [ ! -L "$f" ] && head -n 1 "$f" | grep -qF '` + backupstore.WrittenMark + `'; } || continue; `
}

// windowsBackupFiles gives these files in PowerShell.
func windowsBackupFiles(paths *storage.ResolvedPaths) string {
	return "Get-ChildItem -File -LiteralPath " + connector.PSQuote(paths.TLSDir) + " -Filter 'backup-*' -ErrorAction SilentlyContinue | " +
		"Where-Object { ($_.Name -eq '" + backupCredentialsFile + "' -or $_.Name -like '" + backupCAFiles + "') -and " +
		"\"$(Get-Content -LiteralPath $_.FullName -TotalCount 1)\".Contains('" + backupstore.WrittenMark + "') }"
}
