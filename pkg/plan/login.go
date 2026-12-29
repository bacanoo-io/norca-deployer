// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"errors"
	"fmt"
	"strings"
)

var errCertificateWithoutKey = errors.New("ssh_certificate_path needs the key of the certificate: set ssh_key_path, ssh_private_key or ssh_agent")

// HasLogin reports whether the connection has something to log in with. A certificate alone is
// none, as a login with it needs its key.
func (c *ConnectionConfig) HasLogin() bool {
	return c.SSHKeyPath != "" || c.SSHPrivateKey != "" || c.SSHPassword != "" || c.SSHAgent
}

// ValidateLogin checks that the keys of the login fit together. It opens no file, as a plan is
// also validated where the keys are not.
func (c *ConnectionConfig) ValidateLogin() error {
	if strings.EqualFold(c.Mode, "local") || c.SSHCertificatePath == "" || c.SSHKeyPath != "" || c.SSHPrivateKey != "" || c.SSHAgent {
		return nil
	}

	return fmt.Errorf("connection.%w", errCertificateWithoutKey)
}

// namedText is a key of the plan with its value.
type namedText struct{ key, value string }

// withoutKeyText refuses a value that has the text of a private key in it. That happens in YAML
// without the line of ssh_private_key: its text is then a part of the value before it. The errors
// and warnings of a connection name these values, so the key would be in them.
func withoutKeyText(values ...namedText) error {
	for _, v := range values {
		if strings.Contains(v.value, "-----BEGIN ") {
			return fmt.Errorf("%s has the text of a key in it: write the line of ssh_private_key before that text", v.key)
		}
	}

	return nil
}

// validateTexts is for every connection, also for one of a node that leaves.
func (c *ConnectionConfig) validateTexts() error {
	return withoutKeyText(namedText{"connection.ssh_user", c.SSHUser}, namedText{"connection.ssh_key_path", c.SSHKeyPath},
		namedText{"connection.ssh_certificate_path", c.SSHCertificatePath}, namedText{"connection.known_hosts_file", c.KnownHostsFile})
}

// hasCredentials reports whether the bastion has something to log in with.
func (b *BastionConfig) hasCredentials() bool {
	return b.SSHKeyPath != "" || b.SSHPrivateKey != "" || b.SSHPassword != "" || b.SSHAgent
}

func (b *BastionConfig) validateLogin() error {
	if err := withoutKeyText(namedText{"host", b.Host}, namedText{"ssh_user", b.SSHUser}, namedText{"ssh_key_path", b.SSHKeyPath},
		namedText{"ssh_certificate_path", b.SSHCertificatePath}, namedText{"known_hosts_file", b.KnownHostsFile}); err != nil {
		return err
	}

	if b.SSHCertificatePath == "" || b.SSHKeyPath != "" || b.SSHPrivateKey != "" || b.SSHAgent {
		return nil
	}

	return errCertificateWithoutKey
}

// takeLogin gives the bastion the login of the nodes when it has none of its own: the key, the
// agent and the certificate, all of them or none. It does not take their password: a key is not
// shown to the machine that it opens, a password is.
func (b *BastionConfig) takeLogin(nodes *ConnectionConfig) {
	if b.hasCredentials() || b.SSHCertificatePath != "" {
		return
	}

	b.SSHKeyPath, b.SSHPrivateKey = nodes.SSHKeyPath, nodes.SSHPrivateKey
	b.SSHAgent, b.SSHCertificatePath = nodes.SSHAgent, nodes.SSHCertificatePath

	if (b.SSHKeyPath != "" || b.SSHPrivateKey != "") && b.SSHKeyPassphrase == "" {
		b.SSHKeyPassphrase = nodes.SSHKeyPassphrase
	}
}
