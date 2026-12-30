// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/backupstore"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/disks"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// withLogin gives the backup destination of a plan a login of the plan, a region and a CA.
func (c *lostCluster) withLogin() backupstore.Login {
	c.t.Helper()
	d := &c.plan.Backup.Destination
	d.Auth = &config.BackupAuthConfig{Type: config.BackupAuthKeys, AccessKey: "AKFindMe", SecretKey: "SecretFindMe", SessionToken: "TokenFindMe"}
	d.Region, d.CAFile = "here-1", "store-ca.pem"
	if err := os.WriteFile(filepath.Join(c.plan.BaseDir(), d.CAFile), otherCA(c.t), 0o600); err != nil {
		c.t.Fatal(err)
	}
	return backupstore.Login{AccessKey: "AKFindMe", SecretKey: "SecretFindMe", SessionToken: "TokenFindMe"}
}

// The login of the plan opens the store for the copy, and the new servers get it as in an apply.
// Nothing else sees it, also when the store refuses it.
func TestRestore_LoginOfThePlan(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	login := c.withLogin()
	refuse, caOfCopy := true, ""
	c.failCall = func(args []string) error {
		if i := slices.Index(args, "-ca-file"); i >= 0 {
			data, err := os.ReadFile(args[i+1])
			if err != nil {
				return err
			}
			caOfCopy = string(data)
		}
		if refuse {
			return errors.New("Access Denied")
		}
		return nil
	}
	// A machine that somebody used before: its login goes when no agent can need it.
	former := backupstore.CredentialsFile([]backupstore.Profile{{Name: "former", AccessKey: "AKOld", SecretKey: "SecretOld"}})
	c.hosts["10.0.0.2"].files[nodeLogins] = former

	shown := ""
	res := c.restore(nil)
	if shown += res.out + res.err.Error(); !strings.Contains(shown, "Access Denied") || c.changes != 0 {
		t.Fatalf("%v, events %q", res.err, c.events)
	}
	for _, h := range []string{"10.0.0.1", "10.0.0.3"} {
		if data, _ := c.hosts[h].file(nodeLogins); data != nil {
			t.Errorf("%s has a login after step 1", h)
		}
	}
	refuse, c.breakAt = false, 7
	res = c.restore(nil)
	if shown += res.out + res.err.Error(); c.unfinished() == nil {
		t.Fatal(res.err)
	}
	for path, text := range filesBelow(t, filepath.Join(c.plan.BaseDir(), config.StateDirName)) {
		if strings.Contains(text, "FindMe") {
			t.Errorf("%s has a part of the login", path)
		}
	}
	res = c.restore(nil)
	if shown += res.out; res.err != nil {
		t.Fatal(res.err)
	}
	c.complete()

	if strings.Contains(shown, "FindMe") || !strings.Contains(shown, `that of the backup destination "dr" of the plan`) {
		t.Errorf("the output:\n%s", shown)
	}
	for i, call := range c.calls {
		if copies := strings.Contains(call, "-copy-to"); copies != (c.access[i].store != nil) || copies && *c.access[i].store != login ||
			copies != strings.Contains(call, " -s3-region here-1 -ca-file ") || strings.Contains(call, "FindMe") {
			t.Errorf("%s got %+v", call, c.access[i])
		}
	}
	if !strings.Contains(caOfCopy, "BEGIN CERTIFICATE") {
		t.Errorf("the CA for the copy: %q", caOfCopy)
	}
	for _, m := range c.plan.Inventory.Masters {
		data, _ := c.hosts[m.Host].file(nodeLogins)
		if got, err := backupstore.ReadProfile(data, "dr"); err != nil || got != login || strings.Contains(string(data), "former") {
			t.Errorf("%s: the login of the server: %v", m.Host, err)
		}
		conf, _ := c.hosts[m.Host].file(agentConfig)
		if !strings.Contains(string(conf), "backup-credentials") || strings.Contains(string(conf), "FindMe") {
			t.Errorf("%s: its configuration\n%s", m.Host, conf)
		}
	}
	if data, _ := c.hosts["10.0.0.4"].file(nodeLogins); data != nil {
		t.Error("a client has the login")
	}
}

// A login that cannot be read stops the restore before it asks a node or the store.
func TestRestore_LoginNotRead(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		c := newLostCluster(t, restorePlan)
		c.plan.Backup.Enabled = enabled
		c.plan.Backup.Destination.Auth = &config.BackupAuthConfig{Type: config.BackupAuthFile, File: "none.ini"}
		if res := c.restore(nil); res.err == nil || !strings.Contains(res.err.Error(), "none.ini not found") || c.changes != 0 || len(c.calls) != 0 {
			t.Errorf("enabled %v: %v, calls %q", enabled, res.err, c.calls)
		}
	}
}

// What of the plan a store gets. A login goes to the buckets that it is for, and to no other.
func TestRestore_StoreAccess(t *testing.T) {
	auth := func(name string) *config.BackupAuthConfig {
		return &config.BackupAuthConfig{Type: config.BackupAuthKeys, AccessKey: "AK" + name, SecretKey: "secret-of-" + name}
	}
	plan := &config.DeploymentPlan{Metadata: config.MetadataConfig{Region: "eu"}, Backup: &config.BackupConfig{Destinations: []config.BackupDestinationConfig{
		{Name: "nas", Type: "directory", Path: "/mnt/nas"},
		{Name: "a", Endpoint: "https://a", Bucket: "one", Region: "ra", Auth: auth("a")},
		{Name: "b", Type: "s3", Endpoint: "https://b", Bucket: "two", Prefix: "x/${region}", ForcePathStyle: true, Auth: auth("b")},
		{Name: "c", Type: "s3", Endpoint: "https://c", Bucket: "two", Prefix: "/", Auth: auth("c")},
		{Name: "d", Type: "s3", Bucket: "four"},
		{Name: "e", Type: "s3", Bucket: "five", CAFile: "none.pem"},
	}}}
	for _, tc := range []struct {
		from  string
		flags func(o *RestoreOptions)
		args  string
		login string // the access key
	}{
		{from: "s3://one/norca/eu/2026/12/24/" + restoredID, args: "-endpoint https://a -s3-region ra", login: "AKa"},
		{from: "s3://two/x/eu", args: "-endpoint https://b -force-path-style", login: "AKb"},
		{from: "s3://two/x/eu-2", args: "-endpoint https://c", login: "AKc"},
		{from: "s3://one/copy", args: "-endpoint https://a -s3-region ra", login: "AKa"},
		{from: "s3://other/norca/eu", args: "-endpoint https://a"},
		{from: "s3://four/norca/eu", args: ""},
		{from: "s3://five/norca/eu", flags: func(o *RestoreOptions) { o.S3.CAFile = "my.pem" }, args: "-ca-file my.pem"},
		{from: "s3://one/norca/eu", flags: func(o *RestoreOptions) { o.S3.CredentialsFile = "creds" }, args: "-endpoint https://a -s3-region ra -credentials-file creds"},
		{from: "s3://one/norca/eu", flags: func(o *RestoreOptions) { o.S3.Profile = "p" }, args: "-endpoint https://a -s3-region ra -profile p"},
		{from: "s3://one/norca/eu", flags: func(o *RestoreOptions) { o.S3.Region, o.S3.CAFile = "r9", "my.pem" }, args: "-endpoint https://a -s3-region r9 -ca-file my.pem", login: "AKa"},
	} {
		r := NewRunner(plan, nil)
		s := &restoreRun{r: r}
		if tc.flags != nil {
			tc.flags(&s.o)
		}
		from, err := url.Parse(tc.from)
		if err != nil {
			t.Fatal(err)
		}
		var args []string
		var login *backupstore.Login
		captureStdout(t, func() { args, login, err = s.storeAccess(from) })
		got := ""
		if login != nil {
			got = login.AccessKey
		}
		if err != nil || strings.Join(args, " ") != tc.args || got != tc.login {
			t.Errorf("%s: %q, the login %q, %v", tc.from, args, got, err)
		}
	}

	s := &restoreRun{r: NewRunner(plan, nil), o: RestoreOptions{Backup: "latest"}}
	if u, err := s.from(); err != nil || u.String() != "file:///mnt/nas/norca/eu/" {
		t.Errorf("the first destination: %v, %v", u, err)
	}
	plan.Backup = nil
	if args, login, err := s.storeAccess(&url.URL{Scheme: "s3", Host: "one"}); len(args) != 0 || login != nil || err != nil {
		t.Errorf("without a backup section: %q, %v", args, err)
	}
}

// The norca program gets the login of the plan alone, and shows no part of it.
func TestRunTool_LoginOfThePlan(t *testing.T) {
	t.Setenv("AWS_SESSION_TOKEN", "token-of-another-login")
	t.Setenv("AWS_PROFILE", "other")
	t.Setenv("MINIO_ACCESS_KEY", "other")
	r := toolRunner(t, "")
	access := toolAccess{store: &backupstore.Login{AccessKey: "AKFindMeToo", SecretKey: "SecretFindMe"}}
	out, _, err := r.runTool(t.Context(), thisProgram(t, "env"), access, "operator", "x")
	if err != nil || strings.Contains(out, "FindMe") || strings.Contains(out, "AWS_SESSION_TOKEN") || strings.Contains(out, "AWS_PROFILE") || strings.Contains(out, "MINIO_") ||
		!strings.Contains(out, "AWS_ACCESS_KEY_ID="+mark) || !strings.Contains(out, "AWS_SECRET_ACCESS_KEY="+mark) {
		t.Errorf("%v\n%s", err, out)
	}
	if env := access.env(); !slices.Contains(env, "AWS_ACCESS_KEY_ID=AKFindMeToo") || !slices.Contains(env, "AWS_SECRET_ACCESS_KEY=SecretFindMe") {
		t.Error("the program does not get the login")
	}
	if _, _, err := r.runTool(t.Context(), thisProgram(t, "env"), access, "operator", "-x=SecretFindMe"); err == nil || strings.Contains(err.Error(), "FindMe") {
		t.Errorf("the login in an argument: %v", err)
	}
}

// A store that is down stops an apply, and never a restore: the region has no servers.
func TestRestore_StoreDown(t *testing.T) {
	c := newLostCluster(t, restorePlan)
	c.withLogin()
	c.wrap = func(_ string, conn connector.Connector) connector.Connector {
		return dialHost{conn, func(context.Context, string) (net.Conn, error) { return nil, errors.New("no route") }}
	}
	res := c.restore(func(o *RestoreOptions) { o.From = "file:///copy/eu" })
	if res.err != nil {
		t.Fatal(res.err)
	}
	c.complete()
	if n := strings.Count(res.out, `backup destination "dr"`); n != 3 || !strings.Contains(res.out, "The restore goes on, but the backups of the new cluster fail") {
		t.Errorf("%d warnings:\n%s", n, res.out)
	}
}

// A directory whose file system is not mounted is no store without a backup. The norca program is
// not asked then, and nothing changes.
func TestRestore_DirectoryNotMounted(t *testing.T) {
	directory := func(c *lostCluster) {
		c.plan.Backup.Destination = config.BackupDestinationConfig{Name: "nas", Type: "directory", Path: "/srv/backups/"}
	}
	t.Run("a mount of this machine", func(t *testing.T) {
		for from, place := range map[string]string{"": "/srv/backups/norca/eu", "file:///copy/eu/": "/copy/eu"} {
			c := newLostCluster(t, restorePlan)
			directory(c)
			asked := ""
			c.missingMount = func(dir string) (string, error) { asked = dir; return "/srv", nil }
			res := c.restore(func(o *RestoreOptions) { o.From = from })
			if res.err == nil || !strings.Contains(res.err.Error(), "has a mount at /srv, which is not mounted now") || asked != place || len(c.calls) != 0 || c.changes != 0 {
				t.Errorf("%q: %v, asked for %q, calls %q", from, res.err, asked, c.calls)
			}
			c.missingMount = func(string) (string, error) { return "", errLateDirectory }
			if res := c.restore(func(o *RestoreOptions) { o.From = from }); !errors.Is(res.err, errLateDirectory) || len(c.calls) != 0 {
				t.Errorf("%q: %v, calls %q", from, res.err, c.calls)
			}
		}
	})

	// The first server has the backups of the old cluster on a disk of the storage block.
	onDisk := func(t *testing.T) (*lostCluster, *fakeDisks) {
		c, nodes := newLostDisks(t)
		directory(c)
		for i := range c.plan.Inventory.Masters {
			c.plan.Inventory.Masters[i].StorageDevices = nil
		}
		c.plan.Storage[0].Hosts = []string{"c1"}
		c.plan.Storage = append(c.plan.Storage, config.StorageConfig{Name: "srv", Hosts: []string{"s1"}, Device: byID + "data-1", Filesystem: "xfs", Mount: "/srv", Adopt: true})
		f := nodes["10.0.0.1"]
		f.disks[0].uuid, f.disks[0].fs = oldUUID, "xfs"
		return c, f
	}
	t.Run("a disk of this machine", func(t *testing.T) {
		c, f := onDisk(t)
		c.plan.Inventory.Masters[0].Connection.Mode = "local"
		c.answerNo = true
		res := c.restore(nil)
		if res.err == nil || !strings.Contains(res.err.Error(), "data-1 is not mounted at /srv") || len(c.calls) != 0 || c.changes != 0 {
			t.Errorf("%v, calls %q", res.err, c.calls)
		}
		f.mounts["/srv"] = f.disks[0]
		if res := c.restore(nil); !errors.Is(res.err, errNotWanted) || len(c.calls) != 1 {
			t.Errorf("mounted: %v, calls %q", res.err, c.calls)
		}
	})
	t.Run("a disk of a server", func(t *testing.T) {
		c, _ := onDisk(t)
		c.failCall = func([]string) error { return errors.New("no backup") }
		res := c.restore(nil)
		if res.err == nil || !strings.Contains(res.err.Error(), "s1: "+byID+"data-1 is not mounted at /srv") || !strings.Contains(res.err.Error(), "--from file:///DIRECTORY") || c.changes != 0 {
			t.Errorf("%v", res.err)
		}
	})
}

// The newest backup of another destination can be another one, so a person chooses it.
func TestRestore_OtherDestinations(t *testing.T) {
	const choose = "newest backup can be another one"
	others := []string{choose,
		"\n - far:\n     AGAIN --from s3://far/x/eu\n",
		"\n - nas (this machine needs the directory):\n     AGAIN --from file:///mnt/nas/norca/eu\n",
		"\n - role (the plan has no login for it: put one into the environment, or add --credentials-file):\n     AGAIN --from s3://role/norca/eu\n",
		"\n - twin: --from cannot name it, because dr has the same bucket and prefix. To use it, put it first in the plan\nChoose one, and run its command",
	}
	cluster := func(t *testing.T) *lostCluster {
		c := newLostCluster(t, restorePlan)
		c.plan.Backup.Destinations = []config.BackupDestinationConfig{
			{Name: "far", Type: "s3", Bucket: "far", Prefix: "x/${region}/", Auth: &config.BackupAuthConfig{Type: config.BackupAuthKeys, AccessKey: "AKFindMe", SecretKey: "SecretFindMe"}},
			{Name: "nas", Type: "directory", Path: "/mnt/nas"},
			{Name: "role", Type: "s3", Bucket: "role", Auth: &config.BackupAuthConfig{Type: config.BackupAuthNode}},
			{Name: "twin", Type: "s3", Bucket: "backups", Endpoint: "https://twin.example.com"},
		}
		return c
	}
	check := func(t *testing.T, c *lostCluster, res restoreResult, calls int, want ...string) {
		t.Helper()
		if res.err == nil || len(c.calls) != calls || c.changes != 0 {
			t.Fatalf("%v, calls %q, %d changes", res.err, c.calls, c.changes)
		}
		for _, w := range want {
			if !strings.Contains(res.err.Error()+"\n", w) {
				t.Errorf("no %q in %v", w, res.err)
			}
		}
		if len(want) == 0 && strings.Contains(res.err.Error(), choose) || strings.Contains(res.err.Error(), "FindMe") {
			t.Errorf("got %v", res.err)
		}
	}
	for _, fault := range []string{"no route to host", "the region eu has no backup"} {
		c := cluster(t)
		c.failCall = func([]string) error { return errors.New(fault) }
		check(t, c, c.restore(nil), 1, append(others, fault)...)
		c.calls = nil
		check(t, c, c.restore(func(o *RestoreOptions) { o.From = "s3://far/x/eu" }), 1)
		c.calls, c.plan.Backup.Destinations = nil, nil
		check(t, c, c.restore(nil), 1)
	}
	c := cluster(t)
	c.plan.Backup.Destination = config.BackupDestinationConfig{Name: "dr", Type: "directory", Path: "/srv/backups"}
	c.missingMount = func(string) (string, error) { return "/srv", nil }
	check(t, c, c.restore(nil), 0, "not mounted now", choose, "--credentials-file):\n     AGAIN --from s3://backups/norca/eu\nChoose one")
}

// The question works on this machine, for a directory that is there and one that is not.
func TestMissingMount(t *testing.T) {
	for _, dir := range []string{filepath.ToSlash(t.TempDir()), "/not-there-at-all/x"} {
		if place, err := missingMount(t.Context(), dir); place != "" || err != nil {
			t.Errorf("%s: %q, %v", dir, place, err)
		}
	}
}

// The directory of the backups is on a disk that the same apply mounts. What is below the mount now
// says nothing. After the apply, a disk that is away again is a warning.
func TestBackupDirectory_OnStorage(t *testing.T) {
	c, _ := storeCluster(t)
	c.plan.Backup.Destination = config.BackupDestinationConfig{Name: "nas", Type: "directory", Path: "/srv/backups"}
	c.plan.Storage = []config.StorageConfig{{Name: "srv", Hosts: []string{"s1"}, Device: byID + "srv-1", Filesystem: "xfs", Mount: "/srv"}}
	var f *fakeDisks
	for host, h := range c.hosts {
		d := withDisks(h, "srv-"+host[len(host)-1:])
		d.setFile(disks.FstabPath, "UUID=1 / ext4 defaults 0 1\n")
		if host == "10.0.0.1" {
			f = d
		}
		answerFirst(h, func(cmd string) (string, error, bool) {
			answer := directoryAnswer("", "/srv/backups", "/srv/backups", "yes", "yes")
			if host == "10.0.0.1" {
				answer = directoryAnswer("/srv", "/srv", "/srv", "yes", "no")
			}
			return answer, nil, strings.Contains(cmd, "norca-end")
		})
	}
	r := c.runner()
	if _, err := r.Preview(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	const remark = `backup destination "nas": the path /srv/backups is in the file system storage[srv], which an apply mounts at /srv`
	if n := r.Notes(); len(n.Remarks) != 1 || !strings.Contains(n.Remarks[0], remark) || strings.Contains(strings.Join(n.Warnings, "\n"), "nas") {
		t.Errorf("plan: remarks %q, warnings %q", n.Remarks, n.Warnings)
	}
	if out, err := applyOnce(t, c.runner()); err != nil || strings.Contains(out, "backup destination") || f.mounts["/srv"] == nil {
		t.Fatalf("apply: %v, mounts %v\n%s", err, f.mounts, out)
	}
	for _, h := range c.hosts {
		h.fresh = false
	}
	if out, err := applyOnce(t, c.runner()); err != nil || strings.Count(out, "/etc/fstab has a mount at /srv, which is not mounted now") != 1 {
		t.Errorf("the next apply: %v\n%s", err, out)
	}
}

// A path belongs to the innermost file system, and only one that this run mounts counts.
func TestNodeStorage_MountsNow(t *testing.T) {
	s := &nodeStorage{
		want: []config.StorageConfig{{Name: "srv", Mount: "/srv"}, {Name: "nas", Mount: "/srv/nas"}, {Name: "there", Mount: "/srv/nas/there"}, {Name: "bad", Mount: "/bad"}, {Name: "unknown", Mount: "/unknown"}},
		decided: map[string]disks.Decision{"srv": {Action: disks.Format}, "nas": {Action: disks.Format}, "there": {Action: disks.Keep},
			"bad": {Action: disks.Format, Err: errors.New("in use")}},
	}
	for path, want := range map[string]string{
		"/srv": "srv", "/srv/x/": "srv", "/srv/nas": "nas", "/srv/nas/a/b": "nas", "/srv/nasty": "srv", "/srv/nas/there/a": "", "/bad/x": "", "/unknown/x": "", "/other": "",
	} {
		got := ""
		if c := s.mountsNow(path); c != nil {
			got = c.Name
		}
		if got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
	slices.Reverse(s.want)
	if c := s.mountsNow("/srv/nas/a"); c == nil || c.Name != "nas" {
		t.Errorf("in another order: %v", c)
	}
	if c := (*nodeStorage)(nil).mountsNow("/srv"); c != nil {
		t.Errorf("a node without storage: %v", c)
	}
}
