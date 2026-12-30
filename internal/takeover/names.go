// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package takeover

import (
	"cmp"
	"crypto/x509"
	"encoding/pem"
	"net"
	"net/url"
	"slices"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
	"github.com/bacanoo-io/norca-pki"
)

// certificate is the certificate of the agent, nil when it is not known. The file can have the key
// too, before it or behind it. The agent takes the first certificate.
func (n *Node) certificate() *x509.Certificate {
	for data := []byte(n.Cert); ; {
		block, rest := pem.Decode(data)
		if block == nil {
			return nil
		}
		if data = rest; block.Type != "CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil {
			return nil
		}
		return cert
	}
}

// moreNames are the names and the addresses of a certificate that the deployer does not give
// the certificate of the node by itself.
func (n *Node) moreNames(region string) (dns, ips []string) {
	cert := n.certificate()
	if cert == nil {
		return nil, nil
	}
	own := pki.ClientIdentity(region)
	if n.Role == RoleServer {
		own = pki.ServerIdentity(region, []string{n.Address, n.ClusterAddress}, nil)
	}
	made := &x509.Certificate{DNSNames: own.DNS}
	for _, name := range cert.DNSNames {
		if !slices.Contains(own.DNS, name) && made.VerifyHostname(name) != nil {
			dns = append(dns, name)
		}
	}
	for _, ip := range cert.IPAddresses {
		if !slices.ContainsFunc(own.IPs, ip.Equal) {
			ips = append(ips, ip.String())
		}
	}
	return dns, ips
}

// inCertificate is the line of a name that the plan does not have.
func inCertificate(n *Node, name string) Rest {
	return Rest{Node: n.Name, Key: "the name " + name + " of the certificate"}
}

// certificates brings the names of the certificates into the plan. The names of the servers are
// for all servers there, and those of the clients have no key. The rest has what has no place.
func (m *mapper) certificates(p *config.DeploymentPlan) []Rest {
	if !p.Security.TLSEnabled {
		return nil
	}
	var rest []Rest
	names := &config.PKIConfig{}
	add := func(list *[]string, more []string) {
		for _, name := range more {
			if !slices.Contains(*list, name) {
				*list = append(*list, name)
			}
		}
	}
	for _, n := range m.nodes {
		dns, ips := n.moreNames(m.cluster.Region)
		if n.Role == RoleServer {
			add(&names.ServerAdditionalDNSSANs, dns)
			add(&names.ServerAdditionalIPSANs, ips)
			continue
		}
		for _, name := range slices.Concat(dns, ips) {
			rest = append(rest, inCertificate(n.Node, name))
		}
	}
	domain, lost := m.trustDomain()
	if domain != "" {
		names.SPIFFE = &config.SPIFFEConfig{Enabled: true, TrustDomain: domain}
	}
	if len(names.ServerAdditionalDNSSANs)+len(names.ServerAdditionalIPSANs) > 0 || names.SPIFFE != nil {
		p.Security.PKI = names
	}
	return append(rest, lost...)
}

// trustDomain is that of the SPIFFE IDs in the certificates, "" without one. The rest has the IDs
// that the deployer does not make.
func (m *mapper) trustDomain() (domain string, rest []Rest) {
	possible := func(td *url.URL) bool {
		return !slices.ContainsFunc(m.nodes, func(n *nodePlan) bool {
			_, err := n.spiffeID(td, m.cluster.Region)
			return err != nil
		})
	}
	for _, n := range m.nodes {
		cert := n.certificate()
		if cert == nil {
			continue
		}
		for _, uri := range cert.URIs {
			if td, err := pki.TrustDomain(uri.Host); err == nil && uri.Scheme == "spiffe" && cmp.Or(domain, uri.Host) == uri.Host && possible(td) {
				if id, err := n.spiffeID(td, m.cluster.Region); err == nil && id.String() == uri.String() {
					domain = uri.Host
					continue
				}
			}
			rest = append(rest, inCertificate(n.Node, uri.String()))
		}
	}
	return domain, rest
}

// spiffeID is the ID that the deployer gives the node.
func (n *Node) spiffeID(domain *url.URL, region string) (*url.URL, error) {
	return pki.SPIFFEID(domain, "norca", region, map[string]string{RoleServer: "server", RoleClient: "client"}[n.Role], n.Name)
}

// keepCertificates takes the names out of the plan that only some servers have, and SPIFFE when a
// node has no ID. Without the key of the CA the others cannot get them, and every apply would stop
// at the first certificate that it has to issue.
func (w *writer) keepCertificates() {
	names := w.plan.Security.PKI
	if names == nil {
		return
	}
	var lost []Rest
	has := func(n *Node, name string) bool {
		cert := n.certificate()
		if cert == nil {
			return false
		}
		return slices.Contains(cert.DNSNames, name) || slices.ContainsFunc(cert.IPAddresses, func(ip net.IP) bool { return ip.String() == name })
	}
	of := func(list []string) []string {
		return slices.DeleteFunc(list, func(name string) bool {
			var some []Rest
			all := true
			for i := range w.cluster.Nodes {
				if n := &w.cluster.Nodes[i]; n.Role != RoleServer {
					continue
				} else if has(n, name) {
					some = append(some, inCertificate(n, name))
				} else {
					all = false
				}
			}
			if !all {
				lost = append(lost, some...)
			}
			return !all
		})
	}
	names.ServerAdditionalDNSSANs, names.ServerAdditionalIPSANs = of(names.ServerAdditionalDNSSANs), of(names.ServerAdditionalIPSANs)
	if names.SPIFFE != nil {
		if ids, all := w.spiffeIDs(names.SPIFFE.TrustDomain); !all {
			names.SPIFFE, lost = nil, append(lost, ids...)
		}
	}
	w.rest = append(w.rest, lost...)
	if len(names.ServerAdditionalDNSSANs)+len(names.ServerAdditionalIPSANs) == 0 && names.SPIFFE == nil {
		w.plan.Security.PKI = nil
	}
}

// spiffeIDs are the lines of the IDs in a trust domain that the nodes have. all says that each node
// of the plan has its own: a client gets a new certificate for it as a server does.
func (w *writer) spiffeIDs(domain string) (ids []Rest, all bool) {
	td, err := pki.TrustDomain(domain)
	if err != nil {
		return nil, false
	}
	all = true
	for i := range w.cluster.Nodes {
		n := &w.cluster.Nodes[i]
		if n.Error != "" || n.Scaled {
			continue
		}
		id, err := n.spiffeID(td, w.cluster.Region)
		cert := n.certificate()
		if err == nil && cert != nil && slices.ContainsFunc(cert.URIs, func(u *url.URL) bool { return u.String() == id.String() }) {
			ids = append(ids, inCertificate(n, id.String()))
		} else {
			all = false
		}
	}
	return ids, all
}
