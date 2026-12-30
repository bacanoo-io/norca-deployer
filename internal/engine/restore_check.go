// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/firewall"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const latestBackup = "latest"

// copyLimit is how long the copy of a backup may take. A state of many gigabytes over a slow line
// needs hours.
const copyLimit = 12 * time.Hour

// backupFacts is what the norca program says about a backup that it copied and checked.
type backupFacts struct {
	ID           string
	Region       string
	StartedAt    time.Time
	NorcaVersion string
	RaftIndex    uint64
	Size         int64
	SignedBy     string
	HasKeyring   bool
	// MissingKeys are the root keys that the state needs and that the keyring of the backup lacks.
	MissingKeys       []struct{ KeyID, NeededFor string }
	EphemeralDiskJobs []struct{ Namespace, JobID, TaskGroup string }
}

// check is the first step. It changes nothing on a node: all that can stop a restore is found
// here, before a server starts.
func (s *restoreRun) check(ctx context.Context) error {
	r := s.r
	const nothing = "(nothing was changed)"
	if err := r.newLogins(ctx); err != nil {
		return fmt.Errorf("SSH login %s: %w", nothing, err)
	}
	s.masters, s.clients = r.targets(r.plan.Inventory.Masters, true), r.targets(r.plan.Inventory.Clients, false)
	all := slices.Concat(s.masters, s.clients)
	r.printf("    Connecting to the nodes and detecting their hosts (%d nodes)...\n", len(all))
	r.openBastions(ctx)
	r.probeAll(ctx, all)
	if ctx.Err() != nil {
		return interrupted(ctx, "the first change")
	}
	if err := s.changedKeys(); err != nil {
		return err
	}
	if err := collect(s.masters); err != nil {
		return fmt.Errorf("a restore needs an answer of every server %s: %w\n%s", nothing, err, s.serverGone())
	}
	for _, t := range s.clients {
		if t.err != nil {
			s.leftOut = append(s.leftOut, config.NodeKey(t.node))
			r.printf("    [WARN] The client %s is left out: %v\n", config.NodeKey(t.node), t.err)
		}
	}
	s.clients = slices.DeleteFunc(s.clients, func(t *target) bool { return t.err != nil })

	i := slices.IndexFunc(s.masters, func(t *target) bool {
		if s.st != nil {
			return config.NodeKey(t.node) == s.st.First
		}
		return isVoter(t.node)
	})
	if i < 0 && s.st != nil {
		return fmt.Errorf("the restore began with the server %s, which the plan does not have any more %s. Put it back. %s", s.st.First, nothing, s.giveUp())
	}
	if i < 0 {
		return fmt.Errorf("the plan has no server with the role voter %s", nothing)
	}
	s.first = s.masters[i]
	if err := s.noCluster(ctx); err != nil {
		return err
	}

	all = slices.Concat(s.masters, s.clients)
	for _, check := range []func() error{
		func() error { return r.resolveAddresses(s.masters, all) },
		func() error { return r.checkFacts(all) },
		func() error { return r.resolveMigrationAddresses(all) },
		s.checkDisks,
		func() error { return r.checkClusterCA(s.masters) },
		s.clientsOfOtherCA,
		func() error { return r.checkGossipKey(s.masters) },
		func() error { return r.checkCAKey(all) },
		func() error { return r.checkLibvirtCA(all) },
		func() error { return r.resolveArtifacts(all) },
		func() error { return s.canForward(ctx) },
		s.readToken,
		func() (err error) { s.tool, err = r.tools.find(ctx, s.o.NorcaBinary); return err },
		func() error { return s.fetch(ctx) },
	} {
		if err := check(); err != nil {
			if !strings.Contains(err.Error(), nothing) {
				err = fmt.Errorf("%w %s", err, nothing)
			}
			return err
		}
		if ctx.Err() != nil {
			return interrupted(ctx, "the first change")
		}
	}
	return nil
}

// serverGone is the way on when the machine of a server does not come back.
func (s *restoreRun) serverGone() string {
	first := ""
	if s.st != nil {
		first = fmt.Sprintf(". Only %s, the first server, must stay in the plan, so build its machine again", s.st.First)
	}
	return "If a machine is gone for good, build it again, or move its server from inventory.masters to inventory.decommission, with unreachable: true" + first
}

// changedKeys names the nodes with another host key than the recorded one. A rebuilt server has
// one, but a machine that only says it is the server has one too. So the user names each node.
func (s *restoreRun) changedKeys() error {
	var servers, clients []string
	for _, t := range slices.Concat(s.masters, s.clients) {
		line := config.NodeKey(t.node)
		if changed, ok := errors.AsType[*connector.ChangedHostKeyError](t.err); ok {
			line += " shows the key " + changed.Fingerprint
		} else if t.err != nil && strings.Contains(t.err.Error(), "no common algorithm for host key") {
			line += " has no key of the recorded type any more" // SSH asks for the known types only
		} else {
			continue
		}
		if t.isMaster {
			servers = append(servers, line)
		} else {
			clients = append(clients, line)
		}
	}
	const accept = "Compare each fingerprint with the one on the console of the machine (ssh-keygen -lf). " +
		"If it was built again, give --accept-new-host-key with its name, once for each node"
	if len(servers) > 0 {
		return fmt.Errorf("nodes have another host key than before (nothing was changed):\n - %s\n%s",
			strings.Join(append(servers, clients...), "\n - "), accept)
	}
	for _, line := range clients {
		s.r.printf("    [WARN] The client %s, another one than before. %s\n", line, accept)
	}
	return nil
}

// noCluster refuses when a server of the region still runs or has the state of a cluster, which a
// restore does not know. What this restore started itself is its own.
func (s *restoreRun) noCluster(ctx context.Context) error {
	r := s.r
	opened := s.st != nil && s.st.Begun >= stepOpen // the servers may run, and the clients follow them
	if err := r.askRunning(s.masters); err != nil {
		return err
	}
	type found struct {
		closed *firewall.Closed
		// state is the directory with the state of a cluster, config a configuration of an agent,
		// and dirs are all places where a state can be.
		state, config string
		dirs          []string
	}
	of := make([]found, len(s.masters))
	r.eachNode(s.masters, func(t *target) {
		f := &of[slices.Index(s.masters, t)]
		if f.closed, t.err = firewall.ReadClosed(t.conn, t.isWindows()); t.err != nil {
			return
		}
		dirs := []string{raftDir(t)}
		var data []agentData
		if data, t.err = configuredData(t.conn, t.serviceManager(), t.paths); t.err != nil {
			return
		}
		for _, d := range data {
			f.config = cmp.Or(f.config, d.file)
			if d.raft != "" && !slices.Contains(dirs, d.raft) {
				dirs = append(dirs, d.raft)
			}
		}
		f.dirs = dirs
		for _, dir := range dirs {
			there := false
			if there, t.err = t.conn.FileExists(dir); t.err != nil {
				return
			}
			if there {
				f.state = dir
				return
			}
		}
	})
	if err := collect(s.masters); err != nil {
		return fmt.Errorf("cannot tell whether a server belongs to a cluster (nothing was changed): %w", err)
	}
	// Before the first server starts, a run that stopped can have left a file system that it made.
	if s.st == nil || s.st.Begun != stepPrepare && !opened {
		if err := s.refuseUnmounted(s.masters, func(t *target) []string { return of[slices.Index(s.masters, t)].dirs }); err != nil {
			return fmt.Errorf("nothing was changed: %w", err)
		}
	}
	ended, err := r.store.EndedRestore(r.plan.Metadata.Region)
	if err != nil {
		return err
	}

	var alive []string
	for i, t := range s.masters {
		c, key := of[i].closed, config.NodeKey(t.node)
		mine := s.st != nil && c != nil && c.ID == s.st.ID
		if c != nil && !mine && c.ID != ended {
			return fmt.Errorf("%s: %w", key, restoreRuns(c, t.conn, t.serviceManager(), t.paths))
		}
		if !mine {
			t.closed = c // of the restore before this one
		}
		if s.st != nil && t == s.first && of[i].state == "" && s.st.Done >= stepStartFirst {
			if opened {
				return fmt.Errorf("the first server %s has lost its state after the other servers could join it (nothing was changed). "+
					"If they have the state, remove %s and apply. If they have not, begin the restore again. %s", key, r.store.RestorePath(s.st.Region), s.giveUp())
			}
			r.printf("    The first server %s has no state any more. The restore begins again from step %d\n", key, stepPrepare)
			s.begun, s.st.Begun, s.st.Done, s.st.Accessor = stepAsk, stepAsk, stepAsk, ""
			if err := r.store.SaveRestore(s.st); err != nil {
				return err
			}
		}
		// Without its file, a first server that stands still is known by the step only: this
		// directory looked at it before it started there, and a cluster that lives has an agent.
		if opened || t == s.first && (mine || s.st != nil && c == nil && !t.wasRunning && s.st.Begun >= stepStartFirst) {
			continue
		}
		switch {
		case t.wasRunning:
			alive = append(alive, key+" runs an agent")
		case of[i].state != "":
			alive = append(alive, key+" has the state of a cluster in "+of[i].state)
		case s.st == nil && of[i].config != "":
			s.noState = append(s.noState, fmt.Sprintf("%s has the configuration of an agent (%s) and no state of a cluster", key, of[i].config))
		}
	}
	left, err := s.leftServers()
	if err != nil {
		return err
	}
	alive = append(alive, left...)
	if !opened {
		found, err := s.clientsWithLeader(ctx)
		if err != nil {
			return err
		}
		alive = append(alive, found...)
	}
	if len(alive) == 0 {
		return nil
	}
	return fmt.Errorf("a restore builds a new cluster, and the region still has servers (nothing was changed):\n - %s\n"+
		"If the cluster lives, restore into it: norca operator backup restore -full BACKUP-ID\n"+
		"If it is lost for good, stop these agents and move their data directories away, and run the restore again",
		strings.Join(alive, "\n - "))
}

func raftDir(t *target) string {
	return joinPath(t.paths, joinPath(t.paths, t.paths.DataDir, "server"), "raft")
}

// leftServers asks the servers that the plan had before and decommissions now. One that runs can
// still have the clients.
func (s *restoreRun) leftServers() (alive []string, err error) {
	r := s.r
	for _, d := range r.decom {
		if d.Role != config.RoleMaster || d.Unreachable {
			continue
		}
		t, key := r.target(&d.NodeConfig, true), config.NodeKey(&d.NodeConfig)
		if err = r.openTarget(t); err == nil {
			if err = r.askRunning([]*target{t}); err == nil && t.wasRunning {
				alive = append(alive, key+", which the plan decommissions, runs an agent")
			}
			_ = t.conn.Close()
		}
		if err != nil {
			return nil, fmt.Errorf("nobody can tell whether the server %s still runs, which the plan decommissions (nothing was changed): %w. "+
				"If its machine is gone for good, set unreachable: true in its entry", key, err)
		}
	}
	return alive, nil
}

// clientsWithLeader are the clients that still find a leader: a server lives of which the plan
// and the state directory know nothing.
func (s *restoreRun) clientsWithLeader(ctx context.Context) ([]string, error) {
	r := s.r
	leaders, errs := make([]string, len(s.clients)), make([]error, len(s.clients))
	r.eachNode(s.clients, func(t *target) {
		i := slices.Index(s.clients, t)
		if t.wasRunning = t.serviceManager().IsRunning(t.conn); !t.wasRunning {
			errs[i] = connector.Answers(t.conn)
			return
		}
		// An agent that starts just now does not answer yet.
		errs[i] = r.waitUntil(ctx, 0, "an answer of its agent whether it has a server", func() (bool, string) {
			status, body, err := t.cli(r, "").api(reads, http.MethodGet, leaderPath, nil)
			if status == http.StatusOK && json.Unmarshal([]byte(body), &leaders[i]) == nil {
				return true, ""
			}
			if status > 0 {
				return true, "" // it has no server that could answer
			}
			return false, err.Error()
		})
	})
	var alive []string
	for i, t := range s.clients {
		switch key := config.NodeKey(t.node); {
		case errs[i] != nil:
			return nil, fmt.Errorf("the client %s: %w (nothing was changed). Stop its agent, and run the restore again: its tasks go on", key, errs[i])
		case leaders[i] != "":
			alive = append(alive, fmt.Sprintf("the client %s has a leader at %s", key, leaders[i]))
		}
	}
	return alive, nil
}

// clientsOfOtherCA finds the clients that do not trust the servers of this restore. That is no
// fault when the state directory is lost: a later step gives them the new CA.
func (s *restoreRun) clientsOfOtherCA() error {
	r := s.r
	s.otherCA, s.oldCAs = nil, nil
	if !r.plan.Security.TLSEnabled {
		return nil
	}
	for _, t := range s.clients {
		certs, err := nodeCAs(t.conn, joinPath(t.paths, t.paths.TLSDir, "ca.pem"))
		if err != nil {
			return fmt.Errorf("cannot tell which CA the client %s trusts: %w", config.NodeKey(t.node), err)
		}
		if len(certs) > 0 && (r.ca == nil || !slices.ContainsFunc(certs, r.ca.Certificate.Equal)) {
			s.otherCA = append(s.otherCA, config.NodeKey(t.node))
			s.oldCAs = append(s.oldCAs, certs...)
		}
	}
	return nil
}

// apiAddress is the address of the API as the first server sees it.
func (s *restoreRun) apiAddress() string {
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(s.r.plan.Network.Ports.HTTP))
}

// canForward finds an SSH server that forbids the way to the API of the first server. Nobody
// listens there yet, so any other error says nothing.
func (s *restoreRun) canForward(ctx context.Context) error {
	_, stop, err := s.r.tools.forward(ctx, s.first.conn, s.apiAddress())
	if err == nil {
		stop()
	}
	if errors.Is(err, connector.ErrNoForwarding) {
		return fmt.Errorf("the restore reaches the API of %s through its SSH server: %w. Set AllowTcpForwarding to local there, at least for this login",
			config.NodeKey(s.first.node), err)
	}
	return nil
}

// readToken finds the management token of the backup.
func (s *restoreRun) readToken() error {
	r, acl := s.r, s.r.plan.Security.ACL
	if acl == nil || !acl.Enabled {
		return nil
	}
	const give = "Give the management token of the cluster from the time of the backup with --token-file"
	if s.o.TokenFile != "" {
		token, ok, err := r.store.ReadUserSecret(s.o.TokenFile)
		if err == nil && (!ok || token == "") {
			err = errors.New("it has no token")
		}
		if err != nil {
			return fmt.Errorf("--token-file %s: %w", s.o.TokenFile, err)
		}
		s.token = token
	} else {
		file := r.plan.ResolveLocalPath(acl.ManagementTokenOutput)
		token, ok, err := r.store.ReadSecret(file)
		if err != nil {
			return fmt.Errorf("the management token: %w. %s", err, give)
		}
		if !ok || token == "" {
			return fmt.Errorf("this directory has no management token (%s). %s", file, give)
		}
		s.token = token
	}
	return nil
}

var backupIDRe = regexp.MustCompile(`^(\d{4})(\d{2})(\d{2})T\d{6}Z-\d+$`)

// backupFolder is the folder of a backup below the prefix of its destination.
func backupFolder(id string) string {
	m := backupIDRe.FindStringSubmatch(id)
	return path.Join(m[1], m[2], m[3], id)
}

// from is the address of the backup, or of all backups of the region when the newest one is meant.
func (s *restoreRun) from() (*url.URL, error) {
	id := s.o.Backup
	if id != "" && id != latestBackup && !backupIDRe.MatchString(id) {
		return nil, fmt.Errorf("--backup %q is no ID of a backup, and not %q", id, latestBackup)
	}
	base, err := s.destination()
	if err != nil {
		return nil, err
	}
	last := path.Base(base.Path)
	switch {
	case backupIDRe.MatchString(last) && (id == "" || id == last):
		return base, nil
	case backupIDRe.MatchString(last):
		return nil, fmt.Errorf("--from names the backup %s, and --backup says %s", last, id)
	case id == "":
		return nil, errors.New("--backup is missing: the ID of a backup, or latest")
	case id == latestBackup:
		base.Path += "/"
	default:
		base.Path += "/" + backupFolder(id)
	}
	return base, nil
}

// destination is the address of the backups of the region, without a slash at its end.
func (s *restoreRun) destination() (*url.URL, error) {
	if s.o.From != "" {
		u, err := url.Parse(s.o.From)
		switch {
		case err != nil:
			return nil, errors.New("--from is no address: use s3://BUCKET/PREFIX or file:///DIRECTORY")
		case u.User != nil:
			return nil, errors.New("--from has a login in it. The norca program takes the login from the environment or from --credentials-file")
		case u.Scheme == "s3" && u.Host != "", u.Scheme == "file" && u.Path != "":
			u.Path, u.RawPath = strings.TrimSuffix(u.Path, "/"), ""
			return u, nil
		}
		return nil, fmt.Errorf("--from %s: use s3://BUCKET/PREFIX or file:///DIRECTORY", s.o.From)
	}
	b := s.r.plan.Backup
	if b == nil || b.Destination.Type == "" {
		return nil, errors.New("the plan has no backup section, so --from must name the backups of the region")
	}
	prefix := b.Destination.Prefix
	if prefix == "" {
		prefix = "norca/${region}" // the default of Norca
	}
	prefix = strings.Trim(strings.ReplaceAll(prefix, "${region}", s.r.plan.Metadata.Region), "/")
	if b.Destination.Type == "directory" {
		return fileURL(path.Join(filepath.ToSlash(b.Destination.Path), prefix)), nil
	}
	return &url.URL{Scheme: "s3", Host: b.Destination.Bucket, Path: strings.TrimSuffix("/"+prefix, "/")}, nil
}

// fileURL is the address of a directory of this machine, as the norca program reads it.
func fileURL(dir string) *url.URL {
	dir = filepath.ToSlash(dir)
	if rest, ok := strings.CutPrefix(dir, "//"); ok {
		host, p, _ := strings.Cut(rest, "/")
		return &url.URL{Scheme: "file", Host: host, Path: "/" + p}
	}
	if !strings.HasPrefix(dir, "/") {
		dir = "/" + dir // C:/backups
	}
	return &url.URL{Scheme: "file", Path: dir}
}

// The files of the copy of the backup, in its directory.
const (
	copyDir     = "copy"
	factsFile   = "backup.json" // comes last, so the copy is complete when it is there
	trustedFile = "trusted-keys.pem"
)

func (s *restoreRun) copyFile(name string) string {
	return filepath.Join(s.r.store.RestoreDir(s.r.plan.Metadata.Region), name)
}

func (s *restoreRun) forgetCopy() {
	if err := os.RemoveAll(s.copyFile("")); err != nil {
		s.r.printf("    [WARN] The copy of the backup is left: %v\n", err)
	}
}

// fetch copies the backup to this machine and has the norca program check all of it: its
// checksums, the identity, the signature, the region and the version. Each later step uses the
// copy, so the restore cannot fail any more for what the backup is.
func (s *restoreRun) fetch(ctx context.Context) (err error) {
	r, region := s.r, s.r.plan.Metadata.Region
	trusted := r.backupSigning.trustedKeys
	if len(trusted) == 0 && !s.o.AllowUnsigned {
		return errors.New("the plan has no backup.signing.trusted_keys, so nobody can check who wrote the backup: " +
			"everybody who can write to its store can have done it. Go on with --allow-unsigned if you trust the store")
	}
	if s.st != nil {
		if facts, err := s.readFacts(); err == nil && facts.ID == s.st.Backup {
			s.backup = facts
		}
	}
	if s.backup == nil {
		if err := os.RemoveAll(s.copyFile("")); err != nil {
			return fmt.Errorf("an old copy of a backup: %w", err)
		}
	}
	if err := os.MkdirAll(s.copyFile(""), 0o700); err != nil {
		return fmt.Errorf("the directory for the copy of the backup: %w", err)
	}
	if len(trusted) > 0 {
		if err := os.WriteFile(s.copyFile(trustedFile), []byte(strings.Join(trusted, "\n")+"\n"), 0o600); err != nil {
			return fmt.Errorf("the trusted keys: %w", err)
		}
	}
	if s.backup != nil {
		return nil
	}
	defer func() {
		if err != nil {
			s.forgetCopy()
		}
	}()
	from, err := s.from()
	if err != nil {
		return err
	}
	r.printf("    Copying the backup from %s and checking it...\n", from)
	args := append(s.backupArgs(from), "-copy-to", s.copyFile(copyDir), "-json")
	if from.Scheme == "s3" {
		args = append(args, s.storeArgs()...)
	}
	ctx, cancel := context.WithTimeout(ctx, copyLimit)
	defer cancel()
	out, warnings, err := r.tools.call(ctx, s.tool, toolAccess{Region: region}, args...)
	s.warn(warnings)
	if err != nil {
		err = fmt.Errorf("the backup cannot be copied from %s: %w", from, err)
		if s.o.From == "" && ctx.Err() == nil {
			err = fmt.Errorf("%w\nIf this machine does not reach the destination of the plan, bring the folder of the backup here and name it with --from file:///DIRECTORY", err)
		}
		return err
	}
	facts := &backupFacts{}
	if err := json.Unmarshal([]byte(out), facts); err != nil {
		return fmt.Errorf("the answer of the norca program about the backup: %w", err)
	}
	if want := s.o.Backup; !backupIDRe.MatchString(facts.ID) || facts.Region != region || backupIDRe.MatchString(want) && facts.ID != want {
		return fmt.Errorf("the norca program copied the backup %q of the region %q, and this is not the wanted one", facts.ID, facts.Region)
	}
	if len(trusted) > 0 && facts.SignedBy == "" {
		return errors.New("the norca program does not say which of the backup.signing.trusted_keys signed the backup")
	}
	if err := os.WriteFile(s.copyFile(factsFile), []byte(out), 0o600); err != nil {
		return fmt.Errorf("what the backup is: %w", err)
	}
	s.backup = facts
	return nil
}

func (s *restoreRun) readFacts() (*backupFacts, error) {
	data, err := os.ReadFile(s.copyFile(factsFile))
	facts := &backupFacts{}
	if err == nil {
		err = json.Unmarshal(data, facts)
	}
	return facts, err
}

// backupArgs are the arguments of both calls that read the backup.
func (s *restoreRun) backupArgs(from *url.URL) []string {
	args := []string{"operator", "backup", "restore-bootstrap", "-region", s.r.plan.Metadata.Region, "-age-identity", s.o.AgeIdentity, "-from", from.String()}
	if len(s.r.backupSigning.trustedKeys) > 0 {
		args = append(args, "-trusted-keys", s.copyFile(trustedFile))
	}
	return args
}

// storeArgs are the arguments for an S3 store.
func (s *restoreRun) storeArgs() []string {
	var args []string
	add := func(flag, value string) {
		if value != "" {
			args = append(args, flag, value)
		}
	}
	if b := s.r.plan.Backup; b != nil && b.Destination.Type != "directory" {
		add("-endpoint", b.Destination.Endpoint)
		if b.Destination.ForcePathStyle {
			args = append(args, "-force-path-style")
		}
	}
	add("-s3-region", s.o.S3.Region)
	add("-credentials-file", s.o.S3.CredentialsFile)
	add("-profile", s.o.S3.Profile)
	add("-ca-file", s.o.S3.CAFile)
	return args
}
