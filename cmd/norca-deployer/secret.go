// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// newSecretCmd builds the `secret` command group (create-key, encrypt, show-token).
func newSecretCmd() *cobra.Command {
	secretCmd := asGroup(&cobra.Command{
		Use:   "secret",
		Short: "Manage encrypted credentials and Master Key",
	})

	secretCmd.AddCommand(&cobra.Command{
		Use:   "create-key",
		Short: "Generate a new 256-bit AES Master Key file (.norca-deployer.key)",
		Long: `Writes a new 256-bit master key to .norca-deployer.key in the current directory. The other
commands use this file if no flag or environment variable names another key. The command never
overwrites an existing key, because that key decrypts the secrets that you have.

Keep a copy of the key in a safe place, and never commit it.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			if err := createKeyFile(".norca-deployer.key"); err != nil {
				return err
			}
			fmt.Fprintf(out, "[OK] New Master Key saved to .norca-deployer.key\n")
			return nil
		},
	})

	secretCmd.AddCommand(newSecretEncryptCmd(), newSecretShowTokenCmd())
	return secretCmd
}

// newSecretShowTokenCmd builds `secret show-token`. It changes no file, and prints nothing beside
// the token, which a shell gives to NORCA_TOKEN.
func newSecretShowTokenCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "show-token",
		Short: "Print the ACL management token of the cluster",
		Long: "Prints the ACL management token that apply stored for the plan. If the file of the token is\n" +
			"encrypted, the command needs the master key. It connects to nothing and changes nothing.\n\n" +
			"  export NORCA_TOKEN=$(norca-deployer secret show-token -c cluster-deploy.yaml)\n\n" +
			"The token may do everything in the cluster, so do not run this in a CI job that keeps its log.",
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				return err
			}
			acl := plan.Security.ACL
			if acl == nil || !acl.Enabled {
				return errors.New("the plan has no ACLs (security.acl.enabled), so there is no management token")
			}
			vault, err := vaultIfAvailable()
			if err != nil {
				return err
			}
			path := plan.ResolveLocalPath(acl.ManagementTokenOutput)
			token, _, err := state.OpenReadOnly(plan, vault).ReadSecret(path)
			if err != nil {
				return err
			}
			if token == "" {
				return fmt.Errorf("%s has no token: apply stores it there after it bootstrapped the ACLs", path)
			}
			fmt.Fprintln(cmd.OutOrStdout(), token)
			return nil
		},
	}
}

// newSecretEncryptCmd builds `secret encrypt`. No error of it has a part of
// the value: an error ends in the logs of a CI run or in a chat.
func newSecretEncryptCmd() *cobra.Command {
	var file string
	encryptCmd := &cobra.Command{
		Use:   "encrypt {<plaintext> | --file <path>}",
		Short: "Encrypt a text for the plan, or a whole file (!enc:v1:aes-gcm:...)",
		Long: "Encrypt a text or a file with the master key.\n\n" +
			"A text is printed in double quotes, to be pasted into the plan. With --file the output is\n" +
			"the encrypted content of the whole file and nothing else; write it to the file that the\n" +
			"plan names:\n\n" +
			"  norca-deployer secret encrypt --file signing.pem > keys/signing.pem.enc",
		Args: func(cmd *cobra.Command, args []string) error {
			if !cmd.Flags().Changed("file") {
				return usageArgs(cobra.ExactArgs(1))(cmd, args)
			}
			if len(args) > 0 {
				return usageError{errors.New("give a value or --file, not both")}
			}
			if file == "" {
				return usageError{errors.New("--file needs the path of a file")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			out := cmd.OutOrStdout()
			var plaintext string
			if len(args) > 0 {
				plaintext = args[0]
			} else {
				content, err := readFileToEncrypt(file)
				if err != nil {
					return err
				}
				plaintext = content
			}
			key, err := crypto.ResolveMasterKey(secretKey, secretKeyFile)
			if err != nil {
				return err
			}
			v, err := crypto.NewVault(key)
			if err != nil {
				return err
			}
			encrypted, err := v.Encrypt(plaintext)
			if err != nil {
				return fmt.Errorf("encryption failed: %w", err)
			}
			if file != "" {
				fmt.Fprintln(out, encrypted)
				return nil
			}
			// In double quotes, as the plan needs it: unquoted, YAML reads
			// !enc:... as a tag with an empty value (the base64 text needs
			// no escaping).
			fmt.Fprintf(out, "Encrypted value:\n\"%s\"\n", encrypted)
			return nil
		},
	}
	encryptCmd.Flags().StringVar(&file, "file", "", "Encrypt the whole content of this file")
	// The error of the flag parser quotes what it could not read, such as a
	// value that begins with a dash.
	encryptCmd.SetFlagErrorFunc(func(*cobra.Command, error) error {
		return usageError{errors.New("the command line has an unknown or incomplete flag; " +
			"give a value that begins with a dash after --, and the content of a file with --file <path>")}
	})
	return encryptCmd
}

// readFileToEncrypt reads the file of --file. Its errors do not have the
// path: it is the value itself when someone gives that in place of the path.
func readFileToEncrypt(path string) (string, error) {
	content, err := os.ReadFile(path) //nolint:gosec // G703: the file is named by the user (--file)
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		err = pathErr.Err
	}
	if err != nil {
		return "", fmt.Errorf("the file of --file cannot be read: %w", err)
	}
	if len(content) == 0 {
		return "", errors.New("the file of --file is empty")
	}
	return string(content), nil
}

// createKeyFile writes a new master key to path, which must not exist: the
// file is created exclusively (O_EXCL), so an existing key, a symlink or a
// second create-key running at the same time is never overwritten. A key
// that could not be written completely is removed.
func createKeyFile(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s already exists; it decrypts your existing secrets", path)
	}
	if err != nil {
		return fmt.Errorf("failed to save key file: %w", err)
	}
	hexKey, _, err := crypto.GenerateMasterKey()
	if err == nil {
		_, err = f.WriteString(hexKey)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(path) // a partial key must not look like a key
		return fmt.Errorf("failed to save key file: %w", err)
	}
	return nil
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
