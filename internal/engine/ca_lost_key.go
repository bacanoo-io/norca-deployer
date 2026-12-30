// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// A rotation with --lost-key can issue nothing before the step issue. So the certificates of today
// have to be good until then, and each text about the rotation says when the first of them ends.

// certEnd is the end of a certificate that the agents of a region need.
type certEnd struct {
	// Of is what has it, for example "the node s1".
	Of string    `json:"of"`
	At time.Time `json:"at"`
}

func (e certEnd) ended() bool { return !time.Now().Before(e.At) }

// text says when the certificate ends, and what has to be done before.
func (e certEnd) text() string {
	at := e.At.UTC().Format(minuteLayout)
	if e.ended() {
		return fmt.Sprintf("The certificate of %s ended on %s, and nobody can issue one before the step %q of the rotation", e.Of, at, caIssue)
	}
	return fmt.Sprintf("The certificate of %s ends on %s. The step %q of the rotation has to be done before that, as nobody can renew it earlier",
		e.Of, at, caIssue)
}

// cannotIssue says that this step of a rotation cannot issue anything, as the key is lost.
func (s *caSet) cannotIssue() bool { return s != nil && s.Lost && s.NoKey }

// firstCertEnd is the one that ends first, nil when nobody knows one.
func firstCertEnd(ends []certEnd) *certEnd {
	if len(ends) == 0 {
		return nil
	}
	first := slices.MinFunc(ends, func(a, b certEnd) int { return cmp.Or(a.At.Compare(b.At), strings.Compare(a.Of, b.Of)) })
	return &first
}

// certEndLines name the certificate that ends first, and the others with little time left.
func certEndLines(ends []certEnd) []string {
	first := firstCertEnd(ends)
	if first == nil {
		return nil
	}
	lines := []string{first.text()}
	soon := slices.DeleteFunc(slices.Clone(ends), func(e certEnd) bool { return e == *first || time.Until(e.At) >= certMinValidity })
	if len(soon) > 0 {
		slices.SortFunc(soon, func(a, b certEnd) int { return cmp.Or(a.At.Compare(b.At), strings.Compare(a.Of, b.Of)) })
		names := make([]string, 0, len(soon))
		for _, e := range soon {
			names = append(names, fmt.Sprintf("%s (%s)", e.Of, e.At.UTC().Format(minuteLayout)))
		}
		lines = append(lines, fmt.Sprintf("These certificates have less than %d days left too: %s",
			int(certMinValidity.Hours()/24), someNames(names, machinesNamed)))
	}
	return lines
}

func nodeCertEnd(n *config.NodeConfig, at time.Time) certEnd {
	return certEnd{Of: "the node " + config.NodeKey(n), At: at}
}

// nodeCAEnd is the end of the node CA of the region, without which node scaling makes no machine
// that can join. There is none without node scaling.
func nodeCAEnd(plan *config.DeploymentPlan) []certEnd {
	for _, ca := range caFiles(plan) {
		if ca.kind != "node_ca" {
			continue
		}
		if at, err := certFileEnd(ca.path); err == nil {
			return []certEnd{{Of: "the node CA (" + filepath.Base(ca.path) + ")", At: at}}
		}
	}
	return nil
}

func certFileEnd(path string) (time.Time, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}, err
	}
	cert, err := parseCertificatePEM(data)
	if err != nil {
		return time.Time{}, err
	}
	return cert.NotAfter, nil
}

// localCertLines name the client certificates on this computer that end soon. No agent needs one of
// them, so they are not among the others.
func (r *Runner) localCertLines() []string {
	var lines []string
	for _, c := range r.localClientCerts() {
		at, err := certFileEnd(c.certPath)
		if left := time.Until(at); err == nil && left > 0 && left < certMinValidity {
			lines = append(lines, fmt.Sprintf("The client certificate %s on this computer ends on %s. The step %q of the rotation has to be done before "+
				"that, as only that step issues a new one", filepath.Base(c.certPath), at.UTC().Format(minuteLayout), caIssue))
		}
	}
	return lines
}

// sayCertEnds notes the ends of the certificates that this run has to keep, and names those that
// can end too early.
func (r *Runner) sayCertEnds(ends []certEnd) {
	ends = append(ends, nodeCAEnd(r.plan)...)
	r.firstCertEnd = firstCertEnd(ends)
	for _, line := range slices.Concat(certEndLines(ends), r.localCertLines()) {
		r.printf("    [WARN] %s\n", line)
	}
}

// saySlowMachines says what helps when the machines outside the plan can take longer than a
// certificate that nobody can renew. can is when they are ready at the latest, zero when nobody
// knows it.
func (r *Runner) saySlowMachines(can time.Time) {
	e := r.firstCertEnd
	if e == nil || !can.IsZero() && can.Before(e.At) {
		return
	}
	r.printf("    [WARN] The certificate of %s can end before these machines are ready. Then `norca-deployer pki rotate-ca --immediately` "+
		"goes on without them, and they lose the cluster\n", e.Of)
}

// endedText says what is left when certificates of nodes ended, and nobody can issue new ones.
func endedText(nodes, ended, servers int) string {
	switch {
	case nodes == 0:
		return ""
	case servers-ended < servers/2+1:
		return fmt.Sprintf(". The certificates of %d of %d servers ended, so the cluster has no leader and no node can leave it. "+
			"Only the key of the old CA helps now, or a new cluster", ended, servers)
	}
	text := fmt.Sprintf(". A node whose certificate ended can leave the cluster and come back: take it out of the inventory, put it into "+
		"inventory.decommission with unreachable: true, and apply until the rotation is at the step %q. Then put it back", caIssue)
	if ended > 0 {
		text += ". If it is a server, enough other servers have to stay for a leader"
	}
	return text
}

// clusterStops is what a user has to know before a rotation with a lost key begins.
const clusterStops = "The cluster stops when the certificates of most servers end. Only the key of the old CA or a new cluster is left then"

// sayCertEnded warns once when a certificate ends while an apply waits.
func (r *Runner) sayCertEnded() {
	if e := r.firstCertEnd; e != nil && !r.certEndSaid && e.ended() {
		r.certEndSaid = true
		r.printf("    [WARN] %s\n", e.text())
	}
}

// certEndsOf are the ends that the nodes gave, and the names of those that gave none. A new node of
// the plan has no certificate yet.
func (r *Runner) certEndsOf(nodes []*caNode) (ends []certEnd, unread []string) {
	for _, n := range nodes {
		switch {
		case !n.certEnd.IsZero():
			ends = append(ends, nodeCertEnd(n.node, n.certEnd))
		case n.err != nil || n.listed:
			unread = append(unread, n.key)
		}
	}
	return append(ends, nodeCAEnd(r.plan)...), unread
}

// lostKeyLines say before a rotation with a lost key how much time it has.
func (r *Runner) lostKeyLines(nodes []*caNode, err error) []string {
	if err != nil {
		return []string{fmt.Sprintf("Nobody can tell when the first certificate of the nodes ends, and none can be renewed before the step %q: %v", caIssue, err), clusterStops}
	}
	ends, unread := r.certEndsOf(nodes)
	lines := certEndLines(ends)
	if len(unread) > 0 {
		lines = append(lines, fmt.Sprintf("Nobody could read the end of the certificate of these nodes, and it cannot be renewed before the step %q: %s",
			caIssue, fewNames(unread)))
	}
	return slices.Concat(lines, []string{clusterStops}, r.localCertLines())
}

// certEndOf is the first end that a status found, nil when the rotation can issue certificates.
func (s *statusRun) certEndOf(files caRotationFiles, rot *caRotation) *certEnd {
	set, err := files.set(rot, false)
	if err != nil || !set.cannotIssue() {
		return nil
	}
	var ends []certEnd
	for _, n := range s.ownNodes() {
		if n.cert != nil {
			ends = append(ends, nodeCertEnd(n.node, n.cert.NotAfter))
		}
	}
	return firstCertEnd(append(ends, nodeCAEnd(s.plan)...))
}

// noteCertEnd writes the first end into the progress of the region. The other regions wait for this
// one, and they cannot read it.
func (r *Runner) noteCertEnd() error {
	p, now := r.caProgress, r.firstCertEnd
	same := p.FirstEnd == nil && now == nil || p.FirstEnd != nil && now != nil && p.FirstEnd.Of == now.Of && p.FirstEnd.At.Equal(now.At)
	if r.Selection != nil || same { // a limited run did not read all nodes
		return nil
	}
	p.FirstEnd = now
	return r.caRotationFiles().writeRegion(r.plan.Metadata.Region, p)
}
