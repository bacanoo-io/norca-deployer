// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-pki"
)

func newTestCA(t *testing.T, name string) *pki.CertificateAuthority {
	t.Helper()
	ca, err := pki.NewCA(name, 10, nil)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

// certsOf are the certificates of a file, whose parts must be all of it.
func certsOf(t *testing.T, data []byte) ([]*x509.Certificate, error) {
	t.Helper()
	parts, err := readBundle(data)
	var certs []*x509.Certificate
	var all []byte
	for _, p := range parts {
		all = append(all, p.raw...)
		if p.cert != nil {
			certs = append(certs, p.cert)
		}
	}
	if err == nil && !bytes.Equal(all, data) {
		t.Errorf("the parts are %q, want %q", all, data)
	}
	return certs, err
}

func TestReadBundle(t *testing.T) {
	a, b := newTestCA(t, "a"), newTestCA(t, "b")
	leaf, err := a.IssueFor(pki.ClientIdentity("eu"), day)
	if err != nil {
		t.Fatal(err)
	}
	pemA, pemB := string(a.CertPEM), string(b.CertPEM)
	broken := strings.Replace(pemA, "MII", "AII", 1)
	for name, tt := range map[string]struct {
		data string
		want []*x509.Certificate
		err  string
	}{
		"one":                  {pemA, []*x509.Certificate{a.Certificate}, ""},
		"two with empty lines": {"\n" + pemA + "\r\n\n" + pemB + "\n\n", []*x509.Certificate{a.Certificate, b.Certificate}, ""},
		"line ends of Windows": {strings.ReplaceAll(pemA, "\n", "\r\n"), []*x509.Certificate{a.Certificate}, ""},
		"empty":                {"", nil, "no certificate"},
		"only empty lines":     {" \n", nil, "no certificate"},
		"text":                 {"hello", nil, "no certificate"},
		"text everywhere":      {"# my CA\n" + pemA + "x: y\n\n" + pemB + "end", []*x509.Certificate{a.Certificate, b.Certificate}, ""},
		"no line end":          {strings.TrimSpace(pemA), []*x509.Certificate{a.Certificate}, ""},
		"a cut block before":   {"-----BEGIN CERTIFICATE-----\nMII\n" + pemA, nil, "a block that nobody can read"},
		"a cut block after":    {pemA + "-----BEGIN CERTIFICATE-----\nMII\n", nil, "a block that nobody can read"},
		"an end alone":         {pemA + "MII\n-----END CERTIFICATE-----\n", nil, "a block that nobody can read"},
		"a block in a comment": {pemA + "# " + pemB, nil, "a block that nobody can read"},
		"a block with headers": {strings.Replace(pemA, "-----\n", "-----\nName: x\n\n", 1), nil, "a block that nobody can read"},
		"a key after text":     {pemA + "# key\n" + string(a.KeyPEM), nil, "a private key"},
		"a key":                {pemA + string(a.KeyPEM), nil, "a private key"},
		"a key alone":          {string(a.KeyPEM), nil, "a private key"},
		"another block":        {"-----BEGIN DH PARAMETERS-----\nMIIB\n-----END DH PARAMETERS-----\n", nil, "something else"},
		"no CA":                {pemA + string(leaf.CertPEM), nil, "not one of a CA"},
		"unreadable":           {broken, nil, "nobody can read"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := certsOf(t, []byte(tt.data))
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Errorf("got the error %v, want one with %q", err, tt.err)
				}
				return
			}
			if err != nil || !slices.EqualFunc(got, tt.want, (*x509.Certificate).Equal) {
				t.Errorf("got %s, %v", describeCAs(got), err)
			}
		})
	}
}

func TestMergeBundle(t *testing.T) {
	old, next, retired, x, y := newTestCA(t, "old"), newTestCA(t, "next"), newTestCA(t, "retired"), newTestCA(t, "x"), newTestCA(t, "y")
	list := func(cas ...*pki.CertificateAuthority) []*x509.Certificate {
		var res []*x509.Certificate
		for _, ca := range cas {
			res = append(res, ca.Certificate)
		}
		return res
	}
	both := clusterCAs{trusted: list(old, next), others: list(old, next, retired)}
	last := clusterCAs{trusted: list(next), others: list(old, next, retired)}
	for name, tt := range map[string]struct {
		cas                  clusterCAs
		there, want, foreign []*x509.Certificate
		fits                 bool
	}{
		"no file":                     {both, nil, list(old, next), nil, false},
		"only the old one":            {both, list(old), list(old, next), nil, false},
		"both":                        {both, list(old, next), list(old, next), nil, true},
		"both in the other order":     {both, list(next, old), list(next, old), nil, true},
		"among others":                {both, list(x, old, y, next), list(x, old, y, next), list(x, y), true},
		"others and the old one":      {both, list(x, old, y), list(x, old, y, next), list(x, y), false},
		"only others":                 {both, list(x), list(x, old, next), list(x), false},
		"the old one goes":            {last, list(old, next, x), list(next, x), list(x), false},
		"one of an earlier rotation":  {last, list(next, retired), list(next), nil, false},
		"right after the last change": {last, list(next, x), list(next, x), list(x), true},
	} {
		t.Run(name, func(t *testing.T) {
			var there []bundlePart
			if tt.there != nil {
				var err error
				if there, err = readBundle(pemOf(tt.there)); err != nil {
					t.Fatal(err)
				}
			}
			b := tt.cas.mergeBundle(there)
			got, err := certsOf(t, b.data)
			if err != nil || !slices.EqualFunc(got, tt.want, (*x509.Certificate).Equal) {
				t.Errorf("got %s, %v\nwant %s", describeCAs(got), err, describeCAs(tt.want))
			}
			if b.fits() != tt.fits || !slices.EqualFunc(b.foreign, tt.foreign, (*x509.Certificate).Equal) {
				t.Errorf("got fits %t and the others %s", b.fits(), describeCAs(b.foreign))
			}
		})
	}
}

// Everything that is not of this cluster stays, byte by byte.
func TestMergeBundle_Text(t *testing.T) {
	old, next, x := newTestCA(t, "old"), newTestCA(t, "next"), newTestCA(t, "x")
	pemOld, pemNext := string(old.CertPEM), string(next.CertPEM)
	odd := strings.ReplaceAll(string(x.CertPEM), "\n", "\r\n") // line ends that the deployer does not write
	trusts := func(trusted ...*pki.CertificateAuthority) clusterCAs {
		cas := clusterCAs{others: []*x509.Certificate{old.Certificate, next.Certificate}}
		for _, ca := range trusted {
			cas.trusted = append(cas.trusted, ca.Certificate)
		}
		return cas
	}
	for name, tt := range map[string]struct {
		cas         clusterCAs
		there, want string
	}{
		"one comes":          {trusts(old, next), "# X\r\n" + odd + "\n# ours\n" + pemOld + "# end\n", "# X\r\n" + odd + "\n# ours\n" + pemOld + "# end\n" + pemNext},
		"one goes":           {trusts(next), "# ours\n" + pemOld + "# X\n" + odd + "\n" + pemNext, "# ours\n# X\n" + odd + "\n" + pemNext},
		"no line end":        {trusts(old, next), pemOld + "# end", pemOld + "# end\n" + pemNext},
		"one for another":    {trusts(next), odd + pemOld + "# end", odd + "# end\n" + pemNext},
		"one that is double": {trusts(next), pemOld + "a\n" + pemOld + "b\n" + pemNext, "a\nb\n" + pemNext},
		"nothing to do":      {trusts(old), "# a" + "\n" + pemOld + " \t", "# a\n" + pemOld + " \t"},
	} {
		there, err := readBundle([]byte(tt.there))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if b := tt.cas.mergeBundle(there); string(b.data) != tt.want {
			t.Errorf("%s: got\n%s\nwant\n%s", name, b.data, tt.want)
		}
	}
}

// A client whose CA file has only others can be one of another cluster.
func TestClusterCAs_Knows(t *testing.T) {
	old, next, x := newTestCA(t, "old"), newTestCA(t, "next"), newTestCA(t, "x")
	cas := clusterCAs{trusted: []*x509.Certificate{next.Certificate}, others: []*x509.Certificate{old.Certificate, next.Certificate}}
	for _, tt := range []struct {
		there []*pki.CertificateAuthority
		want  bool
	}{{nil, false}, {[]*pki.CertificateAuthority{x}, false}, {[]*pki.CertificateAuthority{x, old}, true}, {[]*pki.CertificateAuthority{next}, true}} {
		var there []bundlePart
		for _, ca := range tt.there {
			there = append(there, bundlePart{ca.CertPEM, ca.Certificate})
		}
		if b := cas.mergeBundle(there); cas.knows(&b) != tt.want {
			t.Errorf("%d CAs: got %t", len(there), !tt.want)
		}
	}
}

func TestForeignText(t *testing.T) {
	cas := clusterCAs{trusted: []*x509.Certificate{newTestCA(t, "prod").Certificate}}
	if got := cas.foreignText(nil); got != "" {
		t.Errorf("got %q for nothing", got)
	}
	var foreign []*x509.Certificate
	for range foreignShown + 1 {
		foreign = append(foreign, newTestCA(t, "x").Certificate)
	}
	if got := cas.foreignText(foreign); !strings.HasPrefix(got, "11 certificates") || !strings.HasSuffix(got, "and 1 more") {
		t.Errorf("got %q", got)
	}
	// A CA that can be one of the cluster is always named, and comes first.
	earlier := newTestCA(t, "prod").Certificate
	got := cas.foreignText(append(foreign, earlier))
	if !strings.Contains(got, "stay: "+describeCA(earlier)) || !strings.Contains(got, "take it out by hand") {
		t.Errorf("got %q", got)
	}
	// A rotation gives the next CA a year, so an earlier one has another name.
	for _, names := range [][2]string{{"prod Root CA", "prod Root CA 2026"}, {"prod Root CA 2026", "prod Root CA"}, {"prod Root CA 2026-2", "prod Root CA 2026"}} {
		cas := clusterCAs{trusted: []*x509.Certificate{{Subject: pkix.Name{CommonName: names[0]}}}}
		if got := cas.foreignText([]*x509.Certificate{{Subject: pkix.Name{CommonName: names[1]}}}); !strings.Contains(got, "by hand") {
			t.Errorf("%q: got %q", names, got)
		}
	}
	if got := cas.foreignText(foreign[:1]); !strings.HasPrefix(got, "1 certificate there is") || strings.Contains(got, "by hand") {
		t.Errorf("got %q", got)
	}
}

// The machines get the CAs that the nodes have at the step. What a rotation retired is known, and
// a key or another file beside it does not count.
func TestClusterCAs(t *testing.T) {
	for step, want := range map[caStep]string{
		caPrepared: "trusted old, others ", caTrust: "trusted old next, others old next",
		caIssue: "trusted next old, others old next", caDrop: "trusted next, others old next", caCancel: "trusted old, others old next",
	} {
		t.Run(string(step), func(t *testing.T) {
			c := newRotationCase(t, nil, false).at(t, step)
			earlier := newTestCA(t, "earlier")
			writeFiles(t, c.plan.BaseDir(), map[string]string{
				"certs/retired/norca-ca-0123456789abcdef.pem": string(earlier.CertPEM),
				"certs/retired/notes.pem":                     string(newTestCA(t, "no").CertPEM),
			})
			cas, err := c.loaded(t).clusterCAs()
			if err != nil {
				t.Fatal(err)
			}
			names := func(list []*x509.Certificate) string {
				var res []string
				for _, cert := range list {
					for name, ca := range map[string]*pki.CertificateAuthority{"old": c.old, "next": c.next, "earlier": earlier} {
						if cert.Equal(ca.Certificate) && !slices.Contains(res, name) {
							res = append(res, name)
						}
					}
				}
				return strings.Join(res, " ")
			}
			got := "trusted " + names(cas.trusted) + ", others " + strings.TrimSpace(strings.ReplaceAll(names(cas.others), "earlier", ""))
			if got != want {
				t.Errorf("got %q, want %q", got, want)
			}
			if !strings.Contains(names(cas.others), "earlier") {
				t.Errorf("the CA of the earlier rotation is not known: %s", describeCAs(cas.others))
			}
		})
	}
	// After the end the certificate in retired/ says which CA was one of the cluster. Files of the
	// user are not copied to there, but what send-ca gave to somebody is noted.
	for name, configured := range map[string]bool{"ended": false, "ended with the files of the user": true} {
		t.Run(name, func(t *testing.T) {
			c := newRotationCase(t, nil, configured).at(t, caTrust)
			if configured {
				r := c.loaded(t)
				cas, err := r.clusterCAs()
				if err := errors.Join(err, r.noteSent(&cas), r.noteSent(&cas)); err != nil {
					t.Fatal(err)
				}
			}
			for _, step := range []caStep{caIssue, caDrop} {
				if configured && step == caDrop {
					c.nameCA(nextCACert, nextCAKey)
				}
				if err := c.files().advance(c.rot, step); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.files().end(c.rot); err != nil {
				t.Fatal(err)
			}
			cas, err := c.loaded(t).clusterCAs()
			if err != nil || !slices.ContainsFunc(cas.others, c.old.Certificate.Equal) || !slices.EqualFunc(cas.trusted, []*x509.Certificate{c.next.Certificate}, (*x509.Certificate).Equal) {
				t.Errorf("got trusted %s and others %s, %v", describeCAs(cas.trusted), describeCAs(cas.others), err)
			}
		})
	}
	t.Run("no rotation", func(t *testing.T) {
		c := newRotationCase(t, nil, false)
		if err := os.RemoveAll(filepath.Join(c.plan.BaseDir(), "certs", "retired")); err != nil {
			t.Fatal(err)
		}
		cas, err := c.loaded(t).clusterCAs()
		if err != nil || len(cas.others) != 0 || len(cas.trusted) != 1 || !cas.trusted[0].Equal(c.old.Certificate) {
			t.Errorf("got %+v, %v", cas, err)
		}
	})
}
