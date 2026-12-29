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

// hasCredentials reports whether the bastion has something to log in with.
func (b *BastionConfig) hasCredentials() bool {
	return b.SSHKeyPath != "" || b.SSHPrivateKey != "" || b.SSHPassword != "" || b.SSHAgent
}

func (b *BastionConfig) validateLogin() error {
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
