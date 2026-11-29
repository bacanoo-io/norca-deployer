// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
)

// newTreeFmtCmd is tree fmt: the HCL files of a tree in the canonical
// layout.
func newTreeFmtCmd() *cobra.Command {
	var (
		dir   string
		check bool
	)
	cmd := &cobra.Command{
		Use:   "fmt",
		Short: "Format the HCL files of the workbook",
		Long: `Format every HCL file of the workbook (the manifest, the native Norca files, the
secret manifests, the written stacks and modules) in the canonical layout of
HCL: indentation, aligned equals signs, spacing. Only whitespace changes; a
file with a syntax error is named and left alone (exit code 1). Hidden files
and directories are skipped.

--check writes nothing and exits with 2 when a file would change (for CI).`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			res, err := tree.Format(dir, check)
			out := cmd.OutOrStdout()
			for _, f := range res.Changed {
				fmt.Fprintln(out, f)
			}
			if err != nil {
				return err
			}
			if check && len(res.Changed) > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "%d files are not formatted: run workbook fmt\n", len(res.Changed))
				return errChangesPending
			}
			return nil
		},
	}
	cmd.Flags().StringVarP(&dir, "dir", "d", "cluster-config", "The root of the workbook")
	cmd.Flags().BoolVar(&check, "check", false, "Write nothing; exit with 2 when a file would change")
	return cmd
}

// newTreeConvertCmd is tree convert: the manifest in the other format.
func newTreeConvertCmd() *cobra.Command {
	var dir, to, toVersion string
	cmd := &cobra.Command{
		Use:   "convert",
		Short: "Rewrite the manifest of the workbook in HCL or YAML",
		Long: `Rewrite the manifest of the workbook (workbook.hcl or workbook.yaml) in the other format
(design §4). Only the manifest is rewritten, never a native Norca file. The
keys and values are kept; comments are not, and a warning says so.

--to-version names the format version to convert to; this program knows one
(` + tree.FormatVersion + `), so there is nothing to convert yet.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			switch {
			case toVersion != "" && toVersion != tree.FormatVersion:
				return usageError{fmt.Errorf("--to-version %q: this program knows only %s", toVersion, tree.FormatVersion)}
			case to == "" && toVersion != "":
				fmt.Fprintf(cmd.OutOrStdout(), "the manifest is %s: nothing to convert\n", tree.FormatVersion)
				return nil
			case to == "":
				return usageError{errors.New("--to hcl or --to yaml")}
			}
			res, err := tree.ConvertManifest(dir, to)
			if err != nil {
				if strings.HasPrefix(err.Error(), "--to ") {
					return usageError{err}
				}
				return err
			}
			for _, w := range res.Warnings {
				fmt.Fprintf(cmd.ErrOrStderr(), "[WARN] %s\n", w)
			}
			if res.From == res.To {
				fmt.Fprintf(cmd.OutOrStdout(), "%s is already %s\n", res.From, to)
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s -> %s\n", res.From, res.To)
			return nil
		},
	}
	cmd.Flags().StringVarP(&dir, "dir", "d", "cluster-config", "The root of the workbook")
	cmd.Flags().StringVar(&to, "to", "", "hcl or yaml")
	cmd.Flags().StringVar(&toVersion, "to-version", "", "The format version to convert the manifest to")
	return cmd
}

// keyFlags name a key by a file or an environment variable.
type keyFlags struct{ file, env string }

func (k keyFlags) vault(which string) (*crypto.Vault, error) {
	var key []byte
	var err error
	switch {
	case k.file != "" && k.env != "":
		return nil, usageError{fmt.Errorf("--%s-key-file or --%s-key-env, not both", which, which)}
	case k.file != "":
		key, err = crypto.ReadKeyFile(k.file)
	case k.env != "":
		v := os.Getenv(k.env)
		if v == "" {
			return nil, fmt.Errorf("the %s key: %s is empty", which, k.env)
		}
		// The variable only: never the fallbacks of the master key.
		key, err = crypto.ResolveMasterKey(v, "")
	default:
		return nil, usageError{fmt.Errorf("--%s-key-file or --%s-key-env names the %s key", which, which, which)}
	}
	if err != nil {
		return nil, fmt.Errorf("the %s key: %w", which, err)
	}
	return crypto.NewVault(key)
}

// newTreeRekeyCmd is tree rekey: the encrypted values of the tree with a
// new key.
func newTreeRekeyCmd() *cobra.Command {
	var (
		dir      string
		old, now keyFlags
		dryRun   bool
	)
	cmd := &cobra.Command{
		Use:   "rekey",
		Short: "Encrypt the !enc: values of the workbook again with a new key",
		Long: `Encrypt every !enc: value of the workbook's files (HCL, YAML, JSON) again with a
new key (design §9): each is decrypted with the old key and encrypted with
the new one in place; the rest of each file stays as it is, so the result is
an ordinary commit. All or nothing: a value the old key does not open stops
the command before any file is written. Then point values.key_file of the
startup configuration at the new key.

The keys are the workbook's own (values.key_file), never the master key of the
node plan.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			oldVault, err := old.vault("old")
			if err != nil {
				return err
			}
			newVault, err := now.vault("new")
			if err != nil {
				return err
			}
			res, err := tree.Rekey(dir, oldVault, newVault, dryRun)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			files := make([]string, 0, len(res.Files))
			for f := range res.Files {
				files = append(files, f)
			}
			slices.Sort(files)
			for _, f := range files {
				fmt.Fprintf(out, "%s: %d\n", f, res.Files[f])
			}
			verb := "encrypted again"
			if dryRun {
				verb = "would be encrypted again"
			}
			fmt.Fprintf(out, "%d values in %d files %s\n", res.Total, len(files), verb)
			return nil
		},
	}
	fl := cmd.Flags()
	fl.StringVarP(&dir, "dir", "d", "cluster-config", "The root of the workbook")
	fl.StringVar(&old.file, "old-key-file", "", "The file of the old key")
	fl.StringVar(&old.env, "old-key-env", "", "The environment variable with the old key")
	fl.StringVar(&now.file, "new-key-file", "", "The file of the new key")
	fl.StringVar(&now.env, "new-key-env", "", "The environment variable with the new key")
	fl.BoolVar(&dryRun, "dry-run", false, "Write nothing; count the values")
	return cmd
}
