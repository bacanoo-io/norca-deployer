// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// prove looks at what the exit status of the norca program does not say: it is 0 too when the
// store of the secrets stays closed.
func (s *restoreRun) prove(context.Context) error {
	r := s.r
	if s.token != "" {
		if err := s.proveToken(); err != nil {
			return err
		}
	}
	if err := s.openStore(); err != nil {
		return err
	}
	if err := s.readOneSecret(); err != nil {
		return err
	}
	r.printf("    [OK] The first server has the state of the backup\n")
	return nil
}

func (s *restoreRun) proveToken() error {
	known, err := s.askToken()
	switch {
	case err != nil:
		return err
	case known == nil:
		return fmt.Errorf("the backup does not know the management token of %s, so nobody can go on with it. "+
			"Give the management token of the cluster from the time of the backup with --token-file", s.st.TokenSource)
	case known.AccessorID == s.st.Accessor:
		return fmt.Errorf("the first server still has its empty state, though the norca program restored the backup. A next run does not restore it again. %s", s.giveUp())
	case known.Type != "management":
		return fmt.Errorf("the token is one of the type %s in the backup, and the restore needs a management token. Give it with --token-file", printable(known.Type, ""))
	}
	if s.o.TokenFile != "" {
		return s.keepToken()
	}
	return nil
}

// openStore waits until the store of the secrets is open. The first server opens it a moment after
// it became the leader. A server without this store has nothing to open.
func (s *restoreRun) openStore() error {
	r := s.r
	var last serverSeal
	why := s.r.waitFor("the open store of the secrets", func() (bool, string) {
		seal, _, err := s.askSeal()
		if err != nil {
			return false, err.Error()
		}
		last = seal
		switch {
		case !seal.SecretCoreInitialized:
			return true, ""
		case seal.SecretCoreRecovery:
			// The key of the backup would have opened it already.
			return !s.backup.HasKeyring, "it has no key that opens it"
		case seal.SecretCoreActive && !seal.SecretCoreSealed:
			return true, ""
		}
		return false, "it is closed"
	})
	if last.SecretCoreRecovery {
		return fmt.Errorf("the store of the secrets is closed, as the backup has no key for it. The holders of the unseal shares of the old cluster open it at the API of %s, port %d: "+
			"norca operator unseal -recover. Then run the restore again", config.NodeKey(s.first.node), r.plan.Network.Ports.HTTP)
	}
	return why
}

// readOneSecret reads the value of a secret of the backup, and shows it to nobody. A cluster
// without secrets is fine.
func (s *restoreRun) readOneSecret() error {
	r := s.r
	var list []struct {
		Namespace, Path    string
		CurrentVersion     uint64
		Deleted, Destroyed bool
		ExpiresAt          *time.Time
	}
	if _, err := s.get("/v1/secrets?namespace=*", false, &list); err != nil {
		return fmt.Errorf("the list of the secrets: %w", err)
	}
	for _, e := range list {
		if e.CurrentVersion == 0 || e.Deleted || e.Destroyed || e.ExpiresAt != nil && e.ExpiresAt.Before(time.Now()) {
			continue
		}
		var value struct{ Items map[string]string }
		path := "/v1/secret/" + (&url.URL{Path: e.Path}).EscapedPath() + "?" + url.Values{"namespace": {e.Namespace}}.Encode()
		gone := false
		// The store can need a moment more than its seal says.
		err := r.waitFor("the value of a secret", func() (bool, string) {
			status, err := s.get(path, true, &value)
			if gone = status == http.StatusNotFound; gone || err == nil { // it can expire between the two questions
				return true, ""
			}
			return false, err.Error()
		})
		if gone {
			continue
		}
		if err != nil {
			return fmt.Errorf("the secret %s of the namespace %s cannot be read: %w", printable(e.Path, ""), printable(e.Namespace, ""), err)
		}
		r.printf("    [OK] The secrets can be read, tried with %s of the namespace %s\n", printable(e.Path, ""), printable(e.Namespace, ""))
		return nil
	}
	r.printf("    The backup has no secret to read\n")
	return nil
}
