// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// gossipKeyRe is the line of norca.hcl that has the gossip key of a server.
var gossipKeyRe = regexp.MustCompile(`(?m)^\s*encrypt\s*=\s*"[^"]`)

// checkGossipKey refuses an apply that would make a gossip key while a server has one in its
// configuration. An agent takes the key from there at its first start only, and keeps it in its
// data directory. So the servers would go on with the old key, and one that is added later
// would get the new one and could not join them.
//
// A server that stopped counts too, as it comes back with its key, and so does one that a
// limited run leaves out. It runs after the probe of the nodes and before the first change on
// any of them.
func (r *Runner) checkGossipKey(ts []*target) error {
	if !r.store.MakesGossipKey(r.plan.Security.GossipEncryptionKey) {
		return nil
	}
	servers := slices.DeleteFunc(slices.Clone(ts), func(t *target) bool { return !t.isMaster || t.conn == nil || t.err != nil })
	has, errs := make([]bool, len(servers)), make([]error, len(servers))
	r.eachNode(servers, func(t *target) {
		i := slices.Index(servers, t)
		has[i], errs[i] = hasGossipKey(t)
	})
	var with, unknown []string
	for i, t := range servers {
		place := fmt.Sprintf("node [%s]: %s", t.node.Host, t.configFile())
		switch {
		case errs[i] != nil:
			unknown = append(unknown, fmt.Sprintf("%s: %v", place, errs[i]))
		case has[i]:
			with = append(with, place)
		}
	}
	if len(unknown) > 0 {
		return fmt.Errorf("cannot tell whether the servers have a gossip key (nothing was changed):\n - %s", strings.Join(unknown, "\n - "))
	}
	if len(with) == 0 {
		return nil
	}
	path := r.store.GossipKeyPath()
	return errors.New("the servers have a gossip key that the deployer does not have (nothing was changed):\n - " + strings.Join(with, "\n - ") + "\n" +
		"With gossip_encryption_key AUTO_GENERATE this apply would make a new key, as " + path + " does not exist. The servers would keep " +
		"the old one, and a server that is added later could not join them.\n" +
		"Do one of these:\n" +
		" - restore " + filepath.Base(filepath.Dir(path)) + "/ from a backup of the directory that set up the cluster;\n" +
		" - set security.gossip_encryption_key to the key of the servers, which is the value of encrypt in the server block of that file " +
		"(norca-deployer secret encrypt encrypts it for the plan);\n" +
		" - decommission the nodes, or reset them (stop Norca and remove its configuration and data), to set up a new cluster.")
}

// hasGossipKey says whether the configuration of a server has a gossip key. A machine without
// a configuration has none.
func hasGossipKey(t *target) (bool, error) {
	there, err := t.conn.FileExists(t.configFile())
	if err != nil || !there {
		return false, err
	}
	data, err := t.conn.ReadFile(t.configFile())
	return gossipKeyRe.Match(data), err
}
