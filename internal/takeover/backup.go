// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/backupstore"
	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/engine"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The agent finds the login of a backup store in its configuration, in a credentials file, or in
// the variables of its service. An apply writes the first and the last one new, so the plan needs
// the login, or the backups stop.

// BackupStore is what a server has for a destination of its backups besides the configuration.
type BackupStore struct {
	// Login is a secret. It is nil when the server names none, or when it was not read.
	Login *backupstore.Login
	// inConfig and inEnv say where it was. Else it was in a credentials file.
	inConfig, inEnv bool
	// problem is why a login that the server names was not read, "" else.
	problem string
	// CA is the file ca_file, "" without one or when it was not read.
	CA string
}

const destinationKey = "server.backup.destination"

// loginKeys are the keys of a destination that say where its login is. The plan has auth in place
// of them.
var loginKeys = []string{"access_key", "secret_key", "session_token", "credentials_file", "profile"}

// authPlace is where the plan has the login of a destination.
const authPlace = "backup.destination.auth."

// ofDestination takes the path of a key of a destination apart. The name can have a dot.
func ofDestination(path string) (name, key string) {
	rest, ok := strings.CutPrefix(path, destinationKey+".")
	at := strings.LastIndex(rest, ".")
	if !ok || at < 0 {
		return "", ""
	}
	return rest[:at], rest[at+1:]
}

// backupStores reads the logins and the CAs of the S3 destinations of a server.
func (m *machine) backupStores() {
	server := child(m.tree, "server")
	backup := child(server, "backup")
	all := child(backup, "destination")
	if !isTrue(child(server, "enabled")) || !isTrue(child(backup, "enabled")) || all == nil {
		return
	}
	m.BackupStores = map[string]*BackupStore{}
	for i := 0; i < len(all.Content); i += 2 {
		name := all.Content[i].Value
		value := func(key string) string {
			if v := child(all.Content[i+1], key); v != nil {
				return v.Value
			}
			return ""
		}
		if value("type") == config.BackupTypeDirectory {
			continue
		}
		s := &BackupStore{}
		m.BackupStores[name] = s
		if err := m.findLogin(s, value); err != nil {
			s.Login, s.problem = nil, err.Error()
		}
		if file := value("ca_file"); file != "" {
			data, err := m.conn.ReadFile(m.inDir(file))
			if err != nil {
				m.notes = append(m.notes, fmt.Sprintf("the CA of the backup destination %s was not read on %s: %v", name, m.Name, err))
			}
			s.CA = string(data)
		}
	}
}

// findLogin finds the login of a destination in the order of the agent. No error has a part of it.
func (m *machine) findLogin(s *BackupStore, value func(key string) string) error {
	var login backupstore.Login
	switch file := value("credentials_file"); {
	case value("access_key") != "":
		login = backupstore.Login{AccessKey: value("access_key"), SecretKey: value("secret_key"), SessionToken: value("session_token")}
		s.inConfig = true
	case file != "":
		data, err := m.conn.ReadFile(m.inDir(file))
		if err == nil {
			login, err = backupstore.ReadProfile(data, value("profile"))
		}
		if err != nil {
			return fmt.Errorf("the credentials file %s: %w", file, err)
		}
	case slices.Contains(m.Service.Env, envAccessKey) && slices.Contains(m.Service.Env, envSecretKey):
		s.inEnv = true
		var err error
		if login, err = m.envLogin(); err != nil {
			return fmt.Errorf("the variables of the service: %w", err)
		}
	default:
		if names := loginVariables(m.Service.Env); len(names) > 0 {
			s.inEnv = true
			return fmt.Errorf("the service has %s, and an import takes a login only from %s and %s", strings.Join(names, ", "), envAccessKey, envSecretKey)
		}
		if value("profile") != "" {
			return errors.New("it can be in a profile of the usual credentials file of the user, which an import does not read")
		}
		return nil // the drop-ins of the service and the role of the machine stay as they are
	}
	if err := login.Check(); err != nil {
		return err
	}
	s.Login = &login
	return nil
}

const (
	envAccessKey    = "AWS_ACCESS_KEY_ID"
	envSecretKey    = "AWS_SECRET_ACCESS_KEY" //nolint:gosec // G101: the name of a variable
	envSessionToken = "AWS_SESSION_TOKEN"     //nolint:gosec // G101: the name of a variable
)

// loginVariables are those of the variables with which the servers log in to a store. The others,
// such as AWS_REGION, are no login: a server can have the role of its machine.
func loginVariables(names []string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return !engine.IsLoginVariable(name) })
}

// The questions for the values of the three variables: of the process on Linux, and of the service
// on Windows.
const (
	envLoginLinux = `tr '\000' '\n' </proc/%s/environ | grep -E '^AWS_(ACCESS_KEY_ID|SECRET_ACCESS_KEY|SESSION_TOKEN)='
echo norca-end`
	envLoginWindows = `(Get-ItemProperty -LiteralPath 'HKLM:\SYSTEM\CurrentControlSet\Services\norca' -Name Environment -ErrorAction SilentlyContinue).Environment | ` +
		`Where-Object { "$_" -match '^AWS_(ACCESS_KEY_ID|SECRET_ACCESS_KEY|SESSION_TOKEN)=' }
'norca-end'`
)

// envLogin asks for the values that readAgents leaves on the machine.
func (m *machine) envLogin() (backupstore.Login, error) {
	question, query := fmt.Sprintf(envLoginLinux, m.Service.pid), connector.QueryStdout
	if m.windows {
		question, query = envLoginWindows, connector.Query
	}
	out, err := query(m.conn, question)
	if err != nil {
		return backupstore.Login{}, connector.WithoutOutput(err)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), answerEnd) {
		return backupstore.Login{}, errors.New("the answer of the machine has no end")
	}
	var res backupstore.Login
	for line := range strings.Lines(out) {
		switch name, value, _ := strings.Cut(strings.TrimRight(line, "\r\n"), "="); name {
		case envAccessKey:
			res.AccessKey = value
		case envSecretKey:
			res.SecretKey = value
		case envSessionToken:
			res.SessionToken = value
		}
	}
	return res, nil
}

// planStore is what the plan gets for a backup destination from all servers that have it.
type planStore struct {
	login *backupstore.Login // nil without one, or with a problem
	ca    string
	// problem is why the plan does not have a login that a server has.
	problem         string
	inConfig, inEnv bool
}

// planStores puts the servers together. The plan has one login of a destination, so servers with
// different ones have none in it: nobody here knows which one is right.
func (c *Cluster) planStores() map[string]*planStore {
	of := map[string][]*Node{}
	for i := range c.Nodes {
		if n := &c.Nodes[i]; n.Role == RoleServer && n.Error == "" && !n.Scaled {
			for name := range n.BackupStores {
				of[name] = append(of[name], n)
			}
		}
	}
	res := map[string]*planStore{}
	for name, nodes := range of {
		one := &planStore{}
		res[name] = one
		first := nodes[0].BackupStores[name]
		same, sameCA := true, true
		logins := false
		for _, n := range nodes {
			s := n.BackupStores[name]
			if s.problem != "" && one.problem == "" {
				one.problem = "it was not read on " + n.Name + ", because " + s.problem
			}
			same = same && (s.Login == nil) == (first.Login == nil) && (s.Login == nil || *s.Login == *first.Login)
			sameCA = sameCA && s.CA == first.CA
			logins = logins || s.Login != nil
			one.inConfig, one.inEnv = one.inConfig || s.inConfig, one.inEnv || s.inEnv
		}
		named := (&config.BackupDestinationConfig{Name: name}).CanHaveFiles()
		switch {
		case one.problem != "" || !logins:
		case !same:
			one.problem = "the servers have different logins"
		case !named:
			one.problem = "the name of the destination cannot be that of a profile. Give it one of letters, digits, dots, dashes and underscores"
		default:
			one.login = first.Login
		}
		if sameCA && named {
			one.ca = first.CA
		}
	}
	return res
}

// backupCAPath is the file of a CA in the directory of the plan.
func backupCAPath(destination string) string { return "certs/backup-" + destination + "-ca.pem" }

// stores gives the destinations of a server what the plan has beside their settings.
func (n *nodePlan) stores() {
	if n.own.Backup == nil {
		return
	}
	for i := range n.own.Backup.Destinations {
		d := &n.own.Backup.Destinations[i]
		s := n.planStores[d.Name]
		if s == nil || !d.IsS3() {
			continue
		}
		if s.login != nil {
			d.Auth = &config.BackupAuthConfig{Type: config.BackupAuthKeys, AccessKey: s.login.AccessKey, SecretKey: s.login.SecretKey, SessionToken: s.login.SessionToken}
		}
		if s.ca != "" {
			d.CAFile = backupCAPath(d.Name)
		}
	}
}

// keepsStore says that the new configuration of a node has the login or the CA of a destination in
// another form. now gives the new values.
func (n *nodePlan) keepsStore(l leaf, now func(path string) string) bool {
	name, key := ofDestination(l.path)
	s := n.planStores[name]
	if s == nil {
		return false
	}
	at := destinationKey + "." + name + "."
	if key == "ca_file" {
		return s.ca != "" && now(at+key) != ""
	}
	return s.login != nil && now(at+"credentials_file") != ""
}

// backupLogins says of which destinations the plan has the login, and why it does not have that of
// others, although a server has one: nobody would see that before a backup is needed.
func (w *writer) backupLogins() (there []string, problems map[string]string) {
	inPlan := map[string]bool{} // the destinations of the section backup, and if they have a login
	if w.plan.Backup != nil {
		for _, d := range w.plan.Backup.AllDestinations() {
			inPlan[d.Name] = d.AuthType() != config.BackupAuthNode
		}
	}
	problems = map[string]string{}
	for name, s := range w.cluster.planStores() {
		switch _, known := inPlan[name]; {
		case inPlan[name]:
			there = append(there, name)
		case known && s.problem != "":
			problems[name] = s.problem
		case !known && (s.inConfig || s.inEnv): // an extra keeps the name of a credentials file
			problems[name] = "the block `backup` is in an `extra`, where no secret goes and no `auth` is possible. Take the settings out of it that the plan does not know, and make it the section `backup` of the plan"
		}
	}
	slices.Sort(there)
	return there, problems
}
