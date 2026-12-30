// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/engine"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	"github.com/bacanoo-io/norca-deployer/internal/takeover"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const defaultSSHPort = 22

// importFlags are the flags of import.
type importFlags struct {
	servers, nodes        []string
	sshUser, sshKey       string
	sshPort               int
	bastion               string
	caCert, caKey, out    string
	connection            config.ConnectionConfig
	bastions              []config.BastionConfig
	addresses             map[string]string // of --node, by the name of the node
	token                 string
	caCertData, caKeyData []byte
	vault                 *crypto.Vault
}

// newImportCmd builds the `import` command.
func newImportCmd() *cobra.Command {
	var flags importFlags
	importCmd := &cobra.Command{
		Use:   "import --server <address> --out <directory>",
		Short: "Write the plan and the state of a cluster that runs already",
		Long: `import takes over a cluster that has no plan, or whose plan or state is lost. It asks a
server for the nodes of its region, logs in to each of them, and reads the configuration of
its agent. Then it writes a new directory:

  cluster.hcl                the plan
  inventory/<region>/*.hcl   the servers and the clients
  IMPORT.md                  what cannot be done, what differs and what is missing
  certs/                     the CA of the cluster
  .norca-deployer/           the installed nodes, the gossip key, the token and the host keys

import changes nothing on a node or in the cluster. Private files with the token are on a
server while import asks it. At the end import compares the nodes with the new plan, as plan
does, and writes the result into IMPORT.md. For that it downloads the release of the cluster.
Read IMPORT.md before the first apply.

The secrets are written encrypted, so import needs a master key (see secret create-key).

All machines have the same login: the user of --ssh-user with the key of --ssh-key, or with the
SSH agent. A user other than root needs sudo or doas without a password. SSH has to be on the
port of --ssh-port on all of them, and the new plan has this port. Only the bastion can have
another one. A client that cannot be read is a comment in the inventory. If a server cannot be
read, import writes nothing.

--server and --node can be given several times. --node gives the SSH address of a node that is
not reached at the address that it has in the cluster. All servers of --server have to be of one
region: import each region alone.

The token is that of --token-file, else NORCA_TOKEN. It has to be a management token, because
each apply uses it. Without --ca-key nobody can add a node before the CA is replaced with
pki rotate-ca --lost-key. The key has to be one of ECDSA. Without --ca-cert the certificate is
that of the servers.

The directory of --out has to be new or empty. It is there as a whole or, after an error or an
interrupt, not at all. Differences between the nodes and the plan are no error.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("config") {
				return usageError{errors.New("import reads no plan, so --config has no meaning here. --out names the new directory")}
			}
			if err := flags.check(cmd); err != nil {
				return err
			}
			return runImport(cmd, &flags)
		},
	}
	fl := importCmd.Flags()
	fl.StringArrayVar(&flags.servers, "server", nil, "SSH address of a server of the cluster (repeatable)")
	fl.StringArrayVar(&flags.nodes, "node", nil, "SSH address of a node, as <name>=<address> (repeatable)")
	fl.StringVar(&flags.sshUser, "ssh-user", "root", "User of the login to all machines")
	fl.StringVar(&flags.sshKey, "ssh-key", "", "File with the private key of the login (default: the SSH agent)")
	fl.IntVar(&flags.sshPort, "ssh-port", defaultSSHPort, "Port of SSH on all machines but the bastion")
	fl.StringVar(&flags.bastion, "bastion", "", "Machine through which all others are reached, as [<user>@]<host>[:<port>]")
	fl.String("token-file", "", "File with the management token of the cluster (default: NORCA_TOKEN)")
	fl.StringVar(&flags.caCert, "ca-cert", "", "File with the certificate of the cluster CA (default: that of the servers)")
	fl.StringVar(&flags.caKey, "ca-key", "", "File with the private key of the cluster CA")
	fl.StringVar(&flags.out, "out", "", "Directory to write, new or empty")
	return importCmd
}

// check reads the values of the command line and the files that they name. Everything that can
// be wrong on this computer is known before the first connection.
func (f *importFlags) check(cmd *cobra.Command) (err error) {
	switch {
	case len(f.servers) == 0:
		return usageError{errors.New("--server is missing: give the address of a server of the cluster")}
	case f.out == "":
		return usageError{errors.New("--out is missing: name the directory to write")}
	case f.sshUser == "":
		return usageError{errors.New("--ssh-user names no user")}
	case f.sshPort < 1 || f.sshPort > 65535:
		return usageError{fmt.Errorf("--ssh-port %d is no port: give a number from 1 to 65535. The port of the bastion is a part of --bastion", f.sshPort)}
	}
	for i, s := range f.servers {
		if f.servers[i], err = checkAddress("--server", s); err != nil {
			return err
		}
	}
	f.addresses = map[string]string{}
	for _, n := range f.nodes {
		name, address, ok := strings.Cut(n, "=")
		if !ok || name == "" {
			return usageError{fmt.Errorf("--node %q is not <name>=<address>", n)}
		}
		address, err := checkAddress("--node", address)
		if err != nil {
			return err
		}
		if f.addresses[name] != "" {
			return usageError{fmt.Errorf("--node gives %s two addresses", name)}
		}
		f.addresses[name] = address
	}
	if err := f.login(cmd); err != nil {
		return err
	}

	if err := takeover.CheckDir(f.out); err != nil {
		return err
	}
	if f.vault, err = vaultIfAvailable(); err != nil {
		return err
	}
	if f.vault == nil {
		return fmt.Errorf("import writes all secrets of the cluster, and only encrypted: %w. `norca-deployer secret create-key` makes a key", crypto.ErrNoMasterKey)
	}
	if f.token, err = planToken(cmd, &config.DeploymentPlan{}, f.vault); err != nil {
		return err
	}
	if f.caCert != "" {
		if f.caCertData, err = os.ReadFile(f.caCert); err != nil {
			return fmt.Errorf("--ca-cert: %w", err)
		}
	}
	if f.caKey != "" {
		// The file can be encrypted, as that of the directory of another plan is.
		key, ok, err := state.At("", f.vault).ReadUserSecret(f.caKey)
		if err == nil && !ok {
			err = fmt.Errorf("%s not found", f.caKey)
		}
		if err != nil {
			return fmt.Errorf("--ca-key: %w", err)
		}
		f.caKeyData = []byte(key + "\n")
	}
	return nil
}

// checkAddress refuses what is no address of a machine alone. An address of IPv6 can be in brackets,
// and comes back without them.
func checkAddress(flag, address string) (string, error) {
	if _, _, err := net.SplitHostPort(address); err == nil {
		return "", usageError{fmt.Errorf("%s: %q has a port. Give the address alone, and the port with --ssh-port, which is one for all machines", flag, address)}
	}
	bare := address
	if strings.HasPrefix(address, "[") && strings.HasSuffix(address, "]") {
		if ip, err := netip.ParseAddr(address[1 : len(address)-1]); err == nil && ip.Is6() {
			bare = address[1 : len(address)-1]
		}
	}
	if bare == "" || strings.ContainsAny(bare, "/@ []") {
		return "", usageError{fmt.Errorf("%s: %q is no address", flag, address)}
	}
	return bare, nil
}

// login makes the connection of the new plan from the command line.
func (f *importFlags) login(cmd *cobra.Command) error {
	f.connection = config.ConnectionConfig{Mode: "ssh", SSHUser: f.sshUser, Become: f.sshUser != "root"}
	if cmd.Flags().Changed("ssh-key") && f.sshKey == "" {
		return usageError{errors.New("--ssh-key names no file")} // an empty variable of a script
	}
	if f.connection.SSHKeyPath = f.sshKey; f.sshKey == "" {
		f.connection.SSHAgent = true
	} else if !strings.HasPrefix(f.sshKey, "~") {
		// The plan is in another directory than the command.
		path, err := filepath.Abs(f.sshKey)
		if err != nil {
			return err
		}
		f.connection.SSHKeyPath = path
	}
	if f.sshPort != defaultSSHPort { // a plan has it without a word
		f.connection.SSHPort = f.sshPort
	}
	if f.bastion == "" {
		return nil
	}
	b := config.BastionConfig{Name: "bastion", SSHUser: f.sshUser, SSHKeyPath: f.connection.SSHKeyPath, SSHAgent: f.connection.SSHAgent, Host: f.bastion}
	if user, host, ok := strings.Cut(f.bastion, "@"); ok {
		b.SSHUser, b.Host = user, host
	}
	if host, port, err := net.SplitHostPort(b.Host); err == nil {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return usageError{fmt.Errorf("--bastion: %q is no port", port)}
		}
		b.Host, b.SSHPort = host, n
	}
	if b.SSHUser == "" || b.Host == "" || strings.ContainsAny(b.Host, "/@ ") {
		return usageError{fmt.Errorf("--bastion %q is not [<user>@]<host>[:<port>]", f.bastion)}
	}
	f.bastions, f.connection.Bastion = []config.BastionConfig{b}, &b.Name
	return nil
}

// runImport reads the cluster and writes the directory.
func runImport(cmd *cobra.Command, f *importFlags) error {
	out, stderr := cmd.OutOrStdout(), cmd.ErrOrStderr()
	ctx, stop := interruptReading(cmd.Context(), stderr)
	defer stop()
	interrupted := func() error {
		if ctx.Err() != nil {
			return fmt.Errorf("interrupted, and nothing was written: %w", ctx.Err())
		}
		return nil
	}

	cluster, knownHosts, err := f.read(ctx, stderr)
	if end := interrupted(); end != nil {
		return end
	}
	if err != nil {
		return err
	}
	// The servers say it themselves only until the others come in.
	if err := engine.RefuseInRestore(state.At(config.StateDirName, f.vault), cluster.Region); err != nil {
		return err
	}
	fmt.Fprintf(out, "Read the region %s: %s.\n", cluster.Region, counted(len(cluster.Nodes), "node"))
	res, err := takeover.Write(cluster, takeover.WriteOptions{
		Dir: f.out, Vault: f.vault, Token: f.token, CACert: f.caCertData, CAKey: f.caKeyData, KnownHosts: knownHosts,
		Proof:       func(file string) (string, error) { return compareWithPlan(ctx, file, f.vault, f.token) },
		Interrupted: interrupted,
	})
	if err != nil {
		return err
	}

	for _, name := range res.LeftOut {
		fmt.Fprintf(stderr, "[WARN] the client %s was not read, and is not in the plan\n", name)
	}
	if res.NoCAKey != "" {
		fmt.Fprintf(stderr, "[WARN] the key of the CA is missing (%s): no node can be added until `norca-deployer pki rotate-ca --lost-key`\n", res.NoCAKey)
	}
	if res.NoProof != "" {
		fmt.Fprintf(stderr, "[WARN] the nodes were not compared with the plan, or not all of them: %s\n", res.NoProof)
	}
	return writeText(out, func(w io.Writer) {
		if text := strings.TrimSpace(res.Proof); text != "" {
			lines := strings.Split(text, "\n")
			fmt.Fprintln(w, strings.ReplaceAll(lines[len(lines)-1], " above.", " in "+takeover.ReportFile+"."))
		}
		fmt.Fprintf(w, "Written to %s. Read %s before the first apply.\n", f.out, filepath.Join(f.out, takeover.ReportFile))
	})
}

// read reads the cluster. knownHosts are the host keys that nobody knew before.
func (f *importFlags) read(ctx context.Context, stderr io.Writer) (cluster *takeover.Cluster, knownHosts []byte, err error) {
	machines, warnings, err := engine.NewMachines(ctx, f.connection, f.bastions, f.servers)
	for _, w := range warnings {
		fmt.Fprintf(stderr, "[WARN] %s\n", w)
	}
	if err != nil {
		return nil, nil, err
	}
	defer machines.Close()
	cluster, err = takeover.Read(ctx, takeover.Options{
		Servers: f.servers, Connection: f.connection, Bastions: f.bastions, Nodes: f.addresses, Token: f.token,
	}, machines.Connect)
	if err != nil {
		return nil, nil, err
	}
	knownHosts, err = machines.KnownHosts()
	return cluster, knownHosts, err
}

// compareWithPlan is the output of plan for a file: what an apply would change. The nodes that
// were not compared are in the text, and the error is a fault of the plan or its files.
func compareWithPlan(ctx context.Context, file string, vault *crypto.Vault, token string) (string, error) {
	plan, err := config.LoadFromFile(file)
	if err != nil {
		return "", err
	}
	runner := engine.NewRunner(plan, vault)
	report, err := engine.InventoryReport(plan, vault)
	if err != nil {
		return "", err
	}
	preview, err := runner.Preview(ctx, token)
	read := newPlanReading(unknownStatus(plan), report, preview, runner.Notes(), err)
	if err != nil {
		return "", err
	}
	var text strings.Builder
	for _, w := range read.notes.Warnings {
		fmt.Fprintf(&text, "[WARN] %s\n", w)
	}
	planText{w: &text}.write(read)
	return text.String(), nil
}
