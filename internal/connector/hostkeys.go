// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package connector

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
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
	return hostKeyCheck(mode, knownHostsFile, tofuFile, false)
}

// ForwardedHostKeyCallback is HostKeyCallback for a node behind a port that a
// bastion forwards. A mistyped port leads to another machine, which tofu
// would trust under the address of the node. So a key that a file already has
// for another address is refused, also with tofu, and the error names that
// address. The same host on another port counts as the same machine. off
// accepts any key here too.
func ForwardedHostKeyCallback(mode, knownHostsFile, tofuFile string) (ssh.HostKeyCallback, error) {
	return hostKeyCheck(mode, knownHostsFile, tofuFile, true)
}

func hostKeyCheck(mode, knownHostsFile, tofuFile string, forwarded bool) (ssh.HostKeyCallback, error) {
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
				known := knownKeys(cb(hostname, remote, probe.PublicKey))
				if known == nil && forwarded {
					return keysOfOthers(existing)
				}
				return known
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
			if forwarded {
				if err := keyOfAnother(existing, hostname, key); err != nil {
					return err
				}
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

// keyOfAnother is the error for a key that a file has for another machine
// than the one of hostname, nil when none has it.
func keyOfAnother(files []string, hostname string, key ssh.PublicKey) error {
	entries, err := hostKeyEntries(files)
	if err != nil {
		return err
	}

	host := hostOf(knownhosts.Normalize(hostname))
	for _, e := range entries {
		if !bytes.Equal(e.Key.Marshal(), key.Marshal()) ||
			slices.ContainsFunc(e.hosts, func(h string) bool { return strings.EqualFold(hostOf(h), host) }) {
			continue
		}

		of := strings.Join(e.hosts, ",")
		if strings.HasPrefix(of, "|") {
			of = "a hashed address"
		}

		return fmt.Errorf("the host key that %s shows (%s) is already known for %s (line %d of %s): "+
			"the forwarded port leads to another machine. If both are one machine, add the key for %s to known_hosts",
			hostname, ssh.FingerprintSHA256(key), of, e.Line, e.Filename, knownhosts.Normalize(hostname))
	}

	return nil
}

// hostOf is the host of an address as known_hosts writes it: "10.0.0.1" and
// "[10.0.0.1]:2222" have the same.
func hostOf(address string) string {
	if rest, ok := strings.CutPrefix(address, "["); ok {
		host, _, _ := strings.Cut(rest, "]")
		return host
	}
	return address
}

// hostKeyEntry is a line of a known_hosts file with a host key.
type hostKeyEntry struct {
	knownhosts.KnownKey
	hosts []string
}

// hostKeyEntries are the host keys of the files. The lines of authorities and
// of revoked keys are none.
func hostKeyEntries(files []string) ([]hostKeyEntry, error) {
	var res []hostKeyEntry

	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("failed to read known_hosts: %w", err)
		}

		n := 0
		for line := range bytes.Lines(data) {
			n++

			marker, hosts, key, _, _, err := ssh.ParseKnownHosts(line)
			switch {
			case errors.Is(err, io.EOF): // a comment or an empty line
			case err != nil:
				return nil, fmt.Errorf("failed to read known_hosts: %s line %d: %w", file, n, err)
			case marker == "":
				res = append(res, hostKeyEntry{knownhosts.KnownKey{Key: key, Filename: file, Line: n}, hosts})
			}
		}
	}

	return res, nil
}

// keysOfOthers is the answer to an algorithmProbe for a node behind a
// forwarded port that nobody knows: the keys of the other machines. A
// machine has keys of several types, and keyOfAnother finds the wrong one
// only when it shows a key of a type that the files have.
func keysOfOthers(files []string) error {
	entries, err := hostKeyEntries(files)
	if err != nil || len(entries) == 0 {
		return nil //nolint:nilerr // the check of the key itself reports it
	}

	others := &knownKeysError{others: true}
	for _, e := range entries {
		others.keys = append(others.keys, e.KnownKey)
	}

	return others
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

// knownKeysError is the answer to an algorithmProbe. others says that the
// keys are those of other machines: they tell which types to ask for first,
// but the node may have a key of any type.
type knownKeysError struct {
	keys   []knownhosts.KnownKey
	others bool
}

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
	if known.others {
		// The rest are the ones that the client takes without a list: an old
		// node may have only an RSA key that signs with SHA-1.
		for _, a := range slices.Concat(ssh.SupportedAlgorithms().HostKeys, ssh.InsecureAlgorithms().HostKeys) {
			if !slices.Contains(algos, a) {
				algos = append(algos, a)
			}
		}
	}
	return algos
}

func contains(list []string, s string) bool {
	return slices.Contains(list, s)
}
