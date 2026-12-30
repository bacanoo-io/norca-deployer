// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"crypto/mlkem"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// validateRecipients refuses the recipients with which Norca does not start, or cannot encrypt. at
// is the key of the plan. Norca reads all of them as the lines of one file of age: an empty line
// and a comment are none.
func (e *BackupEncryptionConfig) validateRecipients(at string) error {
	classic, hybrid := false, false
	for i, r := range e.Recipients {
		for line := range strings.SplitSeq(r, "\n") {
			line = strings.TrimSuffix(line, "\r")
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			isHybrid, err := readRecipient(line)
			if err != nil {
				return fmt.Errorf("%s[%d] %w", at, i, err)
			}
			classic, hybrid = classic || !isHybrid, hybrid || isHybrid
		}
	}
	switch {
	case !classic && !hybrid:
		return fmt.Errorf("%s must have an age recipient: Norca encrypts every backup", at)
	case classic && hybrid:
		return fmt.Errorf("%s has two forms of recipients, age1... and age1pq1..., and age does not encrypt for both together", at)
	}
	return nil
}

var errRecipientTyping = errors.New("has a typing error: it begins as an age recipient, but the rest is none")

// readRecipient says whether a recipient is one of the form that is safe against quantum
// computers. The error does not show it, as it can be a private key.
func readRecipient(s string) (hybrid bool, err error) {
	const x25519Size = 32
	if strings.Contains(strings.ToUpper(s), "AGE-SECRET-KEY-") {
		return false, errors.New(`is a private key. Write its public key there, which begins with age1, and keep the private key out of the plan`)
	}
	if !strings.HasPrefix(s, "age1") {
		return false, errors.New("is no age recipient: it must be a public key of age, which begins with age1")
	}
	prefix, data, ok := bech32Decode(s)
	switch {
	case !ok:
		return false, errRecipientTyping
	case prefix == "age" && len(data) == x25519Size:
		return false, nil
	case prefix == "age1pq" && len(data) == mlkem.EncapsulationKeySize768+x25519Size:
		if _, err := mlkem.NewEncapsulationKey768(data[:mlkem.EncapsulationKeySize768]); err != nil {
			return false, errRecipientTyping
		}
		return true, nil
	}
	return false, errRecipientTyping
}

// bech32Signs are the signs of Bech32 (BIP 173), each for five bits.
const bech32Signs = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

// bech32Decode reads a text of Bech32 in lower case. It has no limit of the length, as age has
// none.
func bech32Decode(s string) (prefix string, data []byte, ok bool) {
	const sumLen = 6
	at := strings.LastIndexByte(s, '1')
	if at < 1 || len(s)-at-1 < sumLen {
		return "", nil, false
	}
	prefix = s[:at]
	values := make([]byte, 0, len(s))
	for _, c := range []byte(s[at+1:]) {
		v := strings.IndexByte(bech32Signs, c)
		if v < 0 {
			return "", nil, false
		}
		values = append(values, byte(v)) //nolint:gosec // one of 32
	}
	if bech32Sum(prefix, values) != 1 {
		return "", nil, false
	}
	acc, bits := 0, 0
	for _, v := range values[:len(values)-sumLen] {
		acc, bits = acc<<5|int(v), bits+5
		if bits >= 8 {
			bits -= 8
			data = append(data, byte(acc>>bits)) //nolint:gosec // acc has 8 bits more than bits
			acc &= 1<<bits - 1
		}
	}
	return prefix, data, bits < 5 && acc == 0 // the rest is only to fill the last sign
}

// bech32Sum is 1 for a text with a right checksum.
func bech32Sum(prefix string, values []byte) uint32 {
	all := make([]byte, 0, 2*len(prefix)+1+len(values))
	for _, c := range []byte(prefix) {
		all = append(all, c>>5)
	}
	all = append(all, 0)
	for _, c := range []byte(prefix) {
		all = append(all, c&31)
	}
	sum := uint32(1)
	for _, v := range slices.Concat(all, values) {
		top := sum >> 25
		sum = (sum&(1<<25-1))<<5 ^ uint32(v)
		for i, g := range [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3} {
			if top>>i&1 == 1 {
				sum ^= g
			}
		}
	}
	return sum
}
