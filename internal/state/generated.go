// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package state

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/nats-io/nkeys"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Generated values of the plan ("!generate:<name>", "!nkey-seed:<name>"):
// created once, kept in the state directory (encrypted with the master key
// when there is one), so every apply and every entry that names them gets
// the same value.

// ErrNotGenerated is a generated value or NKey that no apply made yet.
var ErrNotGenerated = errors.New("not generated yet: run apply first, which makes it")

// Generated resolves the generated forms of a value: "!generate:<name>"
// (with an optional ":<bytes>"), "!nkey-seed:<name>" and
// "!nkey-public:<name>"; ok is false for any other value, which is returned
// as it is. It is the one resolver of these forms: with create (apply) a
// value never made is made and kept; without (gitops run, the daemon) it is
// read from the state directory as apply made it, and one apply never made
// is ErrNotGenerated.
func (s *Store) Generated(v string, create bool) (res string, ok bool, err error) {
	switch {
	case strings.HasPrefix(v, config.GeneratePrefix):
		name, size, err := config.ParseGenerated(v)
		if err != nil {
			return "", true, err
		}
		if create {
			res, err = s.GeneratedValue(name, size)
		} else {
			res, err = s.made("generated/"+name, v)
		}
		return res, true, err
	case strings.HasPrefix(v, config.NKeySeedPrefix):
		res, err = s.nkeySeed(strings.TrimPrefix(v, config.NKeySeedPrefix), v, create)
		return res, true, err
	case strings.HasPrefix(v, config.NKeyPublicPrefix):
		name := strings.TrimPrefix(v, config.NKeyPublicPrefix)
		seed, err := s.nkeySeed(name, v, create)
		if err != nil {
			return "", true, err
		}
		res, err = publicKeyOf(name, seed)
		return res, true, err
	}
	return v, false, nil
}

// nkeySeed is the seed of the NKey name: made when create, else read.
func (s *Store) nkeySeed(name, form string, create bool) (string, error) {
	if create {
		return s.NKeySeed(name)
	}
	return s.made("nkeys/"+name, form)
}

// made reads a value apply made; one it did not make is ErrNotGenerated.
func (s *Store) made(rel, form string) (string, error) {
	v, ok, err := s.ReadSecret(s.Path(rel))
	if err == nil && !ok {
		err = fmt.Errorf("%s: %w", form, ErrNotGenerated)
	}
	return v, err
}

// GeneratedValue returns the random value <name>, creating it with size
// random bytes (base64url) on first use.
func (s *Store) GeneratedValue(name string, size int) (string, error) {
	path := s.Path("generated/" + name)
	if v, ok, err := s.ReadSecret(path); err != nil || ok {
		return v, err
	}
	if err := s.mayMake("the generated value " + name); err != nil {
		return "", err
	}
	raw := make([]byte, size)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	v := base64.RawURLEncoding.EncodeToString(raw)
	if _, err := s.WriteSecret(path, v); err != nil {
		return "", fmt.Errorf("failed to save generated value %s: %w", name, err)
	}
	return v, nil
}

// NKeySeed returns the seed of the NATS user NKey <name>, creating the key
// pair on first use.
func (s *Store) NKeySeed(name string) (string, error) {
	path := s.Path("nkeys/" + name)
	if v, ok, err := s.ReadSecret(path); err != nil || ok {
		return v, err
	}
	if err := s.mayMake("the NKey " + name); err != nil {
		return "", err
	}
	kp, err := nkeys.CreateUser()
	if err != nil {
		return "", err
	}
	seed, err := kp.Seed()
	if err != nil {
		return "", err
	}
	if _, err := s.WriteSecret(path, string(seed)); err != nil {
		return "", fmt.Errorf("failed to save NKey %s: %w", name, err)
	}
	return string(seed), nil
}

// NKeyPublic returns the public key (U...) of the NATS user NKey <name>.
func (s *Store) NKeyPublic(name string) (string, error) {
	seed, err := s.NKeySeed(name)
	if err != nil {
		return "", err
	}
	return publicKeyOf(name, seed)
}

// publicKeyOf is the public key (U...) of the seed of the NKey name.
func publicKeyOf(name, seed string) (string, error) {
	kp, err := nkeys.FromSeed([]byte(seed))
	if err != nil {
		return "", fmt.Errorf("NKey %s: %w", name, err)
	}
	return kp.PublicKey()
}
