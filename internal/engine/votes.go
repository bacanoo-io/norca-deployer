// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The votes of the servers in Raft. A server without a vote is healthy and sees a leader all the
// same, so its health does not tell whether the cluster can do without another one.

// voteUnread is how long a run waits for a vote that it cannot read: server_stabilization_time of
// autopilot (10s by default), one round in which autopilot gives votes (10s), and the time until it
// has seen that the server is healthy.
var voteUnread = 25 * time.Second

// errNoManagementToken says that no apply stored the management token.
var errNoManagementToken = errors.New("the deployer has no management token of this cluster")

// voteToken is the token for the question who votes: the management token that an earlier apply
// stored, "" for a cluster without ACLs. unread is why there is none.
func (r *Runner) voteToken() (token, unread string) {
	acl := r.plan.Security.ACL
	if acl == nil || !acl.Enabled {
		return "", ""
	}
	token, _, err := r.store.ReadSecret(r.plan.ResolveLocalPath(acl.ManagementTokenOutput))
	switch {
	case err != nil:
		return "", err.Error()
	case token == "":
		return "", errNoManagementToken.Error()
	}
	return token, ""
}

// tokenRefused is why a run cannot read the votes with a token that the servers refuse.
func tokenRefused(token string) string {
	if token == "" {
		return "the servers want a token, and the plan has no ACLs"
	}
	return "the servers refuse the stored token"
}

// plainAddr is an IP address without its zone, and an IPv4 address in its own form. Norca writes
// addresses so. ok is false for a name.
func plainAddr(text string) (addr netip.Addr, ok bool) {
	addr, err := netip.ParseAddr(text)
	return addr.Unmap().WithZone(""), err == nil
}

// named says whether Serf knows a server with the address of the entry.
func (s raftServer) named() bool { return s.Node != "" && s.Node != unknownRaftNode }

// address is the IP address of a server in the Raft configuration.
func (s raftServer) address() (addr netip.Addr, ok bool) {
	host, _, err := net.SplitHostPort(s.Address)
	if err != nil {
		return netip.Addr{}, false
	}
	return plainAddr(host)
}

// isRaftServer says whether an entry of the Raft configuration is the server n of the plan. Its name
// tells it. Norca has no name for an entry whose address no server has any more, and the plan can
// leave out the hostname: then one of the addresses that the server has or had tells it.
func (r *Runner) isRaftServer(s raftServer, n *config.NodeConfig) bool {
	if n.Hostname != "" && s.named() {
		return s.Node == n.Hostname+"."+r.plan.Metadata.Region || s.Node == n.Hostname
	}
	addr, ok := s.address()
	known := []string{n.Address()}
	if r.installed != nil {
		if e := r.installed.Nodes[config.NodeKey(n)]; e != nil {
			known = append(known, e.AgentAddress, e.ClusterAddress, e.Node.ClusterAddress, e.Node.Host)
		}
	}
	return ok && slices.ContainsFunc(known, func(text string) bool {
		a, ok := plainAddr(text)
		return ok && a == addr
	})
}

// planVoters is the number of the voters of the plan.
func planVoters(masters []*target) int {
	voters := 0
	for _, m := range masters {
		if isVoter(m.node) {
			voters++
		}
	}
	return voters
}
