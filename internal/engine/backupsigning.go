// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	"github.com/bacanoo-io/norca/rigger/sign"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// backupSigningKeyFile is the private key of backup.signing in the TLS
// directory of the servers.
const backupSigningKeyFile = "backup-signing-key.pem"

// backupSigning are the keys of backup.signing.
type backupSigning struct {
	key         []byte   // the private key, nil without one
	trustedKeys []string // one PEM block each
}

// resolveBackupSigning reads the keys of backup.signing on the deployer
// machine, once for every server, the private key decrypted when the master
// key encrypted it. An agent does not start with a key that it cannot read,
// so such a key is an error before any node is changed. No error has a part
// of a key.
func resolveBackupSigning(plan *config.DeploymentPlan, store *state.Store) (backupSigning, error) {
	var res backupSigning
	if plan.Backup == nil || !plan.Backup.Enabled || plan.Backup.Signing == nil {
		return res, nil
	}
	s := plan.Backup.Signing
	if s.KeyFile != "" {
		path := plan.ResolveLocalPath(s.KeyFile)
		key, ok, err := store.ReadUserSecret(path)
		if err != nil {
			return res, fmt.Errorf("backup.signing.key_file: %w", err)
		}
		if !ok {
			return res, fmt.Errorf("backup.signing.key_file: %s not found", path)
		}
		if err := checkBackupSigningKey([]byte(key)); err != nil {
			return res, fmt.Errorf("backup.signing.key_file: %s: %w", path, err)
		}
		res.key = []byte(key + "\n")
	}
	for _, f := range s.TrustedKeys {
		keys, err := readPublicKeys(store, plan.ResolveLocalPath(f))
		if err != nil {
			return res, fmt.Errorf("backup.signing.trusted_keys: %w", err)
		}
		res.trustedKeys = append(res.trustedKeys, keys...)
	}
	return res, nil
}

// checkBackupSigningKey refuses a private key that the agent would not read.
// The password of a protected key would have to lie on every server next to
// the key, readable for the same users, so it is no protection there and is
// not taken: the master key protects the file of the plan.
func checkBackupSigningKey(text []byte) error {
	errKind := errors.New(`it has no private key that Norca reads: one of "norca rigger key generate" without a password, ` +
		"or one in the PKCS#8 or SEC 1 format, in PEM")
	block, _ := pem.Decode(text)
	if block == nil {
		return errKind
	}
	var key any
	var err error
	switch block.Type {
	case "PRIVATE KEY":
		key, err = x509.ParsePKCS8PrivateKey(block.Bytes)
	case "EC PRIVATE KEY":
		key, err = x509.ParseECPrivateKey(block.Bytes)
	default:
		key, err = sign.ParsePrivateKey(text, nil)
	}
	if errors.Is(err, sign.ErrPassword) {
		return errors.New("the key is protected with a password, which the servers would need next to it; " +
			"give a key without a password, and encrypt its file with the master key (norca-deployer secret encrypt --file)")
	}
	signer, ok := key.(crypto.Signer)
	if err != nil || !ok {
		return errKind
	}
	return checkPublicKey(signer.Public())
}

// checkPublicKey refuses the RSA keys that Norca refuses as too small.
func checkPublicKey(pub any) error {
	if k, ok := pub.(*rsa.PublicKey); ok && k.N.BitLen() < 2048 {
		return errors.New("an RSA key must have at least 2048 bits")
	}
	return nil
}

// readPublicKeys reads a PEM file that must hold public keys only, at least
// one, and returns each as a PEM block. Its content goes into norca.hcl, so a
// private key must not come through.
func readPublicKeys(store *state.Store, path string) ([]string, error) {
	rest, err := store.ReadUserFile(path)
	if err != nil {
		return nil, err
	}
	var res []string
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "PUBLIC KEY" {
			return nil, fmt.Errorf("%s holds a %s block; only public keys belong there", path, block.Type)
		}
		pub, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if err := checkPublicKey(pub); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		res = append(res, string(pem.EncodeToMemory(&pem.Block{Type: block.Type, Bytes: block.Bytes})))
	}
	if len(res) == 0 {
		return nil, fmt.Errorf("%s holds no public key in PEM", path)
	}
	return res, nil
}

// syncBackupSigningKey writes the private key into the TLS directory of a
// server. It reports whether the key was written: the agent reads it when it
// starts.
func syncBackupSigningKey(conn connector.Connector, paths *storage.ResolvedPaths, s backupSigning) (bool, error) {
	if s.key == nil {
		return false, nil
	}
	return connector.SyncFile(conn, joinPath(paths, paths.TLSDir, backupSigningKeyFile), s.key, 0o600)
}

// removeBackupSigningKey removes the private key that the plan no longer has
// from a server. It runs after norca.hcl is written: an agent that restarts
// in between still finds the key that its configuration names.
func removeBackupSigningKey(conn connector.Connector, paths *storage.ResolvedPaths, s backupSigning) error {
	if s.key != nil {
		return nil
	}
	return removeTLSFile(conn, paths, backupSigningKeyFile)
}

// removeTLSFile removes a file of the TLS directory of a node, if it is there.
func removeTLSFile(conn connector.Connector, paths *storage.ResolvedPaths, name string) error {
	path := joinPath(paths, paths.TLSDir, name)
	if p, ok := conn.(*connector.PreviewConn); ok {
		return p.RemoveFile(path)
	}
	cmd := "rm -f " + connector.ShellQuote(path)
	if strings.EqualFold(paths.Platform, "windows") {
		cmd = "Remove-Item -Force -ErrorAction SilentlyContinue -LiteralPath " + connector.PSQuote(path)
	}
	if _, err := connector.Change(conn, path+" is removed", cmd); err != nil {
		return fmt.Errorf("removing %s: %w", path, err)
	}
	return nil
}

// writeBackupSigning writes the signing block of the backup block.
func writeBackupSigning(sb *strings.Builder, s *config.BackupSigningConfig, paths *storage.ResolvedPaths, trustedKeys []string) {
	if s == nil {
		return
	}
	var a attrs
	if s.KeyFile != "" {
		a.str("key_file", joinPath(paths, paths.TLSDir, backupSigningKeyFile))
	}
	a.list("trusted_keys", trustedKeys)
	if len(a) == 0 {
		return
	}
	sb.WriteString("\n    signing {\n")
	a.write(sb, "      ")
	sb.WriteString("    }\n")
}
