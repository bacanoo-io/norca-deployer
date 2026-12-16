// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import "fmt"

// workbookWarnings are the objects of the plan that belong in the cluster/
// directory of a workbook: each ACL policy of security.acl.policies, each
// namespace and each node pool, with the workbook file to write instead.
// The plan still creates them, and no release owns what it created: the
// first apply of the workbook that declares one takes it over with --adopt,
// once. The objects Norca makes itself, which the
// servers never ask to adopt, are none: the namespaces default and
// norca-system, the node pools all and default.
func (p *DeploymentPlan) workbookWarnings() []string {
	var res []string

	warn := func(key, name, file string) {
		res = append(res, fmt.Sprintf("%s: %s is written in the plan; write it as %s of the workbook instead "+
			"(moving it there needs --adopt once: the first apply of the workbook takes over what the plan made)", key, name, file))
	}

	if acl := p.Security.ACL; acl != nil {
		for _, pol := range acl.Policies {
			warn("security.acl.policies", pol.Name, "cluster/acl/policies/"+pol.Name+".acl.hcl")
		}
	}

	for _, ns := range p.Namespaces {
		if ns.Name != SystemNamespace && ns.Name != "default" {
			warn("namespaces", ns.Name, "cluster/namespaces/"+ns.Name+".namespace.hcl")
		}
	}

	for _, np := range p.NodePools {
		if np.Name != "all" && np.Name != "default" {
			warn("node_pools", np.Name, "cluster/node-pools/"+np.Name+".pool.hcl")
		}
	}

	return res
}
