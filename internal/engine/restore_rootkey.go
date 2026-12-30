// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"net/http"
	"slices"
)

const (
	rootKeysPath  = "/v1/operator/keyring/keys"
	rotateKeyPath = "/v1/operator/keyring/rotate"
)

// underRootKeys is what the servers encrypt with a root key. The secret store has a key of its own.
const underRootKeys = "the Variables, the values of the Consul KV, and the private keys of the CAs that the servers keep"

// lacksKeys says whether a root key of the state is lost.
func (b *backupFacts) lacksKeys() bool { return !b.HasKeyring || len(b.MissingKeys) > 0 }

// lost says whether the backup does not have a root key.
func (b *backupFacts) lost(id string) bool {
	return !b.HasKeyring || slices.ContainsFunc(b.MissingKeys, func(k struct{ KeyID, NeededFor string }) bool { return k.KeyID == id })
}

// newRootKey makes a new root key when the active one is lost. The servers know from the restored
// state which key is the active one, so they make none themselves, and they refuse each write that
// needs it. A key that is younger than the backup is one of the restored server, so a run after
// this one makes no other.
func (s *restoreRun) newRootKey() error {
	if !s.backup.lacksKeys() {
		return nil
	}
	var keys []struct {
		KeyID, State string
		CreateIndex  uint64
	}
	if _, err := s.get(rootKeysPath, false, &keys); err != nil {
		return fmt.Errorf("the root keys of the first server: %w", err)
	}
	for _, k := range keys {
		if k.State == "active" && (k.CreateIndex > s.st.BackupIndex || !s.backup.lost(k.KeyID)) {
			return nil
		}
	}
	status, out, err := s.first.cli(s.r, s.token).api(writes, http.MethodPut, rotateKeyPath, nil)
	if err != nil || status != http.StatusOK {
		return fmt.Errorf("the backup lacks the active root key, so no server can write a Variable, and the first server made no new key: %w", apiError(rotateKeyPath, status, out, err))
	}
	s.r.printf("    [OK] The backup lacks the active root key. The servers have a new one\n")
	return nil
}

// reportLostKeys says what nobody can read any more.
func (s *restoreRun) reportLostKeys() {
	if !s.backup.HasKeyring {
		s.r.printf("    [WARN] The backup had no keyring, so nobody can read these: %s. Write them again. The secrets of the secret store can be read\n", underRootKeys)
	}
	for _, k := range s.backup.MissingKeys {
		s.r.printf("    [WARN] The backup lacked the key %s, so nobody can read %s. Write it again\n", printable(k.KeyID, ""), printable(k.NeededFor, ""))
	}
}
