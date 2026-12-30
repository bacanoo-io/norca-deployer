// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

// Package state keeps the local state of the deployer next to the
// configuration file (.norca-deployer/): the gossip key, the ACL management
// token, the SSH known_hosts file and the download cache. Secrets are stored
// encrypted with the master key when one is available.
package state

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// ErrReadOnly is the error of a write to a store that is open for reading.
var ErrReadOnly = errors.New("the state directory is open for reading only")

// Store is the state directory of one deployment plan.
type Store struct {
	Dir   string
	vault *crypto.Vault
	// readOnly is set by OpenReadOnly: every write is ErrReadOnly, no value is
	// made, and ReadSecret leaves a plain secret as it is.
	readOnly bool
	// Out receives what the store says; nil is the standard output.
	Out io.Writer

	mu sync.Mutex
	// userFiles are the digests of the files of the user that the store read, by their path.
	userFiles map[string][sha256.Size]byte
}

func (s *Store) out() io.Writer {
	if s.Out == nil {
		return os.Stdout
	}
	return s.Out
}

// New returns the store of a plan. Its directory is made by the first write.
func New(plan *config.DeploymentPlan, vault *crypto.Vault) *Store {
	return At(filepath.Join(plan.BaseDir(), config.StateDirName), vault)
}

// At returns the store of a directory, for a plan that is not written yet.
func At(dir string, vault *crypto.Vault) *Store { return &Store{Dir: dir, vault: vault} }

// Open returns the store of a plan and creates its directory.
func Open(plan *config.DeploymentPlan, vault *crypto.Vault) (*Store, error) {
	s := New(plan, vault)
	if err := os.MkdirAll(s.Dir, 0700); err != nil {
		return nil, fmt.Errorf("failed to create state directory %s: %w", s.Dir, err)
	}
	return s, nil
}

// OpenReadOnly returns the store of a plan for a command that changes nothing:
// a write is ErrReadOnly.
func OpenReadOnly(plan *config.DeploymentPlan, vault *crypto.Vault) *Store {
	s := New(plan, vault)
	s.readOnly = true
	return s
}

// mayMake is the error of a value that no apply made yet, in a store that is
// open for reading: nothing is made then, not even to be thrown away.
func (s *Store) mayMake(what string) error {
	if s.readOnly {
		return fmt.Errorf("%s is not made yet: %w", what, ErrReadOnly)
	}
	return nil
}

// HasMasterKey says whether the store can encrypt a secret.
func (s *Store) HasMasterKey() bool { return s.vault != nil }

// ReadOnly is the same directory open for reading, as OpenReadOnly opens it.
func (s *Store) ReadOnly() *Store {
	return &Store{Dir: s.Dir, vault: s.vault, readOnly: true, Out: s.Out}
}

// Path returns a path inside the state directory.
func (s *Store) Path(name string) string { return filepath.Join(s.Dir, name) }

// CacheDir is the download cache.
func (s *Store) CacheDir() string { return s.Path("cache") }

// KnownHostsPath is the known_hosts file of the tofu host key checking.
func (s *Store) KnownHostsPath() string { return s.Path("known_hosts") }

// ReadSecret reads a secret file of the deployer; encrypted content is
// decrypted. A file in plain text, stored before there was a master key, is
// encrypted in place when the store has a master key and may write (it is not
// one of OpenReadOnly), so that a master key made later protects every secret
// and not only the ones written after it.
func (s *Store) ReadSecret(path string) (string, bool, error) {
	val, encrypted, ok, err := s.readSecret(path, ReadFile)
	if err != nil || !ok || encrypted || s.vault == nil || s.readOnly {
		return val, ok, err
	}
	if _, err := s.WriteSecret(path, val); err != nil {
		return "", false, fmt.Errorf("failed to encrypt %s with the master key: %w", path, err)
	}
	fmt.Fprintf(s.out(), "    %s encrypted with the master key\n", path)
	return val, true, nil
}

// ErrNoMasterKey says that a secret is encrypted and nobody gave the master key.
var ErrNoMasterKey = errors.New("no master key is available")

// ReadUserSecret reads a secret file that belongs to the user, such as one
// named in the plan; encrypted content is decrypted, and the file is never
// rewritten. The line breaks at the ends go, those inside the encrypted
// content too: a token with one is not the token.
func (s *Store) ReadUserSecret(path string) (string, bool, error) {
	val, _, ok, err := s.readSecret(path, s.ReadUserFile)
	return strings.TrimSpace(val), ok, err
}

// ReadUserFile reads a file that belongs to the user as it is. Like ReadUserSecret it notes
// what the file had, for ChangedUserFiles.
func (s *Store) ReadUserFile(path string) ([]byte, error) {
	data, err := ReadFile(path)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.userFiles == nil {
		s.userFiles = map[string][sha256.Size]byte{}
	}
	if _, ok := s.userFiles[path]; !ok { // what was read first is in use too
		s.userFiles[path] = sha256.Sum256(data)
	}
	return data, nil
}

// ChangedUserFiles are the files of the user that this store read and that are others now,
// or cannot be read any more.
func (s *Store) ChangedUserFiles() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var changed []string
	for path, old := range s.userFiles {
		if data, err := ReadFile(path); err != nil || sha256.Sum256(data) != old {
			changed = append(changed, path)
		}
	}
	slices.Sort(changed)
	return changed
}

// readSecret reads a secret file and decrypts encrypted content; encrypted
// reports whether the file was encrypted, ok whether it exists.
func (s *Store) readSecret(path string, read func(string) ([]byte, error)) (val string, encrypted, ok bool, err error) {
	data, err := read(path)
	if os.IsNotExist(err) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, err
	}
	val = strings.TrimSpace(string(data))
	if !strings.HasPrefix(val, crypto.EncryptedPrefix) {
		return val, false, true, nil
	}
	if s.vault == nil {
		return "", true, false, fmt.Errorf("%s is encrypted but %w", path, ErrNoMasterKey)
	}
	val, err = s.vault.Decrypt(val)
	if err != nil {
		return "", true, false, fmt.Errorf("%s: %w", path, err)
	}
	return val, true, true, nil
}

// WriteSecret writes a secret file (0600), encrypted when a master key is
// available. It reports whether the value is stored in plain text. The file
// is replaced as a whole (writeFileAtomic): a failed write keeps the old
// content.
func (s *Store) WriteSecret(path, val string) (plain bool, err error) {
	if s.readOnly {
		return false, fmt.Errorf("%s: %w", path, ErrReadOnly)
	}
	out := val
	if s.vault != nil {
		if out, err = s.vault.Encrypt(val); err != nil {
			return false, err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return false, err
	}
	if err := writeFileAtomic(path, []byte(out+"\n")); err != nil {
		return false, err
	}
	return s.vault == nil, nil
}

// writeFileAtomic writes data to a new private file (0600) next to path,
// flushes it to the disk and renames it over path. A full disk or a killed
// run leaves the old file as it was (and at most a temporary file), never an
// empty or a half-written one: the management token and the generated
// secrets exist only here.
func writeFileAtomic(path string, data []byte) (err error) {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	// CreateTemp makes the file 0600; the chmod keeps that true whatever
	// the platform defaults are.
	if err = f.Chmod(0o600); err != nil {
		_ = f.Close()
		return err
	}
	if _, err = f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return MoveFile(tmp, path)
}

// GossipKeyPath is the file of the gossip key that the deployer made.
func (s *Store) GossipKeyPath() string { return s.Path("gossip.key") }

// MakesGossipKey says whether GossipKey would make a key: the plan leaves it to the deployer,
// which has none. A key that cannot be read is no reason to make one, and GossipKey says why.
func (s *Store) MakesGossipKey(configured string) bool {
	if configured != config.GossipAutoGenerate {
		return false
	}
	_, _, ok, err := s.readSecret(s.GossipKeyPath(), os.ReadFile)
	return !ok && err == nil
}

// GossipKey resolves the gossip encryption key of the plan: empty means no
// encryption, AUTO_GENERATE creates a 32-byte key once and keeps it in the
// store, anything else is the key itself (possibly an !enc:v1 secret).
func (s *Store) GossipKey(configured string) (string, error) {
	switch {
	case configured == "":
		return "", nil
	case configured == config.GossipAutoGenerate:
		path := s.GossipKeyPath()
		if key, ok, err := s.ReadSecret(path); err != nil || ok {
			return key, err
		}
		if err := s.mayMake("the gossip key"); err != nil {
			return "", err
		}
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			return "", err
		}
		key := base64.StdEncoding.EncodeToString(raw)
		plain, err := s.WriteSecret(path, key)
		if err != nil {
			return "", fmt.Errorf("failed to save the gossip key: %w", err)
		}
		if plain {
			fmt.Fprintf(s.out(), "    [WARN] Gossip key stored unencrypted in %s (create a master key to encrypt it)\n", path)
		}
		return key, nil
	case strings.HasPrefix(configured, crypto.EncryptedPrefix):
		if s.vault == nil {
			return "", fmt.Errorf("security.gossip_encryption_key is encrypted but no master key is available")
		}
		return s.vault.Decrypt(configured)
	default:
		return configured, nil
	}
}
