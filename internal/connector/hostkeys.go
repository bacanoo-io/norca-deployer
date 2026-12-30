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
	return HostKeys{Mode: mode, Files: []string{knownHostsFile}, Record: tofuFile}.Callback()
}

// ForwardedHostKeyCallback is HostKeyCallback for a node behind a port that a
// bastion forwards. A mistyped port leads to another machine, which tofu
// would trust under the address of the node. So a key that a file already has
// for another address is refused, also with tofu, and the error names that
// address. The same host on another port counts as the same machine. off
// accepts any key here too.
//
// The port may also be contacted before the machine that it leads to by
// mistake. So tofu marks the key, and HostKeyCallback refuses a new host with
// a marked key of another one.
func ForwardedHostKeyCallback(mode, knownHostsFile, tofuFile string) (ssh.HostKeyCallback, error) {
	return HostKeys{Mode: mode, Files: []string{knownHostsFile}, Record: tofuFile, Forwarded: true}.Callback()
}

// HostKeys is the host key check of a connection in full.
type HostKeys struct {
	// Mode is off, strict or tofu, as for HostKeyCallback.
	Mode string
	// Files are known_hosts files that are only read; "" and a file that is not
	// there count for nothing.
	Files []string
	// Record is the file where tofu records a new key, which is read too. A run
	// that must leave the file of the plan alone names that one in Files and
	// records in a file of its own, so that its later connections know the key.
	Record string
	// Temporary: the directory of Record is one of a run, which removes it at its
	// end. It is not made here, so a connection that comes late leaves nothing.
	Temporary bool
	// Forwarded: the node is behind a forwarded port (ForwardedHostKeyCallback).
	Forwarded bool
	// OnNew is called for each key that tofu records; nil writes a line to the
	// standard error.
	OnNew func(host, fingerprint string)
	// AcceptChanged: the machine was built again, so another key than the recorded one replaces it
	// in Record. A key that only one of the Files has stays refused, as nobody writes to those.
	AcceptChanged bool
}

// ChangedHostKeyError says that a machine shows another host key than the recorded one.
type ChangedHostKeyError struct {
	Host, Fingerprint string // of the key that it shows
	err               error
}

func (e *ChangedHostKeyError) Error() string {
	return fmt.Sprintf("host key of %s changed (%s): %v", e.Host, e.Fingerprint, e.err)
}

func (e *ChangedHostKeyError) Unwrap() error { return e.err }

// Callback builds the check.
func (o HostKeys) Callback() (ssh.HostKeyCallback, error) {
	mode, tofuFile, forwarded := o.Mode, o.Record, o.Forwarded
	if mode == "off" {
		return ssh.InsecureIgnoreHostKey(), nil //nolint:gosec // G106: host_key_checking: off is the user's explicit choice
	}

	var files []string
	for _, f := range append(slices.Clone(o.Files), tofuFile) {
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
		if seen, ok := key.(otherKeyProbe); ok {
			return checkOtherKey(existing, hostname, seen.PublicKey)
		}
		if len(existing) > 0 {
			cb, err := knownhosts.New(existing...)
			if err != nil {
				return fmt.Errorf("failed to read known_hosts: %w", err)
			}
			if isProbe {
				known := knownKeys(cb(hostname, remote, probe.PublicKey))
				if known != nil && o.AcceptChanged {
					return nil // the new key can be of another type
				}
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
				return revokedKeyError(hostname, key, err)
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
				changed := &ChangedHostKeyError{hostname, ssh.FingerprintSHA256(key), err}
				if !o.AcceptChanged {
					return changed
				}
				if err := o.forget(keyErr.Want); err != nil {
					return fmt.Errorf("%w. It is not replaced: %w", changed, err)
				}
				return o.record(hostname, key)
			}
			if !forwarded {
				if err := keyOfForwarded(existing, hostname, key); err != nil {
					return err
				}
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

		return o.record(hostname, key)
	}, nil
}

// record writes the key of a host to the file of tofu and says so.
func (o HostKeys) record(hostname string, key ssh.PublicKey) error {
	if o.Record == "" {
		return errors.New("there is no file for the key")
	}
	if !o.Temporary {
		if err := os.MkdirAll(filepath.Dir(o.Record), 0700); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(o.Record, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	line := knownhosts.Line([]string{knownhosts.Normalize(hostname)}, key)
	if o.Forwarded {
		line += " " + forwardedMark
	}
	if _, err := fmt.Fprintln(f, line); err != nil {
		return err
	}
	if o.OnNew != nil {
		o.OnNew(hostname, ssh.FingerprintSHA256(key))
		return nil
	}
	// On standard error: standard output may be the JSON of --format json.
	fmt.Fprintf(os.Stderr, "    [TOFU] Trusting host key of %s: %s\n", hostname, ssh.FingerprintSHA256(key))
	return nil
}

// forget takes the lines of the known keys out of the file of tofu.
func (o HostKeys) forget(known []knownhosts.KnownKey) error {
	drop := map[int]bool{}
	for _, k := range known {
		if k.Filename != o.Record {
			return fmt.Errorf("line %d of %s has it, which only you change", k.Line, k.Filename)
		}
		drop[k.Line] = true
	}
	data, err := os.ReadFile(o.Record)
	if err != nil {
		return err
	}
	var kept []byte
	n := 0
	for line := range bytes.Lines(data) {
		if n++; !drop[n] {
			kept = append(kept, line...)
		}
	}
	next := o.Record + ".new"
	if err := os.WriteFile(next, kept, 0600); err != nil {
		return err
	}
	return os.Rename(next, o.Record)
}

// forwardedMark is the comment of a key that tofu recorded for a node behind
// a forwarded port. If the port was wrong, the key is that of another
// machine, and the check of that machine has to find it (keyOfForwarded).
const forwardedMark = "norca-deployer:forwarded-port"

func revokedKeyError(hostname string, key ssh.PublicKey, err error) error {
	return fmt.Errorf("host key of %s is revoked (%s): %w", hostname, ssh.FingerprintSHA256(key), err)
}

// checkOtherKey is the check of a key that checkOtherKeys saw: no other
// machine may have it, and no line may revoke it.
func checkOtherKey(files []string, hostname string, key ssh.PublicKey) error {
	entries, err := hostKeyEntries(files)
	if err != nil {
		return err
	}

	for _, e := range entries {
		if e.revoked && bytes.Equal(e.Key.Marshal(), key.Marshal()) {
			return revokedKeyError(hostname, key, &knownhosts.RevokedError{Revoked: e.KnownKey})
		}
	}

	return keyOfAnother(files, hostname, key)
}

// keyOfAnother is the error for a key that a file has for another machine
// than the one of hostname, nil when none has it: hostname is behind a
// forwarded port.
func keyOfAnother(files []string, hostname string, key ssh.PublicKey) error {
	e, err := entryOfAnother(files, hostname, key)
	if err != nil || e == nil {
		return err
	}

	return fmt.Errorf("the host key that %s shows (%s) is already known for %s (line %d of %s): "+
		"the forwarded port leads to another machine. If both are one machine, add the key for %s to known_hosts",
		hostname, ssh.FingerprintSHA256(key), e.name(), e.Line, e.Filename, knownhosts.Normalize(hostname))
}

// keyOfForwarded is the other direction, for a node without a forwarded port
// that nobody knows: the key was recorded for a node behind such a port, so
// that port leads here.
func keyOfForwarded(files []string, hostname string, key ssh.PublicKey) error {
	e, err := entryOfAnother(files, hostname, key)
	if err != nil || e == nil || !e.forwarded {
		return err
	}

	return fmt.Errorf("the host key that %s shows (%s) is already known for %s (line %d of %s), "+
		"which was reached through a forwarded port: that port leads to %s. Correct connection.forward_port of the other node "+
		"and remove the line. If both are one machine, add the key for %s to known_hosts",
		hostname, ssh.FingerprintSHA256(key), e.name(), e.Line, e.Filename, hostname, knownhosts.Normalize(hostname))
}

// entryOfAnother is the line that has a key for another host than that of
// hostname, one of a forwarded node first; nil when there is none.
func entryOfAnother(files []string, hostname string, key ssh.PublicKey) (*hostKeyEntry, error) {
	entries, err := hostKeyEntries(files)
	if err != nil {
		return nil, err
	}

	var found *hostKeyEntry

	host := hostOf(knownhosts.Normalize(hostname))
	for i, e := range entries {
		if e.revoked || !bytes.Equal(e.Key.Marshal(), key.Marshal()) ||
			slices.ContainsFunc(e.hosts, func(h string) bool { return strings.EqualFold(hostOf(h), host) }) {
			continue
		}

		if found == nil || e.forwarded && !found.forwarded {
			found = &entries[i]
		}
	}

	return found, nil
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
	hosts     []string
	forwarded bool // it has the forwardedMark
	revoked   bool // a @revoked line: the key counts for no machine
}

// name is the machine of the line in an error.
func (e *hostKeyEntry) name() string {
	if strings.HasPrefix(e.hosts[0], "|") {
		return "a hashed address"
	}

	return strings.Join(e.hosts, ",")
}

// hostKeyEntries are the host keys of the files, also the revoked ones. The
// lines of authorities are none.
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

			marker, hosts, key, comment, _, err := ssh.ParseKnownHosts(line)
			switch {
			case errors.Is(err, io.EOF): // a comment or an empty line
			case err != nil:
				return nil, fmt.Errorf("failed to read known_hosts: %s line %d: %w", file, n, err)
			case marker == "", marker == "revoked":
				res = append(res, hostKeyEntry{knownhosts.KnownKey{Key: key, Filename: file, Line: n}, hosts,
					comment == forwardedMark, marker == "revoked"})
			}
		}
	}

	return res, nil
}

// keysOfOthers is the answer to an algorithmProbe for a node behind a
// forwarded port that nobody knows: the keys of the other machines and the
// revoked keys. A machine has keys of several types, and checkOtherKey finds
// the wrong one only when it shows a key of a type that the files have.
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

// otherKeyProbe is a key that checkOtherKeys saw: the check only says
// whether another machine has it or a line revokes it, and records nothing.
type otherKeyProbe struct{ ssh.PublicKey }

// errKeySeen ends a handshake of checkOtherKeys that found no fault.
var errKeySeen = errors.New("the host key was seen")

// checkOtherKeys looks at the keys of a node behind a forwarded port that
// nobody knows, one connection for each type of key that known machines
// have. A connection shows one key only: without this, a machine that is
// known by its ECDSA key is taken for a new one as soon as it shows its
// Ed25519 key, and a machine with a revoked key is trusted by another one.
// Nothing is recorded and no login is tried.
func checkOtherKeys(opts SSHOptions, addr string, types [][]string) error {
	offered := slices.Concat(ssh.SupportedAlgorithms().HostKeys, ssh.InsecureAlgorithms().HostKeys)

	for _, algos := range types {
		if !slices.Contains(offered, algos[0]) {
			continue // no server shows such a key to this client
		}

		conn, err := dialSSH(opts, addr)
		if err != nil {
			return err
		}

		_, err = handshake(opts.Context, conn, addr, &ssh.ClientConfig{
			User:              opts.User,
			HostKeyAlgorithms: algos,
			HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
				if err := opts.HostKeyCallback(hostname, remote, otherKeyProbe{key}); err != nil {
					return err
				}

				return errKeySeen
			},
		}, nil, opts.Timeout)

		_, noSuchKey := errors.AsType[*ssh.AlgorithmNegotiationError](err)
		if !noSuchKey && !errors.Is(err, errKeySeen) {
			return err
		}
	}

	return nil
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
// keys are those of other machines: the node may have a key of any type.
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
//
// others are the algorithms of the keys of other machines, one list for each
// type, for checkOtherKeys: only for an unknown node behind a forwarded port.
func hostKeyAlgorithms(check ssh.HostKeyCallback, hostname string, remote net.Addr) (algos []string, others [][]string) {
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		return nil, nil
	}
	var known *knownKeysError
	if !errors.As(check(hostname, remote, algorithmProbe{key}), &known) {
		return nil, nil
	}
	authority := false
	var types []string
	for _, k := range known.keys {
		if isAuthority(k) {
			authority = true
			continue
		}
		if !slices.Contains(types, k.Key.Type()) {
			types = append(types, k.Key.Type())
			others = append(others, signatures(k.Key.Type()))
		}
	}
	if known.others {
		return nil, others
	}
	algos = slices.Concat(others...)
	if authority {
		// A host certificate first: the authority checks it.
		algos = append(slices.Clone(certAlgorithms), algos...)
	}
	return algos, nil
}

// signatures are the algorithms that a type of key signs with.
func signatures(keyType string) []string {
	if keyType == ssh.KeyAlgoRSA {
		// An RSA key signs with SHA-2 too.
		return []string{ssh.KeyAlgoRSASHA512, ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA}
	}
	return []string{keyType}
}

func contains(list []string, s string) bool {
	return slices.Contains(list, s)
}
