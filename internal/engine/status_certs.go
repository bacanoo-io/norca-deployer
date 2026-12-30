// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"cmp"
	"crypto/x509"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

const (
	// scaledValidity is the validity of the certificate of a scaled machine when the
	// plan gives none (node_scaling.validity).
	scaledValidity = 60 * 24 * time.Hour
	// joinValidity is that of a machine with norca-join, unless its operator was
	// given another one. The plan does not have that, and there is no largest one.
	joinValidity = 7 * 24 * time.Hour
	// scaledDetails is of how many scaled machines a status asks the end of the
	// certificate, one request each. More of them at their end have one cause.
	scaledDetails = 20
)

// certificateLines says when the certificates end. Only certificates are read, and no key.
func (s *statusRun) certificateLines() []StatusLine {
	res := []StatusLine{}
	file := func(kind, name, path string, limit func(*x509.Certificate) time.Duration) {
		res = append(res, s.fileCertificate(kind, name, path, limit))
	}
	for _, ca := range caFiles(s.plan) {
		file(ca.kind, ca.name, ca.path, caLimit)
	}
	res = append(res, s.caRotationLine()...)
	res = append(res, s.caCopyLines()...)
	if s.plan.Security.TLSEnabled {
		for _, n := range s.ownNodes() {
			res = append(res, s.nodeCertificateLine(n))
		}
	}
	for _, c := range s.localClientCerts() {
		file("local_certificate", filepath.Base(c.certPath), c.certPath, leafLimit)
	}
	res = append(res, s.scaledCertificates()...)
	return append(res, s.joinRecords()...)
}

// caRotationLine says at which step a rotation of the cluster CA is and for what the next one waits,
// by the files on this machine. A step can wait for weeks, so that is no fault.
func (s *statusRun) caRotationLine() []StatusLine {
	if !s.plan.Security.TLSEnabled {
		return nil
	}
	d := lineDraft{Kind: "ca_rotation", Name: "rotation of the cluster CA"}
	files := newCARotationFiles(s.plan, state.OpenReadOnly(s.plan, s.vault), true)
	rot, err := files.read()
	if err == nil && rot == nil {
		return nil
	}
	var waits []caWait
	if err == nil {
		waits, err = files.waits(rot)
	}
	switch {
	case err != nil:
		d.say(LevelWarn, "%v", err)
	case rot.other:
		d.say(LevelOK, "it is about another CA than the one of this plan")
	default:
		d.say(LevelOK, "at the step %q", rot.Step)
		end := s.certEndOf(files, rot)
		if end != nil {
			at := end.At.UTC()
			d.End = &at
			level, _ := s.endOf(at, certMinValidity)
			d.say(level, "%s", end.text())
		}
		for _, w := range waits {
			if w.own && end != nil {
				w.firstEnd = nil
			}
			d.say(LevelOK, "the next step waits: %s", w.text(rot.Step))
		}
	}
	return []StatusLine{d.line()}
}

// caFile is the certificate of a CA of the plan on this machine.
type caFile struct{ kind, name, path string }

func caFiles(p *config.DeploymentPlan) []caFile {
	var res []caFile
	if p.Security.TLSEnabled {
		path, _, _ := caPaths(p)
		res = append(res, caFile{"cluster_ca", "cluster CA", path})
	}
	if p.NodeScaling != nil && p.NodeScaling.Enabled {
		res = append(res, caFile{"node_ca", "node CA", filepath.Join(p.BaseDir(), "certs", "node-ca-"+p.Metadata.Region+".pem")})
	}
	if p.Libvirt.MigrationOn() {
		path, _, _ := libvirtCAPaths(p)
		res = append(res, caFile{"libvirt_ca", "libvirt CA", path})
	}
	if p.Security.RegionLinks != nil {
		path, _, _ := p.LinkRootPaths()
		res = append(res, caFile{"link_root", "link root", path})
	}
	return res
}

// caLimit is what is left of a CA when a status marks it: that of the warning of an apply.
// The node CA lives 180 days unless somebody asks for more, and would be marked from its
// first day, so it is half of a short life.
func caLimit(cert *x509.Certificate) time.Duration {
	return min(caExpiryWarning, cert.NotAfter.Sub(cert.NotBefore)/2)
}

// leafLimit is what is left of another certificate then: when an apply issues it again.
func leafLimit(*x509.Certificate) time.Duration { return certMinValidity }

func (s *statusRun) fileCertificate(kind, name, path string, limit func(*x509.Certificate) time.Duration) StatusLine {
	d := lineDraft{Kind: kind, Name: name}
	data, err := os.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		d.say(LevelUnknown, "%s: it does not exist on this machine", s.shortPath(path))
		return d.line()
	case err != nil:
		d.say(LevelWarn, "%s: %v", s.shortPath(path), err)
		return d.line()
	}
	cert, err := parseCertificatePEM(data)
	if err != nil {
		d.say(LevelError, "%s %v", s.shortPath(path), errNoCertificate)
		return d.line()
	}
	s.sayEnd(&d, cert, limit(cert))
	return d.line()
}

// shortPath is a path from the directory of the plan on, when it is below it.
func (s *statusRun) shortPath(path string) string {
	if rel, err := filepath.Rel(s.plan.BaseDir(), path); err == nil && filepath.IsLocal(rel) {
		return filepath.ToSlash(rel)
	}
	return path
}

// sayEnd says when a certificate ends. notes come after it.
func (s *statusRun) sayEnd(d *lineDraft, cert *x509.Certificate, limit time.Duration, notes ...string) {
	end := cert.NotAfter.UTC()
	d.End = &end
	level, text := s.endOf(end, limit)
	if s.now.Before(cert.NotBefore) {
		level, text = LevelError, "is not valid before "+cert.NotBefore.UTC().Format(time.DateTime)
	}
	d.say(level, "%s", strings.Join(append([]string{text}, notes...), "; "))
}

func (s *statusRun) endOf(end time.Time, limit time.Duration) (level, text string) {
	date := end.Format(time.DateOnly)
	switch left := end.Sub(s.now); {
	case left <= 0:
		return LevelError, "ended on " + date
	case left < limit:
		days := int(left / (24 * time.Hour))
		if days == 1 {
			return LevelWarn, "ends on " + date + ", in 1 day"
		}
		return LevelWarn, fmt.Sprintf("ends on %s, in %d days", date, days)
	}
	return LevelOK, "ends on " + date
}

func (s *statusRun) nodeCertificateLine(n *nodeState) StatusLine {
	d := lineDraft{Kind: "node_certificate", Name: "node " + config.NodeKey(n.node), Host: n.node.Host}
	no := s.noNode(n)
	switch {
	case no != nil:
		d.say(LevelUnknown, "%v", no)
	case s.neverInstalled(n) && errors.Is(n.certErr, os.ErrNotExist):
		d.say(LevelUnknown, "no apply has installed Norca here")
	case errors.Is(n.certErr, os.ErrNotExist):
		d.say(LevelError, "the node has no certificate")
	case errors.Is(n.certErr, errNoCertificate):
		d.say(LevelError, "%v", n.certErr)
	case n.certErr != nil:
		d.say(LevelWarn, "%v", n.certErr)
	case n.pending:
		s.sayEnd(&d, n.cert, certMinValidity, "the running agent may still use an older one, as its restart is open")
	default:
		s.sayEnd(&d, n.cert, certMinValidity)
	}
	return d.line()
}

// scaledLimit is what is left of the certificate of a scaled machine when a status marks
// it. The operator replaces such a machine in time, at the latest when a twelfth of the
// validity is left. So what is older was not replaced. With the 30 days of the others half
// of the life of each machine would be marked.
func (s *statusRun) scaledLimit() time.Duration {
	return min(certMinValidity, scaledLife(s.plan)/12)
}

// scaledLife is how long the certificate of a scaled machine is valid.
func scaledLife(plan *config.DeploymentPlan) time.Duration {
	if ns := plan.NodeScaling; ns != nil && ns.Validity != "" {
		if days, ok := strings.CutSuffix(ns.Validity, "d"); ok {
			if n, err := strconv.Atoi(days); err == nil {
				return time.Duration(n) * 24 * time.Hour
			}
		} else if d, err := time.ParseDuration(ns.Validity); err == nil {
			return d
		}
	}
	return scaledValidity
}

// scaledCertificates are the certificates of the machines of node scaling, whose end is in
// the meta of the client. The node list does not have the meta, but it can be filtered by it:
// one request finds the machines whose certificate lives long enough. The others are asked
// one by one, up to scaledDetails of them.
func (s *statusRun) scaledCertificates() []StatusLine {
	c := &s.cluster
	var res []StatusLine
	whole := func(level, format string, args ...any) []StatusLine {
		return append(res, StatusLine{Level: level, Kind: "scaled_certificate", Name: "scaled machines", Detail: fmt.Sprintf(format, args...)})
	}
	scaling := s.plan.NodeScaling != nil && s.plan.NodeScaling.Enabled
	switch err := cmp.Or(c.clientsErr, c.scaledErr); {
	case err != nil && scaling:
		return whole(levelOf(err), "%v", err)
	case err != nil:
		return nil
	}
	var nodes []*clientStub
	for _, n := range c.others {
		if c.scaled[n.ID] && !c.joins[n.ID] {
			nodes = append(nodes, n)
		}
	}
	if len(nodes) == 0 {
		return nil
	}
	limit := s.scaledLimit()
	// The filter compares days: what ends on a later day than this lives longer than the limit.
	day := s.now.UTC().Add(limit).Format(time.DateOnly)
	fine, err := s.clientIDs(scaledFilter + ` and Meta["norca.cert_expires"] matches "` + laterThan(day) + `"`)
	if err != nil {
		return whole(levelOf(err), "%d of them: %v", len(nodes), err)
	}
	rest := slices.DeleteFunc(slices.Clone(nodes), func(n *clientStub) bool { return fine[n.ID] })
	slices.SortFunc(rest, func(a, b *clientStub) int { return cmp.Compare(a.Name, b.Name) })
	if n := len(nodes) - len(rest); n > 0 {
		res = whole(LevelOK, "%d with a certificate that ends after %s", n, day)
	}
	for i, n := range rest {
		if i == scaledDetails {
			return whole(LevelWarn, "%d more with a certificate that does not end after %s", len(rest)-i, day)
		}
		res = append(res, s.scaledCertificate(n, limit))
	}
	return res
}

func (s *statusRun) scaledCertificate(n *clientStub, limit time.Duration) StatusLine {
	d := lineDraft{Kind: "scaled_certificate", Name: "scaled machine " + n.Name, Host: n.Address, ID: n.ID}
	var node struct{ Meta map[string]string }
	switch err := s.get("/v1/node/"+url.PathEscape(n.ID), "", rightNodes, &node); {
	case errors.Is(err, errNotFound):
		d.say(LevelUnknown, "it left the cluster in the meantime")
		return d.line()
	case err != nil:
		d.say(levelOf(err), "%v", err)
		return d.line()
	}
	end, err := time.Parse(time.RFC3339, node.Meta["norca.cert_expires"])
	if err != nil {
		d.say(LevelWarn, "the machine does not say when its certificate ends")
		return d.line()
	}
	end = end.UTC()
	d.End = &end
	level, text := s.endOf(end, limit)
	d.say(level, "%s", text)
	return d.line()
}

// laterThan is a regular expression for the times that start with a later day than this
// one: up to some place they are equal, and there they have a larger digit.
func laterThan(day string) string {
	var ways []string
	for i, c := range day {
		if c >= '0' && c < '9' {
			ways = append(ways, day[:i]+"["+string(c+1)+"-9]")
		}
	}
	return "^(" + strings.Join(ways, "|") + ")"
}

// joinRecords are the machines whose certificate norca-join renews. Their join record says
// when that was.
func (s *statusRun) joinRecords() []StatusLine {
	c := &s.cluster
	var res []StatusLine
	if len(c.joins) == 0 {
		return res
	}
	namespace, prefix := nodeScalingNamespace(s.plan), joinRecordsPath(s.plan.Metadata.Region)
	var records []variableStub
	err := s.get(varsPath, url.Values{"prefix": {prefix}, "namespace": {namespace}}.Encode(), "to list the Variables of the namespace "+namespace, &records)
	changed := make(map[string]time.Time, len(records))
	for _, r := range records {
		changed[strings.TrimPrefix(r.Path, prefix)] = time.Unix(0, r.ModifyTime).UTC()
	}
	for _, n := range c.others {
		if !c.joins[n.ID] {
			continue
		}
		d := lineDraft{Kind: "join_record", Name: "scaled machine " + n.Name, Host: n.Address, ID: n.ID}
		at, ok := changed[n.Name]
		switch {
		case err != nil:
			d.say(levelOf(err), "%v", err)
		case !ok && c.seesAll:
			d.say(LevelWarn, "no join record, so norca-join cannot renew the certificate")
		case !ok:
			// The servers leave out what the token may not list.
			d.say(LevelUnknown, "no join record, or the token has no right to list the Variables of the namespace %s", namespace)
		default:
			d.Time = &at
			text := "norca-join renewed the certificate " + ago(s.now.Sub(at))
			if s.now.Sub(at) > joinValidity {
				d.say(LevelUnknown, "%s. It lives 7 days, or as long as -join-validity of the operator says, which the plan does not have. "+
					"A machine whose certificate ended is a client that is down", text)
			} else {
				d.say(LevelOK, "%s", text)
			}
		}
		res = append(res, d.line())
	}
	slices.SortFunc(res, func(a, b StatusLine) int { return cmp.Compare(a.Name, b.Name) })
	return res
}
