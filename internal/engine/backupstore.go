// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"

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

// credentials is the content of backupCredentialsFile, nil without a login.
func (s backupStores) credentials() []byte {
	var profiles []backupstore.Profile
	for _, one := range s {
		if one.login != nil {
			profiles = append(profiles, backupstore.Profile{Name: one.name, Login: *one.login})
		}
	}
	if profiles == nil {
		return nil
	}
	return backupstore.CredentialsFile(profiles)
}

// values are the secrets of the logins.
func (s backupStores) values() []string {
	var res []string
	for _, one := range s {
		if one.login != nil {
			res = append(res, one.login.Values()...)
		}
	}
	return res
}

// syncBackupStores writes the logins and the CAs into the TLS directory of a server. It reports
// whether it wrote one: the agent reads them when it starts.
func syncBackupStores(conn connector.Connector, paths *storage.ResolvedPaths, stores backupStores) (bool, error) {
	changed := false
	if file := stores.credentials(); file != nil {
		c, err := connector.SyncFile(conn, joinPath(paths, paths.TLSDir, backupCredentialsFile), file, 0o600)
		if err != nil {
			return false, err
		}
		changed = c
	}
	for _, s := range stores {
		if s.ca == nil {
			continue
		}
		c, err := connector.SyncFile(conn, joinPath(paths, paths.TLSDir, backupCAFileName(s.name)), s.ca, 0o644)
		if err != nil {
			return false, err
		}
		changed = changed || c
	}
	return changed, nil
}

// removeBackupStores removes the files that the plan no longer has from a server.
func removeBackupStores(conn connector.Connector, paths *storage.ResolvedPaths, stores backupStores) error {
	if stores.credentials() == nil {
		if err := removeTLSFile(conn, paths, backupCredentialsFile); err != nil {
			return err
		}
	}
	var keep []string
	for _, s := range stores {
		if s.ca != nil {
			keep = append(keep, backupCAFileName(s.name))
		}
	}
	return removeOtherTLSFiles(conn, paths, backupCAFiles, "the CAs of former backup stores", keep)
}
