// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// restoreLimit is how long the first server may take to restore the state of the backup.
const restoreLimit = 2 * time.Hour

// keepLocal writes what the nodes get and this directory keeps, before the first of them has it.
func (s *restoreRun) keepLocal() error {
	r := s.r
	if err := s.retireOldCAs(); err != nil {
		return err
	}
	if err := errors.Join(r.savePKI(), r.saveLibvirtCA()); err != nil {
		return err
	}
	if err := r.loadGossipKey(); err != nil {
		return err
	}
	return r.recordAddresses(slices.Concat(s.masters, s.clients))
}

// retireOldCAs keeps the certificates of the CAs that the clients lose in certs/retired/, as the end
// of a rotation does. Their files are the last place with them, and step 11 writes these anew. A CA
// that the plan names is the user's, and no rotation keeps the one before it either.
func (s *restoreRun) retireOldCAs() error {
	if _, _, configured := caPaths(s.r.plan); configured {
		return nil
	}
	files := s.r.caRotationFiles()
	for _, ca := range s.oldCAs {
		path := files.retiredName(fingerprint(ca)) + ".pem"
		if !noLocalFile(path) {
			continue
		}
		if err := files.writeCert(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Raw})); err != nil {
			return fmt.Errorf("the certificate of the old cluster CA: %w", err)
		}
		s.r.printf("    The certificate of the old cluster CA is in %s\n", path)
	}
	return nil
}

// prepare writes everything to the servers and starts none. An agent that an earlier run of the
// restore started stops first: the preparation can change the firewall, and nobody else may reach
// its port then.
func (s *restoreRun) prepare(ctx context.Context) error {
	r := s.r
	if err := r.forgetEarlierCluster(); err != nil {
		return err
	}
	if s.first.wasRunning {
		r.printf("    [%s] stopping the agent of the last run\n", s.first.node.Host)
		if err := s.first.serviceManager().Stop(s.first.conn); err != nil {
			return fmt.Errorf("node [%s]: %w", s.first.node.Host, err)
		}
	}
	// A rule that the restore before this one left. Its file would stop this one.
	if r.openPorts(s.masters); collect(s.masters) != nil {
		return collect(s.masters)
	}
	// The packages of the plan can bring the program that closes the port, so it can fail here.
	if err := s.closePort(); err != nil && !errors.Is(err, firewall.ErrPortNotClosed) {
		return err
	}
	for _, t := range s.masters {
		t.notAtBoot, t.restoreFirst = true, t == s.first
	}
	r.prepareAll(ctx, s.masters)
	if err := collect(s.masters); err != nil {
		return fmt.Errorf("no server was started: %w", err)
	}
	if err := s.noOldState(); err != nil {
		return fmt.Errorf("no server was started: %w", err)
	}
	return s.sameProgram(ctx)
}

// closePort closes the RPC port of the first server. When the node cannot do it, its file says
// all the same which restore the server belongs to.
func (s *restoreRun) closePort() error {
	t, port := s.first, s.r.plan.Network.Ports.RPC
	fail := func(err error) error {
		if err != nil {
			err = fmt.Errorf("node [%s]: %w", t.node.Host, err)
		}
		return err
	}
	if s.o.RPCPortClosed {
		_, err := firewall.NotePort(t.conn, t.isWindows(), port, s.restoreID())
		return fail(err)
	}
	err := firewall.ClosePort(t.conn, t.isWindows(), port, s.restoreID())
	if errors.Is(err, firewall.ErrPortNotClosed) {
		if _, noteErr := firewall.NotePort(t.conn, t.isWindows(), port, s.restoreID()); noteErr != nil {
			return fail(noteErr)
		}
	}
	return fail(err)
}

// sameProgram compares the norca program of this machine with the one of the servers, when the
// plan does not say which version that is.
func (s *restoreRun) sameProgram(ctx context.Context) error {
	source := s.r.plan.Release.Source
	if source != config.ReleaseHostPackage && source != config.ReleaseLocalPath {
		return nil // the checksums of the release did it
	}
	here, err := s.r.tools.version(ctx, s.tool)
	if err != nil {
		return err
	}
	out, err := s.first.cli(s.r, "").run(reads, []string{"version"}, nil)
	if err != nil {
		return fmt.Errorf("node [%s]: the version of its norca program: %w", s.first.node.Host, err)
	}
	if there := norcaVersion(out); !sameVersion(here, there) {
		return fmt.Errorf("the norca program of this machine is %s, and the one of the server %s is %q. Give one of the same version with --norca-binary (no server was started)",
			here, config.NodeKey(s.first.node), printable(there, ""))
	}
	return nil
}

// startFirst starts the first server as a cluster of its own.
func (s *restoreRun) startFirst(context.Context) error {
	r, t := s.r, s.first
	if err := s.closePort(); errors.Is(err, firewall.ErrPortNotClosed) {
		return fmt.Errorf("%w. No server was started. Close the port %d of this server for every other machine in another way, "+
			"such as the firewall of the network, and run the restore again with --rpc-port-closed", err, r.plan.Network.Ports.RPC)
	} else if err != nil {
		return fmt.Errorf("%w (no server was started)", err)
	}
	if !s.o.RPCPortClosed {
		r.printf("    [%s] no other machine reaches the port %d until step %d\n", t.node.Host, r.plan.Network.Ports.RPC, stepOpen)
	}
	if _, err := r.restartServer(t, []*target{t}, nil); err != nil {
		return err
	}
	if err := r.waitHealthy(t, 1); err != nil {
		return err
	}
	r.restartDone(t)
	return nil
}

// get asks the API of the first server with the management token. When secret is true, the answer
// can have the value of a secret, and no error shows a part of it.
func (s *restoreRun) get(path string, secret bool, res any) (status int, err error) {
	status, body, err := s.first.cli(s.r, s.token).api(reads, http.MethodGet, path, nil)
	switch {
	case secret && err != nil:
		return 0, errors.New("the server gave no answer")
	case err != nil:
		return 0, err
	case status == http.StatusOK:
		if err = json.Unmarshal([]byte(body), res); err != nil && secret {
			err = errors.New("the answer cannot be read")
		}
		return status, err
	}
	return status, fmt.Errorf("%d: %s", status, printable(strings.TrimSpace(body), ""))
}

// ownToken is what the first server knows of the management token, nil when it does not know it.
type ownToken struct{ AccessorID, Type string }

func (s *restoreRun) askToken() (*ownToken, error) {
	var res *ownToken
	err := s.r.waitFor("an answer whether the first server knows the management token", func() (bool, string) {
		t := &ownToken{}
		_, err := s.get(selfPath, false, t)
		switch {
		case err == nil && t.AccessorID != "":
			res = t
			return true, ""
		case err == nil:
			return false, "the answer has no accessor"
		case strings.Contains(err.Error(), "ACL token not found"), strings.Contains(err.Error(), "ACL token expired"):
			return true, ""
		}
		return false, err.Error()
	})
	return res, err
}

var errOtherToken = errors.New("the ACLs of the first server were bootstrapped with another token than this one. " +
	"If an earlier run had another --token-file, give the same one")

// bootstrap makes the management token of the old cluster the one of the new server, so that the
// token stays right when the state of the backup replaces the ACLs.
func (s *restoreRun) bootstrap(context.Context) error {
	r := s.r
	if s.token == "" {
		r.printf("    The plan has no ACLs (skipped)\n")
		return nil
	}
	// Through the node, not through a port of this machine: whoever comes first gets the ACLs.
	done, err := r.bootstrapACL(s.first, s.token)
	if err != nil {
		return err
	}
	known, err := s.askToken()
	if err != nil {
		return err
	}
	if known == nil {
		if done {
			return errors.New("the first server does not know the token of its bootstrap")
		}
		return errOtherToken
	}
	s.st.Accessor = known.AccessorID
	r.printf("    [OK] The ACLs have the management token of the old cluster\n")
	return r.store.SaveRestore(s.st)
}

// serverSeal is the seal of the first server and of its secret store.
type serverSeal struct {
	Sealed, Initialized                                                           bool
	SecretCoreInitialized, SecretCoreSealed, SecretCoreActive, SecretCoreRecovery bool
}

func (s *restoreRun) askSeal() (seal serverSeal, rewraps bool, err error) {
	var res struct {
		Config  *struct{ Rewrap *struct{ ID string } }
		Servers []serverSeal
	}
	if _, err := s.get(sealPath, false, &res); err != nil {
		return seal, false, err
	}
	if len(res.Servers) != 1 {
		return seal, false, fmt.Errorf("the answer about the seal has %d servers, not one", len(res.Servers))
	}
	return res.Servers[0], res.Config != nil && res.Config.Rewrap != nil, nil
}

// seal waits until the holders of the shares opened the keyring of the first server. Its first
// shares are new ones. The deployer never sees a share.
func (s *restoreRun) seal(ctx context.Context) error {
	r := s.r
	if r.plan.Keyring == nil || r.plan.Keyring.Seal != config.KeyringSealShares {
		r.printf("    The plan has no seal with shares (skipped)\n")
		return nil
	}
	said, deadline := "", time.Now().Add(r.timeout(0))
	for {
		seal, rewraps, err := s.askSeal()
		text := ""
		switch {
		case err != nil:
			if time.Now().After(deadline) {
				return fmt.Errorf("nobody can tell whether the first server is sealed: %w", err)
			}
		case !seal.Initialized || rewraps:
			text = "It has no unseal shares yet. Make new ones, and give them to their holders:\n" + s.norcaByHand("operator keyring rewrap -to shares")
		case seal.Sealed:
			text = "It is sealed. The holders of the shares of this new server open it, each with one share:\n" + s.norcaByHand("operator unseal")
		default:
			r.printf("    [OK] [%s] unsealed\n", s.first.node.Host)
			return nil
		}
		if err == nil {
			deadline = time.Now().Add(r.timeout(0)) // people can take long
		}
		if text != "" && text != said {
			said = text
			r.printf("    [%s] %s\n    Waiting...\n", s.first.node.Host, text)
		}
		if err := sleep(ctx, healthPollInterval); err != nil {
			return interrupted(ctx, "the first server was unsealed")
		}
	}
}

// restored says whether the first server has the state of the backup already, and whether our token
// may restore it once more. A run can end between that and its record.
func (s *restoreRun) restored() (past, allowed bool, err error) {
	if s.token != "" {
		known, err := s.askToken()
		if err != nil {
			return false, false, err
		}
		if known == nil && s.begun < stepRestore {
			return false, false, errOtherToken
		}
		// The state of the backup has the token with the accessor of the old cluster, or not at all.
		return known == nil || known.AccessorID != s.st.Accessor, known != nil && known.Type == "management", nil
	}
	var jobs []struct{}
	if _, err := s.get("/v1/jobs?namespace=*", false, &jobs); err != nil {
		return false, false, fmt.Errorf("the jobs of the first server: %w", err)
	}
	return len(jobs) > 0, true, nil // nobody could run one there
}

// notWhole are the warnings of the norca program that a part of the backup is not in the server.
// Both parts need the keyring of the backup.
var notWhole = []string{"The Consul KV was not restored", "The secret store of the backup could not be re-wrapped"}

func (s *restoreRun) warn(warnings []string) {
	for _, w := range warnings {
		s.r.printf("    [WARN] %s\n", w)
	}
}

// restore has the norca program of this machine write the backup into the first server.
//
// An interrupt does not end this call: the server would go on alone, and nobody could tell how
// far it came.
func (s *restoreRun) restore(context.Context) error {
	r := s.r
	past, allowed, err := s.restored()
	if err != nil {
		return err
	}
	from := fileURL(s.copyFile(copyDir))
	from.Path += "/" + backupFolder(s.st.Backup)
	args := s.backupArgs(from)
	if past {
		if !allowed {
			r.printf("    The first server has the state of the backup already\n")
			return nil // the next step asks for the token too, and explains it
		}
		// The norca program writes other parts before and after the state, and nobody knows whether
		// these are there. The state is the same one again, and nobody could change it in between.
		r.printf("    The first server has the state of the backup already. The backup goes into it once more, to be sure of all its parts\n")
		args = append(args, "-force")
	}

	ctx, cancel := context.WithTimeout(r.abortCtx(), restoreLimit)
	defer cancel()
	local, stop, err := r.tools.forward(ctx, s.first.conn, s.apiAddress())
	if err != nil {
		return fmt.Errorf("the API of the first server: %w", err)
	}
	defer stop()
	out, warnings, err := r.tools.call(ctx, s.tool, s.access(local), args...)
	for line := range strings.Lines(out) {
		r.printf("    | %s\n", printable(strings.TrimRight(line, "\r\n"), ""))
	}
	if err != nil && ctx.Err() == nil {
		// The program sees only a connection that ends, and not why.
		if _, stop, lost := r.tools.forward(ctx, s.first.conn, s.apiAddress()); lost != nil {
			err = fmt.Errorf("%w (%w)", err, lost)
		} else {
			stop()
		}
	}
	s.warn(warnings)
	if err != nil {
		return err
	}
	missing := slices.IndexFunc(warnings, func(w string) bool {
		return slices.ContainsFunc(notWhole, func(n string) bool { return strings.HasPrefix(w, n) })
	})
	again := missing >= 0 && s.backup.HasKeyring && !s.st.Repeated
	s.st.Warnings, s.st.Repeated = warnings, s.st.Repeated || again
	if err := r.store.SaveRestore(s.st); err != nil {
		return err
	}
	if again {
		return fmt.Errorf("the state of the backup is in the first server, but a part of the backup is not. %s\n"+
			"The next run restores the backup once more. If this part fails again, the restore goes on without it", warnings[missing])
	}
	return nil
}

// access is how the norca program of this machine reaches the first server at a local address.
func (s *restoreRun) access(local string) toolAccess {
	p := s.r.plan
	a := toolAccess{Addr: "http://" + local, Token: s.token, Region: p.Metadata.Region, noStore: true}
	if p.Security.TLSEnabled {
		a.Addr, a.ServerName = "https://"+local, "server."+p.Metadata.Region+".norca"
		a.CACert, _, _ = caPaths(p)
		if p.Security.VerifyHTTPSClient {
			for _, c := range s.r.localClientCerts() {
				a.ClientCert, a.ClientKey = c.certPath, c.keyPath // the last one is that of the operator
			}
		}
	}
	return a
}

// norcaByHand is a command of norca that a person runs on another machine against the first server. Its
// files are those of this machine. The token is not in it, as a list of processes shows the arguments.
func (s *restoreRun) norcaByHand(command string, args ...string) string {
	host := s.first.node.Host
	if host == "" || strings.EqualFold(s.first.node.Connection.Mode, "local") {
		host = s.first.node.Address()
	}
	a := s.access(net.JoinHostPort(host, strconv.Itoa(s.r.plan.Network.Ports.HTTP)))
	words := []string{"norca", command, "-address=" + a.Addr, "-region=" + a.Region}
	for _, f := range [][2]string{{"-ca-cert=", a.CACert}, {"-tls-server-name=", a.ServerName}, {"-client-cert=", a.ClientCert}, {"-client-key=", a.ClientKey}} {
		switch {
		case f[1] == "":
		case strings.Contains(f[1], " "):
			words = append(words, f[0]+`"`+f[1]+`"`)
		default:
			words = append(words, f[0]+f[1])
		}
	}
	res := "        " + strings.Join(append(words, args...), " ")
	if a.Token != "" {
		res += "\n    Before that, put the management token of the old cluster into the environment variable NORCA_TOKEN"
	}
	return res
}

// keepToken makes the token of --token-file the one of the state directory, now that the cluster
// knows it.
func (s *restoreRun) keepToken() error {
	file := s.r.plan.ResolveLocalPath(s.r.plan.Security.ACL.ManagementTokenOutput)
	plain, err := s.r.store.WriteSecret(file, s.token)
	if err != nil {
		return fmt.Errorf("the management token of --token-file is not kept: %w", err)
	}
	how := "encrypted"
	if plain {
		how = "UNENCRYPTED (create a master key with 'secret create-key')"
	}
	s.r.printf("    The management token of --token-file is kept in %s, %s\n", file, how)
	return nil
}

// openCluster lets the others in. From here on the state is the one of the backup, and a client
// that comes back is right.
func (s *restoreRun) openCluster(ctx context.Context) error {
	r, first := s.r, s.first
	if _, err := firewall.OpenPort(first.conn, first.isWindows()); err != nil {
		return fmt.Errorf("node [%s]: %w", first.node.Host, err)
	}
	if s.o.RPCPortClosed {
		r.printf("    [%s] The state of the backup is there. Open the port %d of this server for the other machines again now: the other servers wait for it\n",
			first.node.Host, r.plan.Network.Ports.RPC)
	} else {
		r.printf("    [%s] every machine reaches the port %d again\n", first.node.Host, r.plan.Network.Ports.RPC)
	}
	for i, t := range s.masters {
		s.masters[i] = &target{node: t.node, isMaster: true, paths: t.paths, conn: t.conn, facts: t.facts, drivers: t.drivers, libvirtRecord: t.libvirtRecord, vm: t.vm}
		if t == first {
			s.first = s.masters[i]
		}
	}
	first = s.first
	// The preparation of step 3 can have made the file systems, and what it decided is done.
	if err := s.disksAgain(); err != nil {
		return err
	}
	r.prepareAll(ctx, s.masters)
	if err := collect(s.masters); err != nil {
		return err
	}
	if !first.wasRunning {
		// Only this one is sure to have the state. The others find the cluster in it.
		r.printf("    [%s] not running: starting it before the others\n", first.node.Host)
		if _, err := r.restartServer(first, []*target{first}, nil); err != nil {
			return err
		}
		first.wasRunning, first.changed = true, false
	}
	restartErr := r.restartMasters(ctx, s.masters)
	if restartErr == nil {
		r.endServerLogins(s.masters)
	}
	return errors.Join(restartErr, r.recordInstalled(s.masters, config.RoleMaster))
}

// prepareClients gives the clients their files. One whose agent runs and is right already came
// back alone.
func (s *restoreRun) prepareClients(ctx context.Context) error {
	r := s.r
	if len(s.clients) == 0 {
		r.printf("    No client to prepare (skipped)\n")
		return nil
	}
	r.prepareAll(ctx, s.clients)
	err := r.restartClients(ctx, s.clients)
	if err = cmp.Or(r.recordClients(s.clients, err), err); err != nil {
		return err
	}
	return s.followClients(ctx)
}

// end is the last step: the restore is over, and an apply may run again.
func (s *restoreRun) end(context.Context) error {
	r := s.r
	s.report()
	if err := r.store.EndRestore(s.st); err != nil {
		return err
	}
	r.printf("\n[SUCCESS] The region %s has the state of the backup %s, taken on %s.\n", s.st.Region, s.st.Backup,
		s.st.BackupTime.UTC().Format("2006-01-02 15:04 MST"))
	r.printf("%s", s.goesOn())
	return nil
}
