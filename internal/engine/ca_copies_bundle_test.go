// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto/x509"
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
		"text":                 {"hello", nil, "text that is no certificate"},
		"text before":          {"# my CA\n" + pemA, nil, "text that is no certificate"},
		"text between":         {pemA + "x\n" + pemB, nil, "text that is no certificate"},
		"text after":           {pemA + "x", nil, "text that is no certificate"},
		"a cut block before":   {"-----BEGIN CERTIFICATE-----\nMII\n" + pemA, nil, "text that is no certificate"},
		"a key":                {pemA + string(a.KeyPEM), nil, "a private key"},
		"a key alone":          {string(a.KeyPEM), nil, "a private key"},
		"another block":        {"-----BEGIN DH PARAMETERS-----\nMIIB\n-----END DH PARAMETERS-----\n", nil, "something else"},
		"no CA":                {pemA + string(leaf.CertPEM), nil, "not one of a CA"},
		"unreadable":           {broken, nil, "nobody can read"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := readBundle([]byte(tt.data))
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
		"both in the other order":     {both, list(next, old), list(old, next), nil, true},
		"among others":                {both, list(x, old, y, next), list(old, next, x, y), list(x, y), true},
		"others and the old one":      {both, list(x, old, y), list(old, next, x, y), list(x, y), false},
		"only others":                 {both, list(x), list(old, next, x), list(x), false},
		"the old one goes":            {last, list(old, next, x), list(next, x), list(x), false},
		"one of an earlier rotation":  {last, list(next, retired), list(next), nil, false},
		"right after the last change": {last, list(next, x), list(next, x), list(x), true},
	} {
		t.Run(name, func(t *testing.T) {
			b := tt.cas.mergeBundle(tt.there)
			got, err := readBundle(b.data)
			if err != nil || !slices.EqualFunc(got, tt.want, (*x509.Certificate).Equal) {
				t.Errorf("got %s, %v\nwant %s", describeCAs(got), err, describeCAs(tt.want))
			}
			if b.fits() != tt.fits || !slices.EqualFunc(b.foreign, tt.foreign, (*x509.Certificate).Equal) {
				t.Errorf("got fits %t and the others %s", b.fits(), describeCAs(b.foreign))
			}
		})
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
