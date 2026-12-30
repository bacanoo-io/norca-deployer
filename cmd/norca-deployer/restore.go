// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/engine"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// restoreAgain is the command line of a restore with the backups of another place. The flags for the
// S3 store stay out: they were for the place before.
func restoreAgain(cmd *cobra.Command, from string) string {
	words := []string{"norca-deployer restore"}
	add := func(name, value string) {
		if strings.ContainsFunc(value, func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r) && !strings.ContainsRune("-_./:=@,+", r)
		}) || value == "" {
			value = connector.ShellQuote(value)
		}
		words = append(words, "--"+name, value)
	}
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if slices.Contains([]string{"from", "s3-region", "credentials-file", "profile", "ca-file"}, f.Name) {
			return
		}
		if list, ok := f.Value.(pflag.SliceValue); ok {
			for _, value := range list.GetSlice() {
				add(f.Name, value)
			}
		} else if f.Value.String() == f.NoOptDefVal {
			words = append(words, "--"+f.Name)
		} else {
			add(f.Name, f.Value.String())
		}
	})
	add("from", from)
	return strings.Join(words, " ")
}

// newRestoreCmd builds the `restore` command.
func newRestoreCmd() *cobra.Command {
	var o engine.RestoreOptions
	var yes bool
	cmd := &cobra.Command{
		Use:   "restore",
		Short: "Build the cluster again from a backup, after the loss of all servers",
		Long: `restore leads from empty servers to the state of a backup. It is for a region that lost all its
servers. The machines of the plan must be there, and the servers among them must be empty. It
refuses a server that runs an agent or has the state of a cluster. To go back in time in a cluster
that lives, use norca operator backup restore -full.

The first step copies the backup to this machine and checks all of it: its checksums, its
signature, its region, its Norca version and the identity. Then the command shows the backup and
what follows, and asks. No machine is changed before the answer.

The first server starts alone, and the command closes its RPC port for every other machine. A
client that survived would drop its tasks if it reached a server without a state. The backup goes
into this server from this machine, through SSH. The identity never leaves this machine, and of
the logins to a store only that of the plan goes to the servers, as in an apply. When the state is
there and proved, the port opens, the other servers join, and the clients get their files.

Every task on a client that survived stops and starts again. The data in ephemeral_disk is lost.
Data in a host volume or a CSI volume stays.

If a run fails or is interrupted, run the same command again. It goes on with the same backup.
No apply runs in this directory until the restore is over.

The login to an S3 store is that of the backup destination in the plan (auth). If the plan has
none, or if --credentials-file or --profile is given, it comes from these, or from the environment
(AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, or MINIO_ACCESS_KEY and MINIO_SECRET_KEY).
The management token of the old cluster comes from the state directory, or from --token-file.`,
		Example: `  norca-deployer restore -c cluster.hcl --backup latest --age-identity ~/backup-identity.txt
  norca-deployer restore -c cluster.hcl --backup 20261224T140000Z-1834567 \
    --from file:///srv/copy/norca/eu --age-identity ~/backup-identity.txt --token-file ~/management-token`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			plan, err := config.LoadFromFile(configFile)
			if err != nil {
				return fmt.Errorf("failed to load configuration: %w", err)
			}
			vault, err := vaultIfAvailable()
			if err != nil {
				return err
			}
			// The first interrupt ends the restore after the change in progress, the second at once.
			sig, release := notifyInterrupts()
			defer release()
			gentle, abort, stop := interruptContexts(cmd.Context(), sig, cmd.ErrOrStderr())
			defer stop()

			runner := engine.NewRunner(plan, vault)
			runner.Abort = abort
			ask := func(_ []string, question string) bool {
				answer := make(chan bool, 1)
				go func() { answer <- yes || confirmWith(cmd, question+" [y/N]") }()
				select {
				case a := <-answer:
					return a
				case <-gentle.Done(): // no answer is one too
					return false
				}
			}
			o.Again = func(from string) string { return restoreAgain(cmd, from) }
			if err := runner.Restore(gentle, o, ask); err != nil {
				return fmt.Errorf("restore failed: %w", err)
			}
			return nil
		},
	}
	fl := cmd.Flags()
	fl.StringVar(&o.Backup, "backup", "", "The ID of the backup, or latest. A restore that is not over goes on with its backup")
	fl.StringVar(&o.From, "from", "", "The backups of the region, or the folder of one: s3://BUCKET/PREFIX or file:///DIRECTORY (default: the first destination in the plan)")
	fl.StringVar(&o.AgeIdentity, "age-identity", "", "The file with the age identity that opens the backup")
	fl.StringVar(&o.TokenFile, "token-file", "", "A file with the management token of the cluster from the time of the backup (default: the one in the state directory)")
	fl.StringVar(&o.NorcaBinary, "norca-binary", "", "The norca program of this machine, of the version of the plan (default: the one on the PATH, or the release of the plan)")
	fl.StringVar(&o.S3.Region, "s3-region", "", "The region of the bucket (default: the one in the plan)")
	fl.StringVar(&o.S3.CredentialsFile, "credentials-file", "", "An AWS shared credentials file, in place of the login of the plan")
	fl.StringVar(&o.S3.Profile, "profile", "", "The profile in the credentials file")
	fl.StringVar(&o.S3.CAFile, "ca-file", "", "A file with the CAs to trust for the S3 endpoint (default: the ca_file in the plan)")
	fl.BoolVar(&o.AllowUnsigned, "allow-unsigned", false, "Go on when the plan has no backup.signing.trusted_keys, so that nobody checks who wrote the backup")
	fl.BoolVar(&o.RPCPortClosed, "rpc-port-closed", false, "You closed the RPC port of the first server for every other machine, as nothing on the server can do it")
	fl.StringArrayVar(&o.AcceptNewHostKey, "accept-new-host-key", nil, "A node that was built again and has a new SSH host key (repeatable)")
	fl.BoolVar(&yes, "yes", false, "Do not ask. The backup and what follows are shown all the same")
	return cmd
}
