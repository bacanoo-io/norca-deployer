// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// knownHostsMu serializes writes to the tofu known_hosts file, which the
// per-node goroutines share.
var knownHostsMu sync.Mutex

// HostKeyCallback builds the host key check of a connection.
//
//   - off: accept any key.
//   - strict: the key must be in knownHostsFile or tofuFile.
//   - tofu: like strict, but an unknown host is trusted on first use and
//     recorded in tofuFile; a changed key is always rejected.
func HostKeyCallback(mode, knownHostsFile, tofuFile string) (ssh.HostKeyCallback, error) {
	if mode == "off" {
		return ssh.InsecureIgnoreHostKey(), nil //nolint:gosec // G106: host_key_checking: off is the user's explicit choice
	}

	var files []string
	for _, f := range []string{knownHostsFile, tofuFile} {
		if f == "" {
			continue
		}
		if _, err := os.Stat(f); err == nil {
			files = append(files, f)
		}
	}

	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		knownHostsMu.Lock()
		defer knownHostsMu.Unlock()

		probe, isProbe := key.(algorithmProbe)

		// Re-read on every check: another goroutine may have recorded a key.
		existing := files
		if tofuFile != "" {
			if _, err := os.Stat(tofuFile); err == nil && !contains(existing, tofuFile) {
				existing = append(existing, tofuFile)
			}
		}
		if len(existing) > 0 {
			cb, err := knownhosts.New(existing...)
			if err != nil {
				return fmt.Errorf("failed to read known_hosts: %w", err)
			}
			if isProbe {
				return knownKeys(cb(hostname, remote, probe.PublicKey))
			}
			err = cb(hostname, remote, key)
			if cert, ok := key.(*ssh.Certificate); ok && err != nil && !isRevoked(err) {
				// A certificate no known authority vouches for: its key
				// counts as a plain host key, and with tofu is recorded as
				// one (a recorded certificate would never match again).
				key = cert.Key
				err = cb(hostname, remote, key)
			}
			if err == nil {
				return nil
			}
			if isRevoked(err) {
				return fmt.Errorf("host key of %s is revoked (%s): %w", hostname, ssh.FingerprintSHA256(key), err)
			}
			var keyErr *knownhosts.KeyError
			if !errors.As(err, &keyErr) {
				return fmt.Errorf("host key of %s refused (%s): %w", hostname, ssh.FingerprintSHA256(key), err)
			}
			if len(keyErr.Want) > 0 {
				// A different key is recorded for this host.
				return fmt.Errorf("host key of %s changed (%s): %w", hostname, ssh.FingerprintSHA256(key), err)
			}
		}
		if isProbe {
			// An unknown host: any key type (tofu records the one shown).
			return nil
		}

		if mode != "tofu" || tofuFile == "" {
			return fmt.Errorf("unknown host key for %s (%s); add it to known_hosts or use host_key_checking: tofu",
				hostname, ssh.FingerprintSHA256(key))
		}

		if err := os.MkdirAll(filepath.Dir(tofuFile), 0700); err != nil {
			return err
		}
		f, err := os.OpenFile(tofuFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
		if err != nil {
			return err
		}
		defer f.Close()
		line := knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key)
		if _, err := fmt.Fprintln(f, line); err != nil {
			return err
		}
		// On standard error: standard output may be the JSON of --format json.
		fmt.Fprintf(os.Stderr, "    [TOFU] Trusting host key of %s: %s\n", hostname, ssh.FingerprintSHA256(key))
		return nil
	}, nil
}

// algorithmProbe is the key hostKeyAlgorithms passes to a check of
// HostKeyCallback: instead of checking it (and, with tofu, recording it),
// the check answers with the keys known_hosts has for the host.
type algorithmProbe struct{ ssh.PublicKey }

// isRevoked tells whether a check failed on a revoked key.
func isRevoked(err error) bool {
	_, ok := errors.AsType[*knownhosts.RevokedError](err)
	return ok
}

// knownKeysError is the answer to an algorithmProbe.
type knownKeysError struct{ keys []knownhosts.KnownKey }

func (e *knownKeysError) Error() string { return fmt.Sprintf("%d known host keys", len(e.keys)) }

// knownKeys turns the answer of knownhosts for a key nobody has into the
// keys known for the host: knownhosts lists all of them, of every type.
func knownKeys(err error) error {
	var keyErr *knownhosts.KeyError
	if !errors.As(err, &keyErr) || len(keyErr.Want) == 0 {
		return nil
	}
	known := &knownKeysError{}
	known.keys = append(known.keys, keyErr.Want...)
	return known
}

// certAlgorithms are the host certificate algorithms a connection asks for
// when an authority is known for the host: an authority of any key type
// may sign a host key of any type.
var certAlgorithms = []string{
	ssh.CertAlgoED25519v01, ssh.CertAlgoECDSA256v01, ssh.CertAlgoECDSA384v01, ssh.CertAlgoECDSA521v01,
	ssh.CertAlgoRSASHA512v01, ssh.CertAlgoRSASHA256v01,
}

// isAuthority tells whether a known key is on a @cert-authority line:
// knownhosts lists the keys of those lines with the host keys, without the
// marker, so the line is read again.
func isAuthority(k knownhosts.KnownKey) bool {
	data, err := os.ReadFile(k.Filename)
	if err != nil {
		return false
	}
	for i, line := range strings.Split(string(data), "\n") {
		if i+1 == k.Line {
			return strings.HasPrefix(strings.TrimSpace(line), "@cert-authority")
		}
	}
	return false
}

// hostKeyAlgorithms returns the host key algorithms of the keys known for a
// host, for ssh.ClientConfig.HostKeyAlgorithms: without them the client
// asks for its preferred type (ECDSA before Ed25519), and a node whose
// known_hosts line has another type of key is refused as "changed". nil
// (any algorithm) for an unknown host, or a check not made by
// HostKeyCallback.
func hostKeyAlgorithms(check ssh.HostKeyCallback, hostname string, remote net.Addr) []string {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil
	}
	var known *knownKeysError
	if !errors.As(check(hostname, remote, algorithmProbe{key}), &known) {
		return nil
	}
	var algos []string
	authority := false
	for _, known := range known.keys {
		if isAuthority(known) {
			authority = true
			continue
		}
		k := known.Key
		types := []string{k.Type()}
		if k.Type() == ssh.KeyAlgoRSA {
			// An RSA key signs with SHA-2 too.
			types = []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
		}
		for _, a := range types {
			if !slices.Contains(algos, a) {
				algos = append(algos, a)
			}
		}
	}
	if authority {
		// A host certificate first: the authority checks it.
		algos = append(slices.Clone(certAlgorithms), algos...)
	}
	return algos
}

func contains(list []string, s string) bool {
	return slices.Contains(list, s)
}
