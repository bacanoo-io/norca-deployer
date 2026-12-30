// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A restore builds a new cluster from a backup, after the loss of all servers. One server starts
// alone and empty, gets the state of the backup, and then the others join it.
//
// Clients that survived look for a server all the time. One that reaches the empty server drops
// its tasks. So nobody reaches the RPC port of that server until the state of the backup is there
// and proved.
//
// A run can end at any point, and the next one goes on. It knows from the state directory which
// step began last. A step that began is done again, so each of them must be right for a server on
// which it was done already.

// The numbers of the steps, as the user and the state directory know them.
const (
	stepCheck = iota + 1
	stepAsk
	stepPrepare
	stepStartFirst
	stepACL
	stepSeal
	stepRestore
	stepProve
	stepPause
	stepOpen
	stepClients
	stepEnd
)

// RestoreOptions are the wishes of the user for a restore.
type RestoreOptions struct {
	// Backup is the ID of a backup, or "latest". A restore that is not over keeps its backup.
	Backup string
	// From is the address of the backups (s3:// or file://), "" for the destination in the plan.
	From string
	// AgeIdentity is the file with the identity that opens the backup.
	AgeIdentity string
	// TokenFile has the management token of the backup, "" for the one of the state directory.
	TokenFile string
	// NorcaBinary is the norca program of this machine, "" to look for it.
	NorcaBinary string
	// S3 is for the store, as far as the environment does not say it.
	S3 struct{ Region, CredentialsFile, Profile, CAFile string }
	// AllowUnsigned: nobody checks who wrote the backup.
	AllowUnsigned bool
	// RPCPortClosed: the user closed the RPC port of the first server.
	RPCPortClosed bool
	// AcceptNewHostKey are the nodes that were built again, and may show another host key.
	AcceptNewHostKey []string
	// Again is the command line of this restore with the backups of another address.
	Again func(from string) string
}

// restoreTools are what a restore uses on this machine (replaced in tests).
type restoreTools struct {
	find    func(ctx context.Context, flag string) (path string, err error)
	version func(ctx context.Context, path string) (string, error)
	call    func(ctx context.Context, path string, access toolAccess, args ...string) (stdout string, warnings []string, err error)
	forward func(ctx context.Context, conn connector.Connector, remote string) (local string, stop func(), err error)
	// missingMount is as the function with this name.
	missingMount func(ctx context.Context, dir string) (place string, err error)
}

type restoreRun struct {
	r *Runner
	o RestoreOptions
	// ask asks the user before the first change.
	ask AskUser

	// st is the restore as the state directory has it, nil until the user agreed.
	st *state.Restore
	// begun is the last step that a run before this one began.
	begun int
	// token is the management token, "" without ACLs.
	token  string
	tool   string
	backup *backupFacts

	masters, clients []*target
	// first is the server that gets the backup.
	first *target
	// noState are the servers with files of an agent and without a state, which can be on a disk
	// that is not mounted.
	noState []string
	// otherCA are the clients that trust another CA than the one of this directory, and oldCAs are
	// these CAs.
	otherCA []string
	oldCAs  []*x509.Certificate
	// leftOut are the clients that gave no answer in step 1, open the ones that did not come back in
	// step 11, and byHand those that wait for somebody.
	leftOut, open, byHand []string
}

type restoreStep struct {
	no   int
	name string
	run  func(context.Context) error
}

func (s *restoreRun) steps() []restoreStep {
	return []restoreStep{
		{stepCheck, "Checking the nodes and the backup, nothing is changed", s.check},
		{stepAsk, "The backup and what follows", s.askUser},
		{stepPrepare, "Preparing the servers", s.prepare},
		{stepStartFirst, "Starting the first server alone", s.startFirst},
		{stepACL, "Bootstrapping its ACLs", s.bootstrap},
		{stepSeal, "The seal of its keyring", s.seal},
		{stepRestore, "Restoring the backup", s.restore},
		{stepProve, "Proving the restored state", s.prove},
		{stepPause, "Pausing the GitOps bindings", s.pause},
		{stepOpen, "Opening the RPC port and starting the other servers", s.openCluster},
		{stepClients, "Preparing the clients", s.prepareClients},
		{stepEnd, "The end of the restore", s.end},
	}
}

// again says whether a step runs in this run. What the first server needs before the others come
// runs in each run until they do: its agent was stopped, so it can be sealed too.
func (s *restoreRun) again(step int) bool {
	switch step {
	case stepCheck, stepAsk:
		return true
	case stepPrepare, stepStartFirst, stepSeal:
		return s.st.Begun < stepOpen
	}
	return s.st.Done < step
}

// Restore builds the cluster of the plan from a backup, or goes on with a restore that is not
// over. ask is asked before the first change of each run.
func (r *Runner) Restore(ctx context.Context, o RestoreOptions, ask AskUser) (err error) {
	region := r.plan.Metadata.Region
	if r.store, err = state.Open(r.plan, r.vault); err != nil {
		return err
	}
	r.store.Out = r.out()
	unlock, err := lockFile(r.store.Path("restore-"+region+".lock"), false)
	if errors.Is(err, errFileLocked) {
		return errors.New("another restore of this region runs now")
	}
	if err != nil {
		return fmt.Errorf("the lock of the restore: %w", err)
	}
	defer unlock()

	r.restoring = true
	s := &restoreRun{r: r, o: o, ask: ask}
	if s.st, err = r.store.LoadRestore(region); err != nil {
		return err
	}
	if s.st != nil {
		s.begun = s.st.Begun
	}
	if err := s.checkOptions(); err != nil {
		return err
	}
	if err := r.holdCA(ctx); err != nil {
		return err
	}
	defer r.releaseCA()
	if err := r.loadLocal(); err != nil {
		return err
	}
	if r.rotation != nil {
		return r.restoreInRotation()
	}
	defer r.bastions.close()
	defer func() { closeAll(slices.Concat(s.masters, s.clients)) }()

	ready := false
	for _, step := range s.steps() {
		if s.st != nil && !s.again(step.no) {
			continue
		}
		if ctx.Err() != nil {
			return s.stopped(step, interrupted(ctx, "this step"))
		}
		r.printf("==> [%d/%d] %s...\n", step.no, stepEnd, step.name)
		if step.no > stepAsk && !ready {
			if err := s.keepLocal(); err != nil {
				return s.stopped(step, err)
			}
			if err := s.readyDisks(ctx); err != nil {
				return s.stopped(step, err)
			}
			ready = true
		}
		if err := s.do(ctx, step); err != nil {
			return s.stopped(step, err)
		}
	}
	return nil
}

// do runs a step. That it began is kept before its first change.
func (s *restoreRun) do(ctx context.Context, step restoreStep) error {
	if step.no > stepAsk && s.st.Begun < step.no {
		s.st.Begun = step.no
		if err := s.r.store.SaveRestore(s.st); err != nil {
			return err
		}
	}
	if err := step.run(ctx); err != nil {
		return err
	}
	if step.no > stepAsk && step.no < stepEnd && s.st.Done < step.no {
		s.st.Done = step.no
		return s.r.store.SaveRestore(s.st)
	}
	return nil
}

// stopped is the error of a run that ends in a step.
func (s *restoreRun) stopped(step restoreStep, err error) error {
	if s.st == nil {
		return err // nothing was changed, and the next run begins from the start
	}
	return fmt.Errorf("step %d: %w\nThe restore of the backup %s is not over. Run the same command again, and it goes on. No apply runs until then",
		step.no, err, s.st.Backup)
}

// checkOptions is about what the user gave, without a look at anything.
func (s *restoreRun) checkOptions() error {
	r, o := s.r, &s.o
	if s.st != nil {
		if o.Backup != "" && o.Backup != latestBackup && o.Backup != s.st.Backup {
			return fmt.Errorf("the restore of the backup %s, which began on %s, is not over, and it goes on with this backup only. %s",
				s.st.Backup, s.st.StartedAt.UTC().Format("2006-01-02 15:04 MST"), s.giveUp())
		}
		o.Backup = s.st.Backup
	}
	if o.AgeIdentity == "" {
		return errors.New("--age-identity is missing: the file with the identity that opens the backup")
	}
	path, err := filepath.Abs(o.AgeIdentity)
	if err != nil {
		return err
	}
	if o.AgeIdentity = path; noLocalFile(path) {
		return fmt.Errorf("--age-identity: %s does not exist", path)
	}
	for _, name := range o.AcceptNewHostKey {
		if !slices.ContainsFunc(planNodes(r.plan), func(n planNode) bool { return config.NodeKey(n.NodeConfig) == name }) {
			return fmt.Errorf("--accept-new-host-key %s: the plan has no node with this name", name)
		}
	}
	r.acceptHostKeys = o.AcceptNewHostKey
	_, err = s.from()
	return err
}

// giveUp says how to end a restore that is not over without its end.
func (s *restoreRun) giveUp() string {
	return fmt.Sprintf("To give it up, stop the agents of the servers that it started (%s is the first), and move their data directories away. "+
		firewall.OwnDisk+". "+
		"Only then take the rule norca-restore out of the firewall of that server, then its file closed-port. Then remove %s", s.st.First, s.r.store.RestorePath(s.st.Region))
}

// restoreID is how the first server knows this restore.
func (s *restoreRun) restoreID() firewall.Restore {
	return firewall.Restore{ID: s.st.ID, Region: s.st.Region, Since: s.st.StartedAt}
}

// refuseInRestore stops an apply of a region with a restore that is not over: it would open the
// port of a server that has no state yet.
func (r *Runner) refuseInRestore() error { return RefuseInRestore(r.store, r.plan.Metadata.Region) }

// RefuseInRestore is the error of a command that waits for the end of a restore of the region, nil
// when the directory of the store has none.
func RefuseInRestore(store *state.Store, region string) error {
	st, err := store.LoadRestore(region)
	if st == nil || err != nil {
		return err
	}
	return fmt.Errorf("the restore of the region %s from the backup %s, which began on %s, is not over: step %d of %d did not end (nothing was changed). "+
		"Run `norca-deployer restore` again, and it goes on",
		st.Region, st.Backup, st.StartedAt.UTC().Format("2006-01-02 15:04 MST"), max(st.Begun, st.Done+1), stepEnd)
}

// askUser shows the backup and what follows.
func (s *restoreRun) askUser(context.Context) error {
	r, b := s.r, s.backup
	line := func(format string, args ...any) { r.printf("    "+format+"\n", args...) }
	line("Backup %s of the region %s, taken on %s (%s) by Norca %s, %s", b.ID, b.Region, b.StartedAt.UTC().Format("2006-01-02 15:04 MST"),
		ago(time.Since(b.StartedAt)), printable(b.NorcaVersion, ""), byteSize(b.Size))
	if b.SignedBy == "" {
		line("[WARN] Nobody checked who wrote this backup (--allow-unsigned)")
	} else {
		line("Signed with the trusted key %s", printable(b.SignedBy, ""))
	}
	if !b.HasKeyring {
		line("[WARN] The backup has no keyring. Nobody can read these after the restore: %s. If the old servers had unseal shares, their holders must open the secret store", underRootKeys)
	}
	for _, k := range b.MissingKeys {
		line("[WARN] The backup lacks the key %s: nobody can read %s", printable(k.KeyID, ""), printable(k.NeededFor, ""))
	}
	if b.lacksKeys() {
		line("If the active root key is lost, step %d makes a new one, so that the servers can write again", stepPause)
	}
	line("The first server is %s. The servers after it: %s", config.NodeKey(s.first.node), cmp.Or(nodeNames(slices.DeleteFunc(slices.Clone(s.masters),
		func(t *target) bool { return t == s.first })), "none"))
	line("What follows:")
	line("- What changed in the cluster after the backup is lost.")
	line("- Every task on a client that survived stops, and the scheduler starts it again.")
	if len(b.EphemeralDiskJobs) > 0 {
		line("- The data that these task groups keep in ephemeral_disk is lost:")
		for _, j := range b.EphemeralDiskJobs {
			line("    %s", printable(j.Namespace+"/"+j.JobID+" "+j.TaskGroup, ""))
		}
	}
	line("- The servers mark a client as down that does not come back within failover_heartbeat_ttl (5 minutes without a setting) after step %d.", stepOpen)
	if len(s.otherCA) > 0 {
		line("- These clients trust another CA than the one of this directory. They cannot come back before step %d: %s", stepClients, strings.Join(s.otherCA, ", "))
	}
	for _, name := range r.notAsked() {
		line("[WARN] Nobody asked the server %s of inventory.decommission. If it still runs, stop it before you go on: the old cluster lives there", name)
	}
	for _, text := range s.noState {
		line("[WARN] %s. That is right for a new data disk. If the disk is only not mounted, answer no and mount it: the old cluster is there", text)
	}
	line("Stop every GitOps daemon of this region before you go on. The deployer cannot see it.")
	if s.o.RPCPortClosed {
		line("--rpc-port-closed: you say that no other machine reaches the port %d of %s until step %d. "+
			"A client that reaches it before that stops its tasks, also when the restore fails.", r.plan.Network.Ports.RPC, config.NodeKey(s.first.node), stepOpen)
	}

	question := "Restore this backup?"
	if s.st != nil {
		question = fmt.Sprintf("Go on with the restore, which ended in step %d?", max(s.st.Begun, s.st.Done+1))
	}
	if !s.ask(nil, question) {
		if s.st != nil {
			return errors.New("nothing more was changed: answer the question with yes, or give --yes")
		}
		s.forgetCopy()
		return errNotWanted
	}
	if s.st != nil {
		return nil
	}
	source := r.store.Dir
	if s.o.TokenFile != "" {
		source = "--token-file"
	}
	st := &state.Restore{ID: callName(), Region: r.plan.Metadata.Region, StartedAt: time.Now().UTC().Truncate(time.Second),
		Backup: b.ID, BackupTime: b.StartedAt, BackupIndex: b.RaftIndex, First: config.NodeKey(s.first.node),
		Begun: stepAsk, Done: stepAsk, TokenSource: source}
	if err := r.store.SaveRestore(st); err != nil {
		return err
	}
	s.st = st
	return nil
}

// notAsked are the servers under inventory.decommission that no step connected to: those with
// unreachable: true, and those that the list of the installed nodes does not know, neither as
// installed nor as removed.
func (r *Runner) notAsked() []string {
	var names []string
	for _, d := range r.decom {
		if d.Role == config.RoleMaster && d.Unreachable {
			names = append(names, config.NodeKey(&d.NodeConfig))
		}
	}
	for _, d := range r.unlisted {
		if d.Role != config.RoleClient && (r.installed == nil || r.installed.RemovedAs(&d.NodeConfig) == nil) {
			names = append(names, config.NodeKey(&d.NodeConfig))
		}
	}
	return names
}

// nodeNames are the names of nodes in one line.
func nodeNames(ts []*target) string {
	names := make([]string, 0, len(ts))
	for _, t := range ts {
		names = append(names, config.NodeKey(t.node))
	}
	return strings.Join(names, ", ")
}

func byteSize(n int64) string {
	if n < 1<<20 {
		return fmt.Sprintf("%d bytes", n)
	}
	return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
}
