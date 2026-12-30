// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/artifacts"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/crypto"
	"github.com/bacanoo-io/norca-deployer/internal/host"
	"github.com/bacanoo-io/norca-deployer/internal/platform"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
	"github.com/bacanoo-io/norca-deployer/internal/platform/packages"
	"github.com/bacanoo-io/norca-deployer/internal/platform/programs"
	"github.com/bacanoo-io/norca-deployer/internal/platform/scripts"
	"github.com/bacanoo-io/norca-deployer/internal/platform/step"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/platform/windowsdir"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// certMinValidity is the remaining validity below which a node certificate
// is renewed.
const certMinValidity = 30 * 24 * time.Hour

// healthPollInterval is the wait between health checks.
var healthPollInterval = 3 * time.Second

// Runner manages the idempotent execution of deployment tasks across the inventory.
type Runner struct {
	plan      *config.DeploymentPlan
	vault     *crypto.Vault
	ca        *pki.CertificateAuthority
	store     *state.Store
	artifacts *artifacts.Resolver
	gossipKey string
	// consulToken is the Consul ACL token of the agents (plan.consul).
	consulToken string
	// admissionFiles are the files of the admission webhooks, read once
	// for every server.
	admissionFiles []admissionFile
	// backupSigning are the keys of backup.signing, read once too.
	backupSigning backupSigning
	// dockerAuth are the credentials files of the docker drivers by their
	// name in the plan, read once too.
	dockerAuth map[string][]byte
	// backupStores are the logins and the CAs of the backup destinations, read once too.
	backupStores backupStores
	// trustDomain is the SPIFFE trust domain (nil without SPIFFE).
	trustDomain *url.URL
	// newCA: the local state had no CA, so this apply made one (loadPKI). A run
	// that only reads makes none: ca is nil then.
	newCA bool
	// rotation is the rotation of the CA in certs/, nil without one. caSet is what its step
	// gives the nodes, nil also when the plan uses another CA (loadRotatingCA).
	rotation *caRotation
	caSet    *caSet
	// caProgress is how far the nodes of this region are, and caJoined says that its file is there.
	caProgress *caRegion
	caJoined   bool
	// caMachines is what an apply or a plan knows of the machines outside the plan, nil when
	// it did not ask.
	caMachines *caMachines
	// caStepChanged: this pass changed the step of the rotation. caBusy: it could not, because of
	// another apply. caGoesOn: the next pass does the next step (Apply).
	caStepChanged, caBusy, caGoesOn bool
	// ConfirmCAStep is the step of a rotation of the cluster CA of which the user says that the
	// machines followed which the deployer cannot place, "" for none.
	ConfirmCAStep string
	// ReplaceMachines has node scaling replace its machines from before the step of a rotation of
	// the cluster CA.
	ReplaceMachines bool
	// AfterRestore has an apply after a restore run the Rigger stack of the plan again.
	AfterRestore bool
	// caUnlock gives back the lock of the CA that an apply shares until its end (holdCA).
	caUnlock func()
	// caDisk are the changes of a rotation on the disk, nil for the real ones (replaced in tests).
	caDisk caDisk
	// certsCheckedAt is when checkCAKey looked at the certificates because
	// the CA has no key. Zero with the key. Read-only while the nodes are
	// prepared in parallel.
	certsCheckedAt time.Time
	// firstCertEnd is the certificate that ends first, in a rotation that cannot issue another one.
	// certEndSaid: the run said that it ended.
	firstCertEnd *certEnd
	certEndSaid  bool
	// libvirtCA is the CA of the VM hosts' certificates of the region, set
	// with migration on (loadLibvirtCA); newLibvirtCA: this apply made it,
	// saveLibvirtCA writes it. A run that only reads makes none, as newCA.
	libvirtCA    *pki.CertificateAuthority
	newLibvirtCA bool
	// libvirtAddrs are the migration addresses of the VM hosts by
	// config.NodeKey, resolved once before the nodes are prepared
	// (resolveMigrationAddresses): the certificates and the firewall
	// sources of every VM host come from it. Read-only while the nodes
	// are prepared in parallel.
	libvirtAddrs map[string]string
	// libvirtPending are the records, by config.NodeKey, of the nodes whose
	// libvirt removal waits for its restart (the listener is still in the
	// record) as the probe found them: their peers keep allowing them
	// meanwhile. Read-only while the nodes are prepared in parallel.
	libvirtPending map[string]*libvirt.Record
	// libvirtLeaving are the nodes that a limited run leaves out and whose libvirt removal can
	// be open, by config.NodeKey, with their address in the list of installed nodes. Only set
	// if a rule of the run has their address.
	libvirtLeaving map[string]string
	// addrs are the addresses of the nodes whose plan names a network card
	// (resolveAddresses). Read-only while the nodes are prepared in parallel.
	addrs foundAddresses
	// startsAnew: the servers run, and none of them belongs to a cluster (checkFirstInstall).
	startsAnew bool
	// warned are the warnings that firstWarning gave.
	warned   map[string]bool
	warnedMu sync.Mutex

	// installed is the list of nodes installed by earlier applies, and
	// decom the resolved inventory.decommission entries.
	installed *state.Installed
	// installedMu guards installed while the nodes are prepared in
	// parallel.
	installedMu sync.Mutex
	decom       []*config.DecommissionNode
	unlisted    []*config.DecommissionNode // the entries of nodes that the installed list does not have

	// bastions are the sessions with the bastions of the plan.
	bastions bastions

	// connecting are the limits for the connections of the nodes that the run only reads.
	connecting connectLimits

	// leftOutConns are the connections of the nodes that an apply is not about
	// (connectLeftOut).
	leftOutConns map[*config.NodeConfig]connector.Connector
	leftOutMu    sync.Mutex

	// faults are the logins that cannot work, of a status and of a check of
	// the daemon (noteLogins). Read-only when the nodes are connected.
	faults loginFaults

	// Out receives what the runner says; nil is the standard output.
	Out   io.Writer
	outMu sync.Mutex

	// connect opens the connection to a node (replaced in tests).
	connect func(*config.NodeConfig) (connector.Connector, error)

	// tools are for a restore only, and restoring says that this run is one. acceptHostKeys are the
	// nodes that were built again.
	tools          restoreTools
	restoring      bool
	acceptHostKeys []string

	// Selection are the nodes that the run is limited to (--limit), nil for all of them.
	Selection *Selection
	// givenToken is the token that Preview got for its requests, "" for the management token
	// that is stored.
	givenToken string

	// AcceptRelease lets a limited run go on when nobody can tell whether its clients get a
	// newer Norca than the servers run (--yes).
	AcceptRelease bool

	// StartStoppedCluster lets an apply start the servers of a cluster that all stopped, which
	// keeps the records of what was written to it (--start-stopped-cluster).
	StartStoppedCluster bool

	// ForceRestart restarts every agent, even when nothing changed.
	ForceRestart bool

	// Adopt has the servers take over, in the stages of the rigger stack
	// and of the workbook, the releases another stack or manager owns and
	// the objects that exist and no release owns (--adopt): for this apply
	// only, never kept.
	Adopt bool

	// Abort ends at once what is in progress: the commands on the nodes, the
	// downloads and the waits (the second interrupt). nil: never. The context
	// of Apply is the gentle one: it is looked at between the steps, so that
	// the step in progress, a node being restarted, is finished.
	Abort context.Context

	// ReadAtOnce is how many nodes a run that only reads talks to at the same
	// time; 0 is 20. An apply talks to all.
	ReadAtOnce int

	// FullDiff makes a run that only reads show all lines of a file that
	// differ, and not only the first ones.
	FullDiff bool

	// PlanStacks makes a run that only reads send a Rigger stack that changed to
	// the servers, which plan it: so the user sees what happens to its releases.
	// It is on for the command plan and off for the daemon, which asks often: the
	// servers change and store nothing, but their audit log and their events have
	// each secret of the stack that they read. Without it a plan says that the
	// stack changed, and why.
	PlanStacks bool

	// check is set in the run of a NodeChecker.
	check *nodeCheckRun

	// reading is set in a run that only reads (openReadOnly).
	reading *reading
}

func (r *Runner) abortCtx() context.Context {
	if r.reading != nil {
		return r.reading.ctx
	}
	if r.Abort == nil {
		return context.Background()
	}
	return r.Abort
}

// sleep waits for d or until ctx is done.
func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// interrupted is the error of an apply that stopped between two steps.
func interrupted(ctx context.Context, before string) error {
	return fmt.Errorf("interrupted before %s: %w", before, ctx.Err())
}

// NewRunner creates a new Runner instance.
func NewRunner(plan *config.DeploymentPlan, vault *crypto.Vault) *Runner {
	r := &Runner{
		plan:  plan,
		vault: vault,
	}
	r.connect = r.createConnector
	r.tools = restoreTools{r.norcaTool, r.toolVersion, r.runTool, connector.Forward, missingMount}
	return r
}

// target is one node during an apply.
type target struct {
	node     *config.NodeConfig
	isMaster bool
	// leftOut: the run is limited to other nodes. A server is connected all the same, only to
	// read it.
	leftOut bool
	paths   *storage.ResolvedPaths
	conn    connector.Connector
	// facts are what the probe found on the node (with the overrides of
	// the plan) and drivers the drivers they choose; set when the node is
	// connected.
	facts   *host.Facts
	drivers *platform.Drivers
	// agent is what the agent of a client uses that somebody joined by hand, nil for a node.
	agent *joinedAgent

	// conf is the norca.hcl that this run writes.
	conf    string
	changed bool // binary, certificates, configuration or service changed
	// reasons are what changed, in words, for a plan.
	reasons []string
	// markerWritten: the restart marker is on the node (restartMarker).
	markerWritten bool
	// openRestart: the marker is from an earlier apply (loadRestartMarker, readOpenRestarts).
	openRestart bool
	// closed is the port of a server that a restore closed (checkRestores).
	closed *firewall.Closed
	// notAtBoot: the agent does not start with the machine. restoreFirst: the server gets the state
	// of a backup, alone. Both are only for a restore, until the cluster is open.
	notAtBoot, restoreFirst bool
	// settled: the agent runs what this apply wrote and was healthy
	// (restarted and checked, or running and unchanged).
	settled bool
	// clientID and serverID are the IDs that its agent has then, "" for none.
	clientID, serverID string
	// cas are the certificates of the CA file, caLevel is how far they are in a rotation, and
	// older says that the step cannot use them (compareCAs). behind is a server whose agent runs
	// with such ones, also when the file is new already.
	cas     []*x509.Certificate
	caLevel caLevel
	older   bool
	behind  bool
	// wrote: a step of the apply changed something on the node (a file,
	// a directory, a package), for the SELinux labels.
	wrote      bool
	wasRunning bool
	// leaves is the entry of a node that the plan decommissions, in a run that only reads.
	// stops is why the decommission stops at it before it changes something.
	// machine is its connection, nil for one that is gone.
	leaves  *config.DecommissionNode
	stops   error
	machine *decomNode
	// silent: a run about clients found that this server does not answer (leaveSilent).
	silent bool
	// unknownRelease: checkClientRelease counted it as such a server.
	unknownRelease bool
	// saysRelease is the release that the agent of a server which is left out says it runs, ""
	// when the run did not ask it.
	saysRelease string
	// lost: the connection broke while a run that only reads compared the node.
	lost bool
	// compared: such a run is done with the node.
	compared bool
	// certEnd is the end of the certificate of the agent, when such a run read it.
	certEnd time.Time
	err     error

	// programs are the programs of the node (resolvePrograms).
	programs []programs.Program

	// hostDNSSources is the docker0 subnet whose containers ask the DNS
	// stub of the node (consul.dns_forwarding.docker), for the firewall.
	hostDNSSources []string
	// hostDNSPending is what brings docker0 to the node, in a preview that
	// cannot know its subnet yet.
	hostDNSPending string

	// libvirtVer is {libvirt, QEMU} as major.minor, read with migration
	// on (libvirtVersions); zero when not read.
	libvirtVer [2]string
	// libvirtRecord is the libvirt record the probe found on a Linux node
	// (libvirt.RecordPath); nil when it has none. A node with a record
	// that the block no longer sets up for migration gets the removal.
	libvirtRecord *libvirt.Record
	// storage are the file systems of a Linux node that the probe found, and what
	// checkStorage decided about them.
	storage *nodeStorage
	// storageErr is why they could not be read on a node that answers. In an apply it is in err too.
	storageErr error
	// vm is what the probe found of the VM driver on a Linux node: the pools of the last
	// apply and the directories of all pools.
	vm *nodeVM
}

// restartFor notes a change that needs the agent restarted, and what it is.
func (t *target) restartFor(changed bool, what string) {
	if !changed {
		return
	}
	t.changed = true
	if !slices.Contains(t.reasons, what) {
		t.reasons = append(t.reasons, what)
	}
}

func (t *target) isWindows() bool { return strings.ToLower(t.node.Platform) == "windows" }

// scriptTarget is the node for the scripts of the plan, which say to out what
// they do.
func (t *target) scriptTarget(out io.Writer) scripts.Target {
	st := scripts.Target{Node: t.node, IsMaster: t.isMaster, Out: out}
	if t.facts != nil {
		st.Family = string(t.facts.Family)
	}
	for _, p := range t.programs {
		if st.Programs == nil {
			st.Programs = map[string]string{}
		}
		st.Programs[p.Name] = p.SHA256
	}
	return st
}

// needsClient reports whether the node runs the client (clients and masters
// with client settings).
func (t *target) needsClient() bool { return !t.isMaster || t.node.ClientSettings != nil }

// configFile is the path of the configuration of the agent.
func (t *target) configFile() string { return joinPath(t.paths, t.paths.ConfigDir, "norca.hcl") }

func (t *target) cli(r *Runner, token string) *remoteCLI {
	return &remoteCLI{conn: t.conn, plan: r.plan, node: t.node, paths: t.paths, isMaster: t.isMaster, token: token, agent: t.agent}
}

// applyOnce goes through the whole plan. In a rotation of the cluster CA it does one step.
func (r *Runner) applyOnce(ctx context.Context) error {
	r.printf("==> [1/5] Preparing Security, PKI and artifacts...\n")
	store, err := state.Open(r.plan, r.vault)
	if err != nil {
		return err
	}
	r.store = store
	store.Out = r.out()
	if err := r.refuseInRestore(); err != nil {
		return err
	}
	if err := r.holdCA(ctx); err != nil {
		return err
	}
	defer r.releaseCA()
	if err := r.loadLocal(); err != nil {
		return err
	}
	if err := r.refuseLimited(); err != nil {
		return err
	}
	if err := r.newLogins(ctx); err != nil {
		return fmt.Errorf("SSH login (nothing was changed): %w", err)
	}

	masters := r.targets(r.plan.Inventory.Masters, true)
	clients := takingPart(r.targets(r.plan.Inventory.Clients, false))
	// After the connections of the nodes, which go through the bastions.
	defer r.bastions.close()
	defer r.closeLeftOut()
	defer closeAll(masters)
	defer closeAll(clients)

	// Every node is connected and probed before the first change: the
	// checks of the plan that need the facts of the nodes run here.
	r.printf("    Connecting to the nodes and detecting their hosts (%d nodes)...\n", len(masters)+len(clients))
	all := append(append([]*target{}, masters...), clients...)
	r.openBastions(ctx)
	r.probeAll(ctx, all)
	for _, check := range r.checksBeforeChange(ctx, masters, all) {
		if err := check(); err != nil {
			return err
		}
	}
	// Some disks can be judged only with packages that the node lacks. After this
	// every disk of every node is decided about.
	if err := r.storageTools(ctx, all); err != nil {
		return err
	}
	if err := r.planRotation(ctx, all); err != nil {
		return err
	}
	if err := r.savePKI(); err != nil {
		return fmt.Errorf("PKI initialization error: %w", err)
	}
	if err := r.saveLibvirtCA(); err != nil {
		return fmt.Errorf("libvirt CA (nothing was changed): %w", err)
	}
	if err := r.loadGossipKey(); err != nil {
		return err
	}

	// A limited run changes only the nodes of its selection. It has the other servers too, to
	// decide about the cluster. It gives no other node the addresses that it found, so they
	// come into the list with the nodes that are done.
	var news othersNews
	if err := r.noteDisks(all); err != nil {
		return err
	}
	if r.Selection != nil {
		news = r.newToOthers(takingPart(all))
	} else if err := r.recordAddresses(all); err != nil {
		return err
	}
	if servers := takingPart(masters); len(servers) > 0 {
		r.printf("==> [2/5] Provisioning Master (Server) nodes (%d nodes)...\n", len(servers))
		r.prepareAll(ctx, servers)
		r.openPorts(servers)
		if err := collect(masters); err != nil {
			return fmt.Errorf("master node provisioning failed (no agent was restarted): %w", err)
		}
		r.warnServerReleases(masters)

		if ctx.Err() != nil {
			return interrupted(ctx, "the restart of the servers (nothing was restarted)")
		}
		r.printf("==> [3/5] Rolling restart of Master nodes...\n")
		r.findReturned(masters)
		restartErr := r.restartMasters(ctx, masters)
		// The servers that were healthy are recorded also when the rollout
		// stopped at another one.
		if err := errors.Join(r.recordInstalled(masters, config.RoleMaster), r.recordRotation(masters)); err != nil {
			return errors.Join(restartErr, err)
		}
		if restartErr != nil {
			return restartErr
		}
		r.endServerLogins(servers)
	} else {
		r.printf("==> [2/5] No server is selected (skipped).\n==> [3/5] No server is selected (skipped).\n")
	}

	var clientErr error
	switch {
	case len(clients) > 0:
		r.printf("==> [4/5] Provisioning Client (Worker) nodes (%d nodes)...\n", len(clients))
		r.prepareAll(ctx, clients)
		clientErr = r.restartClients(ctx, clients)
		if err := r.recordClients(clients, clientErr); err != nil {
			return err
		}
	case r.Selection != nil:
		r.printf("==> [4/5] No client is selected (skipped).\n")
	default:
		r.printf("==> [4/5] No dedicated client nodes configured (skipped).\n")
	}
	r.warnLibvirtVersions(all)

	var told []string
	if r.Selection != nil {
		told = r.endLimited(all, news)
	}
	if err := r.addressesKnown(all, told); err != nil {
		return withClientFailure(err, clientErr)
	}
	if r.Selection != nil {
		if err := r.interruptedAtEnd(ctx, clientErr); err != nil {
			return err
		}
	} else {
		if err := stopBeforePostCluster(ctx, clientErr); err != nil {
			return err
		}
		r.printf("==> [5/5] Post-Cluster phase (ACL, decommission, secrets, Rigger stack & GitOps)...\n")
		if err := r.postClusterTasks(ctx, masters[0]); err != nil {
			return postClusterFailed(err, clientErr)
		}
	}
	if err := r.endRotation(ctx, all, clientErr != nil); err != nil {
		return withClientFailure(err, clientErr)
	}

	if clientErr != nil {
		return fmt.Errorf("client node provisioning failed: %w", clientErr)
	}
	if r.caGoesOn {
		return nil
	}
	if r.Selection != nil {
		r.printf("\n[SUCCESS] The selected nodes are deployed: %s\n", fewNames(r.Selection.Names))
		return nil
	}
	r.printf("\n[SUCCESS] Norca cluster deployment completed successfully!\n")
	return nil
}

// loadLocal reads what the run needs from the machine of the deployer, into the
// runner: the list of installed nodes, the CAs and the secrets of the nodes.
func (r *Runner) loadLocal() error {
	if err := r.loadInventory(); err != nil {
		if r.reading == nil || r.installed == nil {
			return err
		}
		// The plan does not fit the list. The nodes that it has can be compared.
		r.reading.refuse(err)
	}
	r.artifacts = artifacts.NewResolver(r.plan, r.store.CacheDir())
	r.artifacts.SetLog(r.out())
	if r.reading != nil {
		r.artifacts.UseWorkDir(filepath.Join(r.reading.dir, "cache"))
	}
	if err := r.loadPKI(); err != nil {
		return fmt.Errorf("PKI initialization error: %w", err)
	}
	if err := r.loadLibvirtCA(); err != nil {
		return fmt.Errorf("libvirt CA (nothing was changed): %w", err)
	}
	if err := r.resolveConsulToken(); err != nil {
		return err
	}
	var err error
	if r.admissionFiles, err = resolveAdmissionFiles(r.plan, r.store); err != nil {
		return err
	}
	if r.backupSigning, err = resolveBackupSigning(r.plan, r.store); err != nil {
		return err
	}
	if r.backupStores, err = resolveBackupStores(r.plan, r.store, r.vault); err != nil {
		return err
	}
	r.dockerAuth, err = resolveDockerAuth(r.plan, r.store)
	return err
}

// loadGossipKey resolves the gossip key. The first apply makes it, and a run that
// only reads puts a mark in its place then.
func (r *Runner) loadGossipKey() error {
	key, err := r.store.GossipKey(r.plan.Security.GossipEncryptionKey)
	if r.reading != nil && errors.Is(err, state.ErrReadOnly) {
		r.reading.pending("the gossip key")
		key, err = firstApply, nil
	}
	if err != nil {
		return fmt.Errorf("gossip key: %w", err)
	}
	r.gossipKey = key
	return nil
}

// pendingToken notes the management token among what the first apply makes, in a run
// that only reads. A cluster that has a server got its token already, from somebody.
func (r *Runner) pendingToken(masters []*target) {
	acl := r.plan.Security.ACL
	if acl == nil || !acl.Enabled || !acl.AutoBootstrap ||
		slices.ContainsFunc(masters, func(t *target) bool { return t.wasRunning || r.isInstalled(t.node) }) {
		return
	}
	path := r.plan.ResolveLocalPath(acl.ManagementTokenOutput)
	if _, ok, err := r.store.ReadSecret(path); ok || err != nil {
		return
	}
	if _, err := r.store.PendingBootstrapSecret(path); errors.Is(err, state.ErrReadOnly) {
		r.reading.pending("the ACL management token")
	}
}

// unreadServers is the refusal for servers that cannot be read, before the first change.
func (r *Runner) unreadServers(err error) error {
	if r.reading != nil { // nobody tried to provision
		return fmt.Errorf("a server cannot be read, and an apply changes nothing then: %w", err)
	}
	return fmt.Errorf("master node provisioning failed (nothing was changed): %w", err)
}

// checksBeforeChange are the checks between the probe of the nodes and the first
// change, in their order. An apply stops at the first error. A run that only
// reads goes through all of them.
func (r *Runner) checksBeforeChange(ctx context.Context, masters, all []*target) []func() error {
	checks := []func() error{
		func() error {
			if err := collect(answeringMasters(masters)); err != nil {
				return r.unreadServers(err)
			}
			return nil
		},
		func() error { return r.checkRestores(masters) },
		func() error { return r.checkLimited(all) },
		// The addresses on the network cards that the plan names: the checks after
		// this one, and all files, need them.
		func() error { return r.resolveAddresses(masters, all) },
		func() error { return r.checkFacts(all) },
		// The migration addresses of every VM host before any node is
		// prepared: a node prepared early must know its peers prepared later.
		func() error { return r.resolveMigrationAddresses(all) },
		func() error { return r.resolveLeftOutAddresses(all) },
		// The CA, the gossip key and the bootstrap secret that a new cluster
		// gets are kept only once no node was found set up with another CA, and
		// no server with a gossip key that the deployer lacks.
		func() error { return r.checkClusterCA(all) },
		func() error { return r.checkGossipKey(all) },
		func() error {
			if r.signerOpen() {
				return nil // planRotation asks for the key
			}
			return r.checkCAKey(all)
		},
		func() error { return r.checkLibvirtCA(all) },
		func() error { return r.checkFullStart(all) },
		func() error { return r.checkMovedServers(ctx, all) },
		func() error { return r.checkStorage(all) },
		func() error { return r.checkVM(all) },
		func() error { return r.checkBackupStores(ctx, masters) },
		func() error {
			if err := r.resolveArtifacts(all); err != nil {
				return fmt.Errorf("artifacts (nothing was changed): %w", err)
			}
			return nil
		},
	}
	if r.Selection != nil && len(takingPart(masters)) == 0 {
		return r.checksWithoutSilent(masters, all, checks)
	}
	return checks
}

// stopBeforePostCluster is the end of an apply interrupted before the
// post-cluster phase, with the failure of the clients when a batch failed:
// the interrupt must not hide it. nil when there was no interrupt.
func stopBeforePostCluster(ctx context.Context, clientErr error) error {
	if ctx.Err() == nil {
		return nil
	}
	err := interrupted(ctx, "the post-cluster phase")
	if clientErr != nil {
		err = errors.Join(fmt.Errorf("client node provisioning failed: %w", clientErr), err)
	}
	return err
}

// interruptedAtEnd is stopBeforePostCluster of a limited run, which has nothing to do after its
// nodes: an interrupt during the last restart leaves none of them out.
func (r *Runner) interruptedAtEnd(ctx context.Context, clientErr error) error {
	switch err := ctx.Err(); {
	case err == nil || errors.Is(clientErr, err): // the failure of the clients says it already
		return nil
	case clientErr != nil:
		return withClientFailure(fmt.Errorf("interrupted: %w", err), clientErr)
	default:
		return fmt.Errorf("interrupted, but all selected nodes are deployed: %s: %w", fewNames(r.Selection.Names), err)
	}
}

// resolveArtifacts downloads (or reads) and verifies the Norca binary, the
// CNI archive and the programs of the connected nodes, before the first
// change on a node: a wrong release.version, a checksum mismatch or no
// network stops the apply here. The resolver keeps the results for the
// steps of the nodes.
func (r *Runner) resolveArtifacts(ts []*target) error {
	cni := r.plan.CNI != nil && r.plan.CNI.Install != nil && *r.plan.CNI.Install
	for _, t := range ts {
		if t.err != nil || t.leftOut {
			continue // a client that cannot be reached is skipped
		}
		if r.plan.Release.Source != config.ReleaseHostPackage {
			goos := "linux"
			if t.isWindows() {
				goos = "windows"
			}
			if _, err := r.artifacts.NorcaBinary(r.abortCtx(), goos, t.node.Arch, t.libc()); err != nil {
				return fmt.Errorf("norca binary for %s: %w", t.node.Host, err)
			}
		}
		if cni && t.needsClient() && !t.isWindows() {
			if _, err := r.artifacts.CNIArchive(r.abortCtx(), t.node.Arch); err != nil {
				return fmt.Errorf("CNI plugins for %s: %w", t.node.Host, err)
			}
		}
		if err := r.resolvePrograms(t); err != nil {
			return fmt.Errorf("%s: %w", t.node.Host, err)
		}
	}
	return nil
}

func (r *Runner) targets(nodes []config.NodeConfig, isMaster bool) []*target {
	res := make([]*target, 0, len(nodes))
	for i := range nodes {
		res = append(res, r.target(&nodes[i], isMaster))
	}
	return res
}

func (r *Runner) target(n *config.NodeConfig, isMaster bool) *target {
	return &target{node: n, isMaster: isMaster, leftOut: !r.Selection.Has(n), paths: storage.ResolveNodePaths(n, r.plan)}
}

func closeAll(ts []*target) {
	for _, t := range ts {
		if t.conn != nil {
			_ = t.conn.Close()
		}
	}
}

// nodeErrors is the error of several nodes. It keeps the causes, so that
// errors.Is still finds an interrupt (context.Canceled) in it.
type nodeErrors struct {
	msg  string
	errs []error
}

func (e *nodeErrors) Error() string   { return e.msg }
func (e *nodeErrors) Unwrap() []error { return e.errs }

// collect returns the errors of the nodes, nil without one. A login to a
// bastion that failed is one error with the nodes behind it.
func collect(ts []*target) error {
	var lines []string
	var errs []error
	behind := map[*bastionError][]string{}
	for _, t := range ts {
		if b, ok := errors.AsType[*bastionError](t.err); ok {
			behind[b] = append(behind[b], t.node.Host)
		}
	}
	for _, t := range ts {
		if t.err == nil {
			continue
		}
		line := fmt.Sprintf("node [%s]: %v", t.node.Host, t.err)
		if b, ok := errors.AsType[*bastionError](t.err); ok {
			nodes := behind[b]
			if len(nodes) == 0 {
				continue // reported with the first node
			}
			delete(behind, b)
			line = fmt.Sprintf("%v (not reached: node [%s])", b, strings.Join(nodes, "], ["))
		}
		lines = append(lines, line)
		errs = append(errs, t.err)
	}
	if len(lines) > 0 {
		return &nodeErrors{msg: fmt.Sprintf("\n - %s", strings.Join(lines, "\n - ")), errs: errs}
	}
	return nil
}

// reasonProgram is why an agent with another program restarts.
const reasonProgram = "the program changes"

// prepareAll provisions the nodes in parallel without restarting agents.
func (r *Runner) prepareAll(ctx context.Context, ts []*target) {
	r.eachNode(ts, func(t *target) {
		if t.err != nil {
			return // the connection or the probe failed
		}
		if ctx.Err() != nil {
			t.err = interrupted(ctx, "the provisioning of the node")
			return
		}
		t.err = r.prepareNode(t)
	})
}

// eachNode runs do for the nodes in parallel: for all of them at once in an
// apply, and for ReadAtOnce in a run that only reads.
func (r *Runner) eachNode(ts []*target, do func(*target)) {
	atOnce := len(ts)
	if r.reading != nil {
		if atOnce = r.ReadAtOnce; atOnce < 1 {
			atOnce = defaultReadAtOnce
		}
	}
	slots := make(chan struct{}, atOnce)
	var wg sync.WaitGroup
	for _, t := range ts {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			r.compareNode(t, do)
		})
	}
	wg.Wait()
}

// prepareNode provisions one node. It does not restart the agent; it records
// whether anything that needs a restart changed.
func (r *Runner) prepareNode(t *target) error {
	node := t.node
	if err := r.openTarget(t); err != nil {
		return err
	}
	if t.drivers == nil {
		// A node connected without its facts (a test): the drivers of
		// its platform.
		t.drivers = defaultDrivers(t.isWindows())
	}
	conn := t.conn
	isWin := t.isWindows()
	paths := t.paths
	if p := t.preview(); p != nil {
		// The state directory and the notes of the deployer for itself.
		p.Unlist(cliStateDir, libvirt.RecordPath)
	}

	// The file systems of the plan come before all that can write into their
	// directories.
	if err := r.prepareStorage(t); err != nil {
		return err
	}

	// A client that could not be reached before has none yet, and the scripts
	// of every phase need the digests.
	if err := r.resolvePrograms(t); err != nil {
		return err
	}
	if err := r.loadRestartMarker(t); err != nil {
		return err
	}
	_, moved := r.agentMoved(t.node)
	t.restartFor(moved, reasonAddress)
	// The package of release.source host-package can replace the binary.
	if r.plan.Release.Source == config.ReleaseHostPackage {
		if err := r.beginNorcaChanges(t); err != nil {
			return err
		}
	}
	binaryBefore := r.binaryDigest(t)

	// 0. The names of the hosts section in /etc/hosts (Linux), before the
	// scripts and the package repositories may need them
	if err := r.configureHosts(t); err != nil {
		return err
	}

	// 0a. Scripts of phase pre_install
	if err := scripts.Run(conn, r.plan, config.PhasePreInstall, t.scriptTarget(r.out()), r.resolveSecret); err != nil {
		return err
	}

	// 0b. Host packages: the block of the node's package manager, with the
	// packages of the libvirt block merged in (one transaction, each checked
	// for a candidate before it); on Linux also with an empty selection,
	// which removes the repositories an earlier plan gave the node. CRB
	// first when libvirt-devel needs it.
	switch sel := packageSelection(r.plan, t); {
	case isWin && !sel.Empty():
		r.printf("    [WARN] [%s] host_packages skipped on a Windows node\n", node.Host)
	case !isWin:
		if err := r.libvirtCRB(t); err != nil {
			return err
		}
		sel, cands, added, optional := r.libvirtPackages(t, sel)
		steps, err := t.drivers.Packages.Steps(sel, packages.Context{Plan: r.plan, Arch: node.Arch, Resolve: r.resolveSecret,
			Candidates: cands, Added: added, Optional: optional})
		if err != nil {
			return fmt.Errorf("host packages: %w", err)
		}
		if err := r.runSteps(t, "host packages", steps); err != nil {
			return err
		}
	}
	// 0c. The init system can start the services of the packages (OpenRC:
	// its dependencies read again, the cgroups mounted), before a
	// post_packages script starts one
	if err := r.runSteps(t, "init system", t.drivers.Tuning.InitSteps()); err != nil {
		return err
	}
	// 0d. libvirt: the units of the daemon, before a post_packages script
	// uses it (define a storage pool, a secret)
	if err := r.libvirtStep(t); err != nil {
		return err
	}
	// 0e. The programs, before a post_packages script sets up a service with
	// one
	if err := r.syncPrograms(t); err != nil {
		return err
	}
	if err := scripts.Run(conn, r.plan, config.PhasePostPackages, t.scriptTarget(r.out()), r.resolveSecret); err != nil {
		return err
	}

	// 1. Host tuning (kernel modules and sysctl / Windows Registry)
	if r.plan.Tuning.ApplySysctl && !isWin {
		if err := r.runSteps(t, "Linux sysctl tuning error", t.drivers.Tuning.Steps()); err != nil {
			return err
		}
	}
	if r.plan.Tuning.WindowsLongPaths && isWin {
		if err := r.runSteps(t, "Windows environment tuning error", t.drivers.Tuning.Steps()); err != nil {
			return err
		}
	}

	// 1b. DNS of the host: the Consul domain to the local Consul agent
	// (consul.dns_forwarding; Linux only)
	if err := r.configureHostDNS(t); err != nil {
		return err
	}

	// 2. Directory structure preparation. On Windows the directories with
	// secrets are closed before the first file is written.
	if err := r.prepareWindowsDirs(t); err != nil {
		return err
	}
	if err := r.runSteps(t, "directories", []step.Step{dirsStep(nodeDirs(node, paths, t.needsClient()))}); err != nil {
		return err
	}
	if err := r.prepareHostVolumes(t); err != nil {
		return err
	}
	if err := r.prepareVMPools(t); err != nil {
		return err
	}

	// 3. Norca binary. From here on the steps install Norca and can need
	// the agent restarted.
	if err := r.beginNorcaChanges(t); err != nil {
		return err
	}
	if on := r.pendingNorcaPackage(t); on != "" {
		dependsOn(t.preview(), "norca binary", on)
		t.restartFor(true, reasonProgram)
	} else {
		bin, err := r.binaryStep(t)
		if err != nil {
			return fmt.Errorf("norca binary: %w", err)
		}
		ex := &step.Executor{Conn: conn, Host: node.Host, Windows: isWin, Out: r.out()}
		res, err := ex.Run(r.abortCtx(), &bin)
		if err != nil {
			return fmt.Errorf("norca binary: %w", err)
		}
		t.wrote = t.wrote || res.Changed
		if res.Changed && len(bin.Files) > 0 {
			r.printf("    -> [%s] norca binary %s installed\n", node.Host, r.plan.Release.Version)
		}
		// A new binary needs the restart; on Windows it is staged as
		// norca.exe.new and swapped in by the restart. A package that changed
		// the binary is found by its digest.
		after := r.binaryDigest(t)
		t.restartFor(res.Restart || after != binaryBefore, reasonProgram)
	}
	// 4. CNI plugins
	if t.needsClient() && !isWin && r.plan.CNI != nil && r.plan.CNI.Install != nil && *r.plan.CNI.Install {
		cni, err := r.cniStep(t)
		if err != nil {
			return fmt.Errorf("CNI plugins: %w", err)
		}
		if err := r.runSteps(t, "CNI plugins", []step.Step{cni}); err != nil {
			return err
		}
	}

	// 5. Provision mTLS certificates
	if r.plan.Security.TLSEnabled && r.hasCA() {
		changed, err := r.provisionCertificates(t)
		if err != nil {
			return fmt.Errorf("certificate provisioning error: %w", err)
		}
		t.restartFor(changed, "the certificate changes")
	}

	// 5b. The files of the admission webhooks, on the servers; the files of
	// webhooks the plan no longer has are removed. The key that signs the
	// backups too.
	if t.isMaster {
		changed, err := syncAdmissionFiles(conn, paths, r.admissionFiles)
		if err != nil {
			return fmt.Errorf("admission webhook files: %w", err)
		}
		t.restartFor(changed, "the files of the admission webhooks change")
		if changed, err = syncBackupSigningKey(conn, paths, r.backupSigning); err != nil {
			return fmt.Errorf("backup signing key: %w", err)
		}
		t.restartFor(changed, "the key that signs the backups changes")
		if changed, err = syncBackupStores(conn, paths, r.backupStores, func(text string) {
			if t.preview() == nil { // a plan has it as a change
				r.printf("    -> [%s] %s\n", node.Host, text)
			}
		}); err != nil {
			return fmt.Errorf("the login of the backup store: %w", err)
		}
		t.restartFor(changed, "the login of a backup store or its CA changes")
	}
	// The credentials of the docker driver, on the nodes with a client.
	wrote, err := syncDockerAuth(conn, paths, node, r.dockerAuth)
	if err != nil {
		return fmt.Errorf("the credentials of the docker driver: %w", err)
	}
	t.wrote = t.wrote || wrote

	// 6. Generate and write configuration file (norca.hcl)
	hclContent := GenerateNorcaConfig(node, r.plan, paths, t.isMaster, GenOptions{
		GossipKey: r.gossipKey, ConsulToken: r.consulToken, BackupTrustedKeys: r.backupSigning.trustedKeys, RestoreFirstServer: t.restoreFirst,
		MigrationAddress: r.libvirtAddrs[config.NodeKey(node)],
	})
	configPath := t.configFile()
	t.conf = hclContent
	changed, err := connector.SyncFile(conn, configPath, []byte(hclContent), 0640)
	if err != nil {
		return err
	}
	t.restartFor(changed, "the configuration changes")
	if t.isMaster {
		if err := removeBackupSigningKey(conn, paths, r.backupSigning); err != nil {
			return err
		}
	}

	if err := r.ownWindowsUploads(t); err != nil {
		return err
	}

	// 7. Apply firewall rules (Linux only; Windows firewalls are left to
	// the administrator)
	if r.plan.Tuning.ApplyFirewallRules && !isWin {
		if err := r.configureFirewall(t); err != nil {
			return err
		}
	}

	// 8. Register the service (started by the rolling restart)
	svc, unit := t.serviceManager(), agentUnit(r.plan, t.node, t.isMaster)
	unit.NotAtBoot = t.notAtBoot
	if err := r.runSteps(t, "service installation error", svc.InstallSteps(paths, unit)); err != nil {
		return err
	}
	// 9. The SELinux labels of what was written (RHEL), before the
	// rolling restart starts the agent.
	if err := r.restoreSELinuxLabels(t); err != nil {
		return err
	}
	t.wasRunning = svc.IsRunning(conn)
	// A preview has no restart after which the file would go.
	if !t.changed || t.preview() != nil {
		if err := r.removeOldLogins(t); err != nil {
			return err
		}
		if err := clearRestartMarker(t); err != nil {
			return err
		}
	}

	status := "unchanged"
	if t.changed {
		status = "changed"
	}
	r.printf("    [OK] [%s] Provisioned (%s)\n", node.Host, status)
	return nil
}

// The restart marker of a node records "files written, agent not restarted
// yet": it is written before the first step that can need a restart and
// removed after a healthy restart, or at the end of a preparation that
// changed nothing. An apply that stops between the two (a failed restart, a
// failed node, an interrupt) leaves it, and the next apply restarts the
// agent although its files are unchanged by then.

// restartMarker is the path of the restart marker on the node.
func restartMarker(t *target) string {
	if t.isWindows() {
		return scripts.WindowsDeployerDir + `\restart-pending`
	}
	return cliStateDir + "/restart-pending"
}

// RestartLeftOpen is the reason for the restart of an agent that an earlier apply left
// open. It is also there while an apply runs: the marker is its first step on a node.
const RestartLeftOpen = "an earlier apply left a restart open"

// loadRestartMarker marks the node changed when an earlier apply left its
// restart marker.
func (r *Runner) loadRestartMarker(t *target) error {
	pending, err := t.conn.FileExists(restartMarker(t))
	if err != nil {
		return fmt.Errorf("restart marker: %w", err)
	}
	if pending {
		r.printf("    [%s] an earlier apply changed the node and did not restart its agent: restart pending\n", t.node.Host)
		t.restartFor(true, RestartLeftOpen)
		t.markerWritten, t.openRestart = true, true
	}
	return nil
}

// markRestartPending writes the restart marker of the node, once.
func (r *Runner) markRestartPending(t *target) error {
	if t.markerWritten || t.preview() != nil {
		return nil // a plan reads the marker and says nothing of it
	}
	dir := cliStateDir
	if t.isWindows() {
		dir = scripts.WindowsDeployerDir
	}
	if err := t.conn.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("restart marker: %w", err)
	}
	if err := t.conn.CopyFile(strings.NewReader("written by norca-deployer: the agent restarts at the next apply\n"), restartMarker(t), 0o600); err != nil {
		return fmt.Errorf("restart marker: %w", err)
	}
	if t.isWindows() {
		// The scripts and the programs test the files of this directory, and
		// the next login may be another one.
		if err := windowsdir.SetOwner(t.conn, restartMarker(t)); err != nil {
			return fmt.Errorf("restart marker: %w", err)
		}
	}
	t.markerWritten = true
	return nil
}

// clearRestartMarker removes the restart marker of the node.
func clearRestartMarker(t *target) error {
	if t.preview() != nil {
		return nil
	}
	cmd := "rm -f " + connector.ShellQuote(restartMarker(t))
	if t.isWindows() {
		cmd = "Remove-Item -Force -ErrorAction SilentlyContinue -LiteralPath " + connector.PSQuote(restartMarker(t))
	}
	if out, err := connector.Change(t.conn, "the restart marker is removed", cmd); err != nil {
		return fmt.Errorf("restart marker not removed: %w (output: %s)", err, strings.TrimSpace(out))
	}
	t.markerWritten = false
	return nil
}

// beginNorcaChanges comes before the first step that writes Norca to the
// node: the restart marker is written, and a node that is not in the list of
// installed nodes is recorded there as installing, so that an apply that
// fails before its agent is healthy still leaves it known.
func (r *Runner) beginNorcaChanges(t *target) error {
	if err := r.markRestartPending(t); err != nil {
		return err
	}
	return r.recordInstalling(t)
}

// restartDone clears the restart marker of a node whose agent was restarted
// and is healthy. A marker that cannot be removed only costs a restart more
// at the next apply.
func (r *Runner) restartDone(t *target) {
	r.settle(t)
	t.behind = false
	if err := r.removeOldLogins(t); err != nil {
		r.printf("    [WARN] [%s] %v: the next apply removes it\n", t.node.Host, err)
	}
	if err := clearRestartMarker(t); err != nil {
		r.printf("    [WARN] [%s] %v: the next apply restarts the agent again\n", t.node.Host, err)
	}
}

// removeOldLogins removes the files with a login that the plan no longer has for a node. It runs
// once the agent with the new configuration runs: until then the old one can read them. Those of the
// backup stores stay on a server until all servers are done (endServerLogins). A plan has no such
// step, so they are gone here. A client has them from the time when it was a server.
func (r *Runner) removeOldLogins(t *target) error {
	if err := removeDockerAuth(t.conn, t.paths, t.node); err != nil || t.isMaster && t.preview() == nil {
		return err
	}
	return r.endBackupLogins(t)
}

func (r *Runner) endBackupLogins(t *target) error {
	stores := r.backupStores
	if !t.isMaster {
		stores = nil
	}
	gone, err := endBackupStores(t.conn, t.paths, stores, t.conf)
	if t.preview() == nil {
		for _, what := range gone {
			r.printf("    -> [%s] removed: %s\n", t.node.Host, what)
		}
	}
	return err
}

// endServerLogins is the last step of the servers: the agents of all of them run with the new logins
// of the backup stores. An apply that stops before it leaves the former ones to the next apply.
func (r *Runner) endServerLogins(servers []*target) {
	r.eachNode(servers, func(t *target) {
		if err := r.endBackupLogins(t); err != nil {
			r.printf("    [WARN] [%s] %v: the next apply removes it\n", t.node.Host, err)
		}
	})
}

// needsRestart reports whether the agent has to be (re)started.
func (r *Runner) needsRestart(t *target) bool {
	return r.ForceRestart || t.changed || !t.wasRunning
}

// restartMasters restarts the servers that need it. A new cluster (no server
// running yet) starts all servers at once, because a single server cannot
// elect a leader before bootstrap_expect servers joined. Servers that run and never
// had a leader stop first, and are a new cluster too (stopFirstInstall). In an existing
// cluster the servers that are not running (added ones) start first and
// join; then the running servers restart one at a time, each waited for
// until it is healthy, has a leader and sees all peers. Those without a vote and
// those whose address changed come first (restartOrder), and the latter get their
// vote back before the next one (waitVote).
// No voter stops while the others are too few without it (waitVoters).
//
// masters are all servers of the plan, also those that a limited run leaves out:
// they count for the state of the cluster, and are not started or restarted.
func (r *Runner) restartMasters(ctx context.Context, masters []*target) error {
	if err := r.stopFirstInstall(masters); err != nil {
		return err
	}
	running := 0
	for _, t := range masters {
		if t.wasRunning {
			running++
		}
	}
	bootstrap := running == 0

	if bootstrap || startsVoterAlone(masters) {
		const until = "no agent was started"
		if err := r.refuseNewCluster(masters, until); err != nil {
			return err
		}
		if err := r.checkEmptyVoters(masters, until); err != nil {
			return err
		}
	}
	if bootstrap {
		// What was written to an earlier cluster is set aside before the
		// servers start, so that an apply that stops before the
		// post-cluster phase leaves none of it to the next one, which finds
		// the servers running (forgetEarlierCluster).
		if len(r.stoppedServers(masters)) > 0 {
			r.printf("    The cluster is stopped: starting all %d servers, with the records of what was written to it\n", len(masters))
		} else {
			if err := r.forgetEarlierCluster(); err != nil {
				return err
			}
			r.printf("    New cluster: starting all %d servers\n", len(masters))
		}
		for _, t := range masters {
			if _, err := r.restartServer(t, masters, nil); err != nil {
				return err
			}
		}
		for _, t := range masters {
			if err := r.waitHealthy(t, len(masters)); err != nil {
				return err
			}
			r.restartDone(t)
		}
	} else {
		if err := readOpenRestarts(masters); err != nil {
			return fmt.Errorf("%w (no server was restarted)", err)
		}
		// Servers whose agent is not running (added to the plan, or
		// stopped) start first: they join the running servers through
		// their retry_join list and become Raft peers, so that the servers
		// restarted after them find all peers of the plan.
		// An interrupt stops the starts, but the servers already started
		// are checked healthy first, so that the next apply does not
		// restart them again.
		var started []*target
		changes := map[*target]addressChange{}
		var stopped error
		for _, t := range masters {
			if t.wasRunning || t.leftOut {
				continue
			}
			if ctx.Err() != nil {
				stopped = fmt.Errorf("%w (rolling restart stopped; the remaining servers were not restarted)", interrupted(ctx, "the start of "+t.node.Host))
				break
			}
			r.printf("    [%s] not running: starting it before the rolling restart\n", t.node.Host)
			change, err := r.restartServer(t, masters, nil)
			if err != nil {
				return err
			}
			started, changes[t] = append(started, t), change
		}
		// These are all servers of the plan, unless an interrupt stopped the starts
		// or a limited run leaves out one that does not run. Such a server is no
		// peer yet, or autopilot took it out of them.
		lost := r.lostServers(masters) // no peers either, until they restart
		unsure := r.unsureVoters(masters, lost)
		expectPeers := running + len(started)
		for _, t := range started {
			if err := r.waitJoined(t, masters, changes[t], unsure, expectPeers-len(lost)); err != nil {
				return fmt.Errorf("%w (rolling restart stopped; the running servers were not restarted)", err)
			}
			r.restartDone(t)
		}
		if stopped != nil {
			return stopped
		}
		for _, t := range r.restartOrder(masters, lost) {
			if !t.wasRunning || t.leftOut {
				continue // started above, or not of this run
			}
			if ctx.Err() != nil {
				return fmt.Errorf("%w (rolling restart stopped; the remaining servers were not restarted)", interrupted(ctx, "the restart of "+t.node.Host))
			}
			if !r.needsRestart(t) {
				r.printf("    [%s] unchanged, not restarted\n", t.node.Host)
				r.settle(t)
				continue
			}
			err := r.othersHealthy(ctx, t, masters, lost)
			if err == nil {
				err = r.waitVoters(ctx, t, masters, lost, unsure)
			}
			if ctx.Err() != nil { // during the waits, whatever they say
				err = interrupted(ctx, "the restart of "+t.node.Host)
			}
			if err != nil {
				return fmt.Errorf("%w (rolling restart stopped; the remaining servers were not restarted)", err)
			}
			if err := r.othersUnsealed(ctx, t, masters); err != nil {
				return fmt.Errorf("%w (rolling restart stopped; the remaining servers were not restarted)", err)
			}
			r.printf("    [%s] restarting...\n", t.node.Host)
			change, err := r.restartServer(t, masters, lost)
			if err != nil {
				return err
			}
			delete(lost, t)
			if err := r.waitJoined(t, masters, change, unsure, expectPeers-len(lost)); err != nil {
				return fmt.Errorf("%w (rolling restart stopped; the remaining servers were not restarted)", err)
			}
			r.restartDone(t)
			if err := r.waitUnsealed(ctx, t); err != nil {
				return fmt.Errorf("%w (rolling restart stopped; the remaining servers were not restarted)", err)
			}
		}
	}

	for _, t := range takingPart(masters) {
		if err := scripts.Run(t.conn, r.plan, config.PhasePostInstall, t.scriptTarget(r.out()), r.resolveSecret); err != nil {
			return fmt.Errorf("node [%s]: %w", t.node.Host, err)
		}
	}
	return nil
}

// leavingServers are the servers that the plan decommissions, without those that are gone for good.
func (r *Runner) leavingServers() []string {
	var leaving []string
	for _, d := range r.decom {
		if d.Role == config.RoleMaster && !d.Unreachable {
			leaving = append(leaving, d.Hostname)
		}
	}
	return leaving
}

// checkNoServerReplacement refuses to start a new cluster while
// inventory.decommission has servers: no voter of the plan runs, so the
// servers of the plan would bootstrap a second, empty cluster, and the
// decommission would then uninstall the servers of the cluster that holds the
// state (for the new cluster they are no Raft peers). A server marked
// unreachable is gone for good and has nothing left to lose.
func (r *Runner) checkNoServerReplacement(none, until string) error {
	leaving := r.leavingServers()
	if len(leaving) == 0 {
		return nil
	}
	return fmt.Errorf("%s, and inventory.decommission has the servers %s: the servers of the plan would start a new, empty cluster, "+
		"and the decommission would then uninstall the servers of the existing one (%s).\n"+
		"  Replace servers in two applies: add the new servers to masters while the old ones are still there and apply (they join the running cluster), "+
		"then move the old ones to inventory.decommission and apply again. Old servers that are gone for good get unreachable: true",
		none, strings.Join(leaving, ", "), until)
}

// restartClients restarts changed clients in batches of max_parallel_clients.
// Allocations keep running while the client agent restarts. A failed node
// is reported and the others continue.
func (r *Runner) restartClients(ctx context.Context, clients []*target) error {
	var ready []*target
	for _, t := range clients {
		if t.err == nil {
			ready = append(ready, t)
		}
	}

	batch := r.plan.Upgrade.MaxParallelClients
	for start := 0; start < len(ready); start += batch {
		if ctx.Err() != nil {
			return fmt.Errorf("%w (rolling restart stopped; the remaining clients were not restarted)", interrupted(ctx, "the next batch of clients"))
		}
		end := min(start+batch, len(ready))
		group := ready[start:end]
		var wg sync.WaitGroup
		for _, t := range group {
			wg.Add(1)
			go func(t *target) {
				defer wg.Done()
				if !r.needsRestart(t) {
					r.printf("    [%s] unchanged, not restarted\n", t.node.Host)
					r.settle(t)
				} else {
					r.printf("    [%s] restarting...\n", t.node.Host)
					if err := t.serviceManager().Restart(t.conn, t.paths); err != nil {
						t.err = err
						return
					}
					if err := r.waitHealthy(t, 0); err != nil {
						t.err = err
						return
					}
					r.restartDone(t)
				}
				t.err = scripts.Run(t.conn, r.plan, config.PhasePostInstall, t.scriptTarget(r.out()), r.resolveSecret)
			}(t)
		}
		wg.Wait()
		for _, t := range group {
			if t.err != nil {
				// Stop the rollout: a failing batch may mean a bad release.
				return fmt.Errorf("%w (rolling restart stopped)", collect(clients))
			}
		}
	}
	return collect(clients)
}

// othersHealthy waits until every server of the plan but t answers its
// health check and sees a leader, so that stopping t keeps the quorum. The
// Raft peer count cannot tell: a stopped server stays in the configuration.
// A server that is not healthy within upgrade.health_timeout stops the
// rollout before t is touched.
//
// lost are the servers that nobody reaches until their restart (lostServers).
// One of them does not wait for the others of them, and neither does one that is
// behind in a rotation of the CA: it is no part of the quorum now, so its restart
// cannot cost it.
//
// No server stands still yet, so the first interrupt (ctx) ends the wait.
func (r *Runner) othersHealthy(ctx context.Context, t *target, masters []*target, lost map[*target]string) error {
	deadline := time.Now().Add(time.Duration(r.plan.Upgrade.HealthTimeout) * time.Second)
	said := false
	for _, o := range masters {
		if o == t || cutOff(o, lost) && cutOff(t, lost) || apart(t, o, masters) {
			continue
		}
		cli := o.cli(r, "")
		for {
			ok, reason := cli.healthy(0)
			if ok {
				break
			}
			if time.Now().After(deadline) {
				return fmt.Errorf("server [%s] is not healthy (%s): restarting [%s] now could lose the quorum; bring it back first%s", o.node.Host, reason, t.node.Host, lostHint(o, masters, lost))
			}
			if !said {
				said = true
				r.printf("    [%s] not restarted yet: server [%s] is not healthy (%s)\n", t.node.Host, o.node.Host, reason)
			}
			if err := sleep(ctx, healthPollInterval); err != nil {
				return fmt.Errorf("node [%s]: waiting for the other servers to be healthy aborted: %w", t.node.Host, err)
			}
		}
	}
	return nil
}

// waitHealthy polls the agent until it is healthy or the timeout expires.
func (r *Runner) waitHealthy(t *target, expectPeers int) error {
	return r.waitHealthyAtLeast(0, t, expectPeers)
}

// waitHealthyAtLeast is waitHealthy for an agent that can need longer than upgrade.health_timeout.
func (r *Runner) waitHealthyAtLeast(least time.Duration, t *target, expectPeers int) error {
	limit := r.timeout(least)
	deadline := time.Now().Add(limit)
	cli := t.cli(r, "")
	var last string
	for {
		ok, reason := cli.healthy(expectPeers)
		if ok {
			r.printf("    [OK] [%s] healthy\n", t.node.Host)
			return nil
		}
		last = reason
		if time.Now().After(deadline) {
			return fmt.Errorf("node [%s] not healthy after %.0fs: %s", t.node.Host, limit.Seconds(), last)
		}
		if err := sleep(r.abortCtx(), healthPollInterval); err != nil {
			return fmt.Errorf("node [%s]: waiting for it to be healthy aborted: %w", t.node.Host, err)
		}
	}
}

// binaryDigest returns the digest of the installed norca binary (following a
// symlink), or "".
func (r *Runner) binaryDigest(t *target) string {
	if t.isWindows() {
		return connector.RemoteSHA256(t.conn, t.paths.BinDir+`\norca.exe`, true)
	}
	out, err := connector.Query(t.conn, `sha256sum "$(readlink -f `+connector.ShellQuote(t.paths.BinDir+"/norca")+`)" 2>/dev/null`)
	if err != nil {
		return ""
	}
	if f := strings.Fields(out); len(f) > 0 {
		return f[0]
	}
	return ""
}

// prepareHostVolumes creates the directories of custom host volumes with
// their mode and owner; the agent refuses to start with a missing one.
func (r *Runner) prepareHostVolumes(t *target) error {
	cs := t.node.ClientSettings
	if cs == nil || !t.needsClient() {
		return nil
	}
	for _, hv := range cs.CustomHostVolumes {
		// Without a mode the directory is created and keeps the mode it
		// has: a workload may have restricted it.
		mode := os.FileMode(0)
		if hv.Mode != "" {
			var m uint32
			if _, err := fmt.Sscanf(hv.Mode, "%o", &m); err != nil {
				return fmt.Errorf("host volume %q: invalid mode %q", hv.Name, hv.Mode)
			}
			mode = os.FileMode(m)
		}
		if err := t.conn.MkdirAll(hv.Path, mode); err != nil {
			return fmt.Errorf("host volume %q: %w", hv.Name, err)
		}
		if hv.Owner != "" && !t.isWindows() {
			fits, err := hasOwner(t.conn, hv.Path, hv.Owner)
			if err != nil {
				return fmt.Errorf("host volume %q: %w", hv.Name, err)
			}
			if fits {
				continue
			}
			cmd := "chown " + connector.ShellQuote(hv.Owner) + " " + connector.ShellQuote(hv.Path)
			if out, err := connector.Change(t.conn, "the owner of "+hv.Path+" becomes "+hv.Owner, cmd); err != nil {
				return fmt.Errorf("host volume %q: chown failed: %w (output: %s)", hv.Name, err, out)
			}
		}
	}
	return nil
}

// hasOwner says whether a directory has the owner of a chown: USER,
// USER:GROUP or :GROUP, each a name or a number. A link counts as the directory
// it leads to, as for chown. "USER:" means the login group of the user, which
// nobody asks for here, so it never fits.
func hasOwner(conn connector.Connector, path, owner string) (bool, error) {
	out, err := connector.QueryStdout(conn, "stat -L -c '%U:%G:%u:%g' "+connector.ShellQuote(path)+" 2>/dev/null || true")
	if err != nil {
		return false, fmt.Errorf("the owner of %s: %w (output: %s)", path, err, strings.TrimSpace(out))
	}
	f := strings.Split(strings.TrimSpace(out), ":") // a name can have a space, but no colon
	user, group, both := strings.Cut(owner, ":")
	if len(f) != 4 || both && group == "" {
		return false, nil
	}
	fits := func(want, name, id string) bool { return want == "" || want == name || want == id }
	return fits(user, f[0], f[2]) && fits(group, f[1], f[3]), nil
}

// pendingNorcaPackage returns the change of the package that brings the norca
// binary (release.source host-package), in a preview of a run that installs it
// or gives it another version: the binary is another one then, and nobody can
// look at it yet.
func (r *Runner) pendingNorcaPackage(t *target) string {
	if r.plan.Release.Source != config.ReleaseHostPackage {
		return ""
	}
	return pendingPackage(t.preview(), true, r.plan.Release.Package)
}

func (r *Runner) createConnector(node *config.NodeConfig) (connector.Connector, error) {
	if strings.ToLower(node.Connection.Mode) == "local" {
		local := connector.NewLocalConnector(r.abortCtx())
		local.MaxAnswer = r.maxAnswer(node)
		return local, nil
	}

	// Decrypt credentials stored as inline encrypted secrets
	c := node.Connection
	if err := r.resolveSecrets(&c.SSHPassword, &c.SSHKeyPassphrase, &c.SSHPrivateKey, &c.BecomePassword); err != nil {
		return nil, err
	}

	// A port that a bastion forwards may lead to another machine than the
	// one that is meant.
	keys := r.hostKeys(c.HostKeyChecking, c.KnownHostsFile, c.ForwardPort != 0)
	keys.AcceptChanged = slices.Contains(r.acceptHostKeys, config.NodeKey(node))
	hostKeyCallback, err := keys.Callback()
	if err != nil {
		return nil, err
	}

	isWin := strings.ToLower(node.Platform) == "windows"
	opts := connector.SSHOptions{
		Context:         r.abortCtx(),
		Host:            node.Host,
		Port:            c.SSHPort,
		User:            c.SSHUser,
		Password:        c.SSHPassword,
		KeyPath:         r.localFile(c.SSHKeyPath),
		KeyPassphrase:   c.SSHKeyPassphrase,
		PrivateKeyData:  []byte(c.SSHPrivateKey),
		Agent:           c.SSHAgent,
		CertificatePath: r.localFile(c.SSHCertificatePath),
		Timeout:         sshTimeout,
		Become:          c.Become && !isWin,
		BecomeMethod:    connector.Escalation(c.BecomeMethod),
		BecomePassword:  c.BecomePassword,
		HostKeyCallback: hostKeyCallback,
		Windows:         isWin,
		MaxAnswer:       r.maxAnswer(node),
		Outer:           r.connecting.of(node),
	}
	if err := r.throughBastion(&c, &opts); err != nil {
		return nil, err
	}

	return connector.NewSSHConnector(opts)
}

// localFile is a file of the operator machine that a connection names: it is
// relative to the plan, as the other paths of the plan.
func (r *Runner) localFile(path string) string {
	return r.plan.ResolveLocalPath(connector.ExpandHome(path))
}

// tofuFile is where the host keys of first contacts are recorded.
func (r *Runner) tofuFile() string {
	if r.store == nil {
		return ""
	}
	return r.store.KnownHostsPath()
}

// resolveSecrets decrypts the inline secrets among the values in place.
func (r *Runner) resolveSecrets(values ...*string) error {
	for _, v := range values {
		plain, err := r.resolveSecret(*v)
		if err != nil {
			return err
		}
		*v = plain
	}
	return nil
}

// resolveSecret decrypts an inline !enc:v1 secret. A secret that cannot be
// decrypted is an error instead of being used verbatim as a credential.
func (r *Runner) resolveSecret(val string) (string, error) {
	res, err := resolveSecretWith(r.vault, val)
	if r.reading != nil && err == nil && res != val {
		r.reading.keepSecret(res)
	}
	return res, err
}

// resolveSecretWith decrypts an inline !enc:v1 secret with the vault (nil:
// no master key).
func resolveSecretWith(vault *crypto.Vault, val string) (string, error) {
	if !strings.HasPrefix(strings.TrimSpace(val), crypto.EncryptedPrefix) {
		// Another !enc: form is no plain value: used as written, it
		// would be a wrong credential or key.
		if strings.HasPrefix(strings.TrimSpace(val), "!enc:") {
			return "", fmt.Errorf("an encrypted value is not in the form %s... that norca-deployer secret encrypt writes", crypto.EncryptedPrefix)
		}
		return val, nil
	}
	if vault == nil {
		return "", fmt.Errorf("an encrypted secret is configured but no master key is available (use --secret-key, --secret-key-file or NORCA_DEPLOYER_SECRET_KEY)")
	}
	return vault.ResolveSecret(val)
}

// resolveConsulToken reads the Consul ACL token of the agents from
// consul.token_file, a file of the user: it is decrypted when encrypted and
// never rewritten.
func (r *Runner) resolveConsulToken() error {
	c := r.plan.Consul
	if c == nil || c.TokenFile == "" {
		return nil
	}

	path := r.plan.ResolveLocalPath(c.TokenFile)
	token, ok, err := r.store.ReadUserSecret(path)
	if err != nil {
		return fmt.Errorf("consul token: %w", err)
	}
	if !ok {
		return fmt.Errorf("consul token file %s not found", path)
	}

	r.consulToken = token
	return nil
}

// postClusterTasks bootstraps ACLs, keeps the link CA of region links,
// writes what the plan has for the running cluster (policies, node pools,
// namespaces, secrets, the node scaling Variables) and applies the Rigger stack and the GitOps bindings, all
// through the first server.
//
// The first interrupt (ctx) lets the step in progress finish and starts no
// other.
func (r *Runner) postClusterTasks(ctx context.Context, first *target) error {
	token, err := r.aclBootstrap(first)
	if err != nil {
		return err
	}
	for _, s := range r.postClusterSteps() {
		if ctx.Err() != nil {
			return interrupted(ctx, s.name)
		}
		if err := s.run(first, token); err != nil {
			return err
		}
	}
	return nil
}

// clusterStep is a step of an apply after the nodes, over the first server and with the
// management token.
type clusterStep struct {
	name string
	run  func(*target, string) error
}

// postClusterSteps are the steps in their order. PreviewCluster compares the same ones, see
// clusterParts.
func (r *Runner) postClusterSteps() []clusterStep {
	return []clusterStep{
		{"the decommission", r.decommission},
		{"the autopilot configuration", r.applyAutopilot},
		// Before the stacks: a task of a region link waits for the link
		// CA of its region.
		{"the link CA", r.applyLinkCA},
		{"the ACL policies", r.applyACLPolicies},
		{"the node pools", r.applyNodePools},
		{"the namespaces", r.applyNamespaces},
		{"the secrets", r.bootstrapSecrets},
		{"the node CA", r.renewNodeCA}, // before the Variable that has it
		{"the node scaling Variables", r.publishNodeScaling},
		{"the Rigger stack", r.deployRigger},
		{"the GitOps bindings", r.deployGitOps},
		{"the workbook", r.deployTree},
	}
}

// aclBootstrap bootstraps the ACL system once and stores the management
// token (encrypted when a master key is available). On later applies the
// stored token is reused.
//
// The stored token is never set aside or replaced. The cluster is asked
// whether it accepts it; only an answer that the token is not found counts
// as a refusal (a cluster that cannot answer yet
// is asked again, and one that never answers is an error). A cluster that
// refuses it is bootstrapped with it as the secret: a cluster whose ACLs
// were never bootstrapped (the nodes were set up anew, or the apply that
// started them stopped before this phase) gets the stored token as its
// management token, and one bootstrapped with another token refuses the
// bootstrap, which stops the apply and changes nothing.
func (r *Runner) aclBootstrap(first *target) (string, error) {
	acl := r.plan.Security.ACL
	if acl == nil || !acl.Enabled {
		return "", nil
	}
	tokenPath := r.plan.ResolveLocalPath(acl.ManagementTokenOutput)
	token, ok, err := r.store.ReadSecret(tokenPath)
	if err != nil {
		return "", err
	}
	if ok {
		return r.useStoredToken(first, tokenPath, token)
	}
	if !acl.AutoBootstrap {
		r.printf("    ACL auto bootstrap disabled; no management token in %s\n", tokenPath)
		return "", nil
	}

	// The bootstrap uses a secret chosen and kept before it
	// (<token file>.pending): when the token cannot be stored after the
	// bootstrap (a full disk, a killed run), the next apply finds the same
	// secret and stores it once the cluster accepts it.
	secret, err := r.store.PendingBootstrapSecret(tokenPath)
	if err != nil {
		return "", err
	}
	done, err := r.bootstrapACL(first, secret)
	if err != nil {
		return "", err
	}
	if done {
		return r.storeManagementToken(tokenPath, secret)
	}
	// An earlier apply may have bootstrapped with the chosen secret and
	// stopped before it stored the token.
	accepted, err := r.tokenAccepted(first, secret)
	if err != nil {
		return "", fmt.Errorf("ACL bootstrap secret in %s.pending: %w", tokenPath, err)
	}
	if accepted {
		return r.storeManagementToken(tokenPath, secret)
	}
	r.printf("    [WARN] ACLs were bootstrapped before, but %s has no token; the steps that need it are skipped (the link CA, ACL policies, node pools, namespaces, secrets, node scaling Variables, the Rigger stack, GitOps bindings)\n", tokenPath)
	return "", nil
}

// useStoredToken returns the stored management token once the cluster
// accepts it, bootstrapping a cluster whose ACLs were never bootstrapped with
// it (see aclBootstrap).
func (r *Runner) useStoredToken(first *target, tokenPath, token string) (string, error) {
	accepted, err := r.tokenAccepted(first, token)
	if err != nil {
		return "", fmt.Errorf("ACL management token in %s: %w", tokenPath, err)
	}
	if accepted {
		r.printf("    ACL management token loaded from %s\n", tokenPath)
		return token, nil
	}
	if !r.plan.Security.ACL.AutoBootstrap {
		return "", fmt.Errorf("the cluster does not accept the ACL management token in %s (auto_bootstrap is off, so the deployer does not bootstrap): "+
			"put the management token of this cluster there and apply again", tokenPath)
	}
	done, err := r.bootstrapACL(first, token)
	if err != nil {
		return "", err
	}
	if !done {
		return "", fmt.Errorf("the cluster does not accept the ACL management token in %s, and its ACLs were bootstrapped with another token: "+
			"put the management token of this cluster there and apply again", tokenPath)
	}
	r.printf("    New cluster: ACLs bootstrapped with the management token in %s\n", tokenPath)
	return token, nil
}

// bootstrapACL runs `norca acl bootstrap` with secret as the management
// token and reports whether it bootstrapped the ACLs; false means they were
// bootstrapped before. A bootstrap that succeeds shows a new cluster: the
// records of what was written to an earlier one are set aside before it
// (forgetEarlierCluster), so that an apply that stops right after it leaves
// none of them. When the cluster then answers that it was bootstrapped
// before, only writes that change nothing follow from that.
func (r *Runner) bootstrapACL(first *target, secret string) (bool, error) {
	if err := r.forgetEarlierCluster(); err != nil {
		return false, err
	}
	// The secret is passed as a file, not on stdin, so that it arrives
	// without a CR.
	out, err := first.cli(r, "").runFileArg(writes, []string{"acl", "bootstrap", "-json"}, []byte(secret))
	if err != nil {
		if strings.Contains(out, "bootstrap already done") {
			return false, nil
		}
		return false, fmt.Errorf("acl bootstrap failed: %w", withoutToken(out, secret, err))
	}
	var resp struct {
		SecretID string `json:"SecretID"`
	}
	start := strings.Index(out, "{")
	if start < 0 || json.Unmarshal([]byte(out[start:]), &resp) != nil || resp.SecretID == "" {
		return false, errors.New("the output of acl bootstrap cannot be read. It is not shown, as it can have the management token")
	}
	if resp.SecretID != secret {
		return false, fmt.Errorf("acl bootstrap returned another token than the secret it was given")
	}
	return true, nil
}

// earlierClusterRecords are the directories of .norca-deployer whose digests
// record what the deployer wrote to the cluster.
var earlierClusterRecords = []string{"acl-policies", "secrets", "node-pools", "namespaces", "nodescaler"}

// forgetEarlierCluster sets the records of what the deployer wrote to a
// cluster aside: the digests of the policies, secrets, node pools, namespaces
// and node scaling Variables, which would skip writing them to a cluster that
// does not have them. It runs when this apply starts the servers from none
// running (the nodes may have been set up anew) and before an ACL bootstrap.
// For a cluster that has them (one that was only stopped) everything is
// written again, which changes nothing.
func (r *Runner) forgetEarlierCluster() error {
	if r.reading != nil {
		return state.ErrReadOnly
	}
	var moved []string
	for _, kind := range earlierClusterRecords {
		aside, err := setAside(r.store.Path(kind))
		if err != nil {
			return err
		}
		if aside != "" {
			moved = append(moved, aside)
		}
	}
	if len(moved) > 0 {
		r.printf("    New cluster: the records of what was written to an earlier one were set aside: %s\n", strings.Join(moved, ", "))
	}
	return nil
}

// setAside renames path to <path>.before-<time> and returns the new name, or
// "" when there is no such file or directory. It writes over nothing.
func setAside(path string) (string, error) {
	if noLocalFile(path) {
		return "", nil
	}
	aside := path + ".before-" + time.Now().UTC().Format("20060102T150405Z")
	for base, i := aside, 2; !noLocalFile(aside); i++ {
		aside = fmt.Sprintf("%s-%d", base, i)
	}
	if err := os.Rename(path, aside); err != nil { //nolint:gosec // G703: a file of the state directory, or one that the operator names
		return "", fmt.Errorf("set aside %s: %w", path, err)
	}
	return aside, nil
}

// tokenAccepted reports whether the cluster accepts token. Only the answer
// that the token is not found (or expired) is a refusal; any other failure
// (no leader yet, an agent that does not answer) is asked again until
// upgrade.health_timeout and is then an error, never a refusal.
func (r *Runner) tokenAccepted(first *target, token string) (bool, error) {
	var accepted bool
	err := r.waitFor("an answer whether the cluster accepts the ACL token", func() (bool, string) {
		out, err := first.cli(r, token).run(reads, []string{"acl", "token", "self"}, nil)
		switch {
		case err == nil:
			accepted = true
			return true, ""
		case strings.Contains(out, "ACL token not found") || strings.Contains(out, "ACL token expired"):
			return true, ""
		}
		return false, withoutToken(out, token, err).Error()
	})
	return accepted, err
}

// storeManagementToken stores token, the bootstrap secret a bootstrap made
// the management token, in the token file and removes the pending secret.
func (r *Runner) storeManagementToken(tokenPath, token string) (string, error) {
	plain, err := r.store.ConfirmBootstrapSecret(tokenPath, token)
	if err != nil {
		return "", fmt.Errorf("failed to save the management token: %w", err)
	}
	if plain {
		r.printf("    [WARN] ACL management token stored UNENCRYPTED in %s (create a master key with 'secret create-key')\n", tokenPath)
	} else {
		r.printf("    ACL bootstrapped; management token stored encrypted in %s\n", tokenPath)
	}
	return token, nil
}

// recordClients records the clients that were installed, also when a batch
// failed (clientErr); a failure to save keeps that of the clients.
func (r *Runner) recordClients(clients []*target, clientErr error) error {
	if err := errors.Join(r.recordInstalled(clients, config.RoleClient), r.recordRotation(clients)); err != nil {
		return withClientFailure(err, clientErr)
	}
	return nil
}

// postClusterFailed is the end of an apply whose post-cluster phase failed
// (an interrupt between its steps too), with the failure of the clients
// when a batch failed.
func postClusterFailed(err, clientErr error) error {
	return withClientFailure(fmt.Errorf("post-cluster tasks failed: %w", err), clientErr)
}

// withClientFailure joins the failure of the clients, when a batch failed,
// to a later failure err: the later failure must not hide it.
func withClientFailure(err, clientErr error) error {
	if clientErr == nil {
		return err
	}
	return errors.Join(fmt.Errorf("client node provisioning failed: %w", clientErr), err)
}
