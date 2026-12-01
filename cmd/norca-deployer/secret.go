// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
)

// newSecretCmd builds the `secret` command group (create-key, encrypt).
func newSecretCmd() *cobra.Command {
	secretCmd := asGroup(&cobra.Command{
		Use:   "secret",
		Short: "Manage encrypted credentials and Master Key",
	})

	secretCmd.AddCommand(&cobra.Command{
		Use:   "create-key",
		Short: "Generate a new 256-bit AES Master Key file (.norca-deployer.key)",
		Args:  usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			hexKey, _, err := crypto.GenerateMasterKey()
			if err != nil {
				return fmt.Errorf("key generation error: %w", err)
			}
			if _, err := os.Stat(".norca-deployer.key"); err == nil {
				return errors.New(".norca-deployer.key already exists; it decrypts your existing secrets")
			}
			err = os.WriteFile(".norca-deployer.key", []byte(hexKey), 0600)
			if err != nil {
				return fmt.Errorf("failed to save key file: %w", err)
			}
			fmt.Fprintf(out, "[OK] New Master Key saved to .norca-deployer.key\n")
			return nil
		},
	})

	secretCmd.AddCommand(&cobra.Command{
		Use:   "encrypt <plaintext>",
		Short: "Encrypt text into inline secret format (!enc:v1:aes-gcm:...)",
		Args:  usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			key, err := crypto.ResolveMasterKey(secretKey, secretKeyFile)
			if err != nil {
				return err
			}
			v, err := crypto.NewVault(key)
			if err != nil {
				return err
			}
			encrypted, err := v.Encrypt(args[0])
			if err != nil {
				return fmt.Errorf("encryption failed: %w", err)
			}
			// In double quotes, as the plan needs it: unquoted, YAML reads
			// !enc:... as a tag with an empty value (the base64 text needs
			// no escaping).
			fmt.Fprintf(out, "Encrypted value:\n\"%s\"\n", encrypted)
			return nil
		},
	})

	return secretCmd
}

// vaultIfAvailable returns the vault of the master key, or nil when no source
// of the key is set. A key that was named but cannot be read or parsed is an
// error: running on without it would store the secrets unencrypted.
func vaultIfAvailable() (*crypto.Vault, error) {
	key, err := crypto.ResolveMasterKey(secretKey, secretKeyFile)
	if errors.Is(err, crypto.ErrNoMasterKey) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("master key: %w", err)
	}
	v, err := crypto.NewVault(key)
	if err != nil {
		return nil, fmt.Errorf("master key: %w", err)
	}
	return v, nil
}
