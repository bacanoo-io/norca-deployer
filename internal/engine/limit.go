// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Limit is what --limit asks for: a run on some nodes of the plan.
type Limit struct{ terms []limitTerm }

// limitTerm is one value of --limit: the name of a node, or keys that must all fit.
type limitTerm struct {
	value string // as it was given
	name  string
	keys  map[string]string
}

// The keys of a value of --limit.
const (
	limitRole       = "role"
	limitDatacenter = "datacenter"
	limitNodePool   = "node_pool"
)

// ParseLimit reads the values of --limit. It is nil without one.
func ParseLimit(values []string) (*Limit, error) {
	if len(values) == 0 {
		return nil, nil
	}
	l := &Limit{}
	for _, value := range values {
		term, err := parseLimitTerm(strings.TrimSpace(value))
		if err != nil {
			return nil, fmt.Errorf("--limit %w", err)
		}
		l.terms = append(l.terms, term)
	}
	return l, nil
}

func parseLimitTerm(value string) (limitTerm, error) {
	switch {
	case value == "":
		return limitTerm{}, errors.New(`"" names no node`)
	case !strings.Contains(value, "="):
		if strings.Contains(value, ",") {
			return limitTerm{}, fmt.Errorf("%q: give the flag once for each node", value)
		}
		return limitTerm{value: value, name: value}, nil
	}
	term := limitTerm{value: value, keys: map[string]string{}}
	for pair := range strings.SplitSeq(value, ",") {
		key, want, ok := strings.Cut(pair, "=")
		key, want = strings.TrimSpace(key), strings.TrimSpace(want)
		_, twice := term.keys[key]
		switch {
		case !ok:
			return term, fmt.Errorf("%q: %q is not key=value", value, key)
		case key != limitRole && key != limitDatacenter && key != limitNodePool:
			return term, fmt.Errorf("%q: unknown key %q; the keys are role, datacenter and node_pool", value, key)
		case want == "":
			return term, fmt.Errorf("%q: %s has no value", value, key)
		case twice:
			return term, fmt.Errorf("%q: %s is there twice", value, key)
		case key == limitRole && want != config.RoleMaster && want != config.RoleClient:
			return term, fmt.Errorf("%q: the role %q must be master or client", value, want)
		}
		term.keys[key] = want
	}
	return term, nil
}

// Selection are the nodes of a plan that a limited run is about. A nil one has every node.
type Selection struct {
	// Keys has the config.NodeKey of each selected node.
	Keys map[string]bool
	// Names are the same keys in the order of the plan.
	Names []string
}

// Has says whether the run is about a node.
func (s *Selection) Has(n *config.NodeConfig) bool { return s == nil || s.Keys[config.NodeKey(n)] }

// planNode is a node of the inventory with its role.
type planNode struct {
	*config.NodeConfig
	role string
}

func planNodes(plan *config.DeploymentPlan) []planNode {
	var res []planNode
	for i := range plan.Inventory.Masters {
		res = append(res, planNode{&plan.Inventory.Masters[i], config.RoleMaster})
	}
	for i := range plan.Inventory.Clients {
		res = append(res, planNode{&plan.Inventory.Clients[i], config.RoleClient})
	}
	return res
}

// Select finds the nodes of the plan. Each value must fit a node: one that is misspelled
// would leave its machines out without a word. A nil Limit selects nothing, which is nil.
func (l *Limit) Select(plan *config.DeploymentPlan) (*Selection, error) {
	if l == nil {
		return nil, nil
	}
	nodes := planNodes(plan)
	s := &Selection{Keys: map[string]bool{}}
	for i := range l.terms {
		found, err := l.terms[i].find(plan, nodes)
		if err != nil {
			return nil, fmt.Errorf("--limit %w", err)
		}
		for _, n := range found {
			s.Keys[config.NodeKey(n.NodeConfig)] = true
		}
	}
	for _, n := range nodes {
		if s.Has(n.NodeConfig) {
			s.Names = append(s.Names, config.NodeKey(n.NodeConfig))
		}
	}
	return s, nil
}

// find are the nodes that a value fits, at least one.
func (t *limitTerm) find(plan *config.DeploymentPlan, nodes []planNode) ([]planNode, error) {
	var found []planNode
	for _, n := range nodes {
		if t.name != "" && isNamed(n.NodeConfig, t.name) || t.name == "" && t.fits(plan, n) {
			found = append(found, n)
		}
	}
	switch {
	case t.name == "" && len(found) == 0:
		return nil, fmt.Errorf("%q fits no node of the plan", t.value)
	case t.name == "" || len(found) == 1:
		return found, nil
	case len(found) > 1:
		var names []string
		for _, n := range found {
			names = append(names, fmt.Sprintf("%s (%s)", config.NodeKey(n.NodeConfig), n.Host))
		}
		return nil, fmt.Errorf("%q can be %s; give another name of the node", t.value, strings.Join(names, " or "))
	case slices.ContainsFunc(plan.Inventory.Decommission, func(d config.DecommissionNode) bool { return isNamed(&d.NodeConfig, t.name) }):
		return nil, fmt.Errorf("%q: the node is in inventory.decommission, and an apply without --limit removes it", t.value)
	}
	return nil, fmt.Errorf("%q: the plan has no such node; a name is the hostname or the host of a node, and there are no patterns", t.value)
}

func isNamed(n *config.NodeConfig, name string) bool {
	return strings.EqualFold(n.Hostname, name) || strings.EqualFold(n.Host, name)
}

func (t *limitTerm) fits(plan *config.DeploymentPlan, n planNode) bool {
	for key, want := range t.keys {
		has := n.role
		switch key {
		case limitDatacenter:
			has = plan.NodeDatacenter(n.NodeConfig)
		case limitNodePool:
			has = "" // a server without a client is in no pool
			if n.role == config.RoleClient || n.ClientSettings != nil {
				has = config.ClientNodePool(n.NodeConfig)
			}
		}
		if has != want {
			return false
		}
	}
	return true
}
