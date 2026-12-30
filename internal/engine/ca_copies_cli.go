// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// The certificate of the operator, certs/cli.pem, on a machine with cli: true. It is there as a pair
// with its key, beside the CA file. The key opens the API of the cluster, so it is on the machine
// only once: no old one stays when the new one is in its place.

// cliPair is the pair of the directory of the plan.
type cliPair struct {
	cert      *x509.Certificate
	certPEM   []byte
	keyPEM    []byte
	unusable  error // why nobody gets it
	forWrites bool  // the key was read too
}

// readCLIPair reads the pair of the directory. A run that only reads does not open the key.
func (r *Runner) readCLIPair() *cliPair {
	dir := filepath.Join(r.plan.BaseDir(), "certs")
	p := &cliPair{forWrites: r.reading == nil}
	fail := func(format string, args ...any) *cliPair {
		p.unusable = fmt.Errorf("the machine gets no "+config.CLICertName+": "+format+". Run apply first", args...)
		return p
	}
	var err error
	if p.certPEM, err = os.ReadFile(filepath.Join(dir, config.CLICertName)); errors.Is(err, os.ErrNotExist) {
		return fail("certs/%s is not there yet", config.CLICertName)
	} else if err != nil {
		return fail("%w", err)
	}
	if p.cert, err = parseCertificatePEM(p.certPEM); err != nil {
		return fail("certs/%s cannot be used: %w", config.CLICertName, err)
	}
	if p.cert.CheckSignatureFrom(r.ca.Certificate) != nil {
		return fail("certs/%s is not signed by the CA that signs now", config.CLICertName)
	}
	if why := notValidNow(p.cert); why != "" {
		return fail("certs/%s %s", config.CLICertName, why)
	}
	if !p.forWrites {
		return p
	}
	if p.keyPEM, err = os.ReadFile(filepath.Join(dir, config.CLIKeyName)); err != nil {
		return fail("%w", err)
	}
	if !isKeyOf(p.certPEM, p.keyPEM) {
		return fail("certs/%s is not the key of certs/%s", config.CLIKeyName, config.CLICertName)
	}
	return p
}

// pairCopy is the pair as a machine has it.
type pairCopy struct {
	cert, key remoteFile
	// whole: the files are a pair.
	whole bool
	// lacks is why the machine needs the pair, "" when it has the current one.
	lacks string
	// err is why the files stay as they are, or what went wrong.
	err  error
	sent bool
}

// due says that the machine needs the pair and can get it.
func (p *pairCopy) due() bool { return p != nil && p.err == nil && p.lacks != "" }

// lookAtPair compares the pair of a machine with that of the directory.
func (cs *caCopies) lookAtPair(c *caCopy) *pairCopy {
	p := &pairCopy{}
	p.err = cs.comparePair(c, p)
	return p
}

func (cs *caCopies) comparePair(c *caCopy, p *pairCopy) (err error) {
	if cs.cli.unusable != nil {
		return cs.cli.unusable
	}
	files := c.files()
	certPath, keyPath := c.CLIPaths(c.path)
	if p.cert, err = files.look(certPath); err != nil {
		return err
	}
	if p.key, err = files.look(keyPath); err != nil {
		return err
	}
	// Whoever made a link says where it leads, also after this look.
	for _, f := range []struct {
		remoteFile
		name string
	}{{p.cert, certPath}, {p.key, keyPath}} {
		if f.link {
			return fmt.Errorf("%s and %s stay as they are: %s is a link. Remove it, and the machine gets the pair", certPath, config.CLIKeyName, f.name)
		}
	}
	used := []string{c.file.path}
	if c.client != nil {
		used = append(used, c.client.cert.path, c.client.key.path)
	}
	for _, f := range []string{p.cert.path, p.key.path} {
		if slices.Contains(used, f) {
			return fmt.Errorf("%s stays as it is: something else uses it", f)
		}
	}
	var cert, key, oldCert, oldKey []byte
	for _, f := range []struct {
		path string
		data *[]byte
	}{{p.cert.path, &cert}, {p.key.path, &key}, {p.cert.path + keptSuffix, &oldCert}, {p.key.path + keptSuffix, &oldKey}} {
		if *f.data, _, err = readNodeFile(c.conn, f.path); err != nil {
			return err
		}
	}
	p.whole = isKeyOf(cert, key)
	switch {
	case hasMore(cert):
		return fmt.Errorf("%s stays as it is: it has more than a certificate", p.cert.path)
	case hasMore(key):
		return fmt.Errorf("%s stays as it is: it has more than a key", p.key.path)
	case cert != nil && !cs.isClientPEM(cert):
		return fmt.Errorf("%s stays as it is: it is not a client certificate of this cluster", p.cert.path)
	case key != nil && !p.whole && !isKeyOf(cs.cli.certPEM, key) && !cs.stopped(cert, oldCert, oldKey):
		return fmt.Errorf("%s stays as it is: it is not the key of the %s there, or of that of this directory", p.key.path, config.CLICertName)
	case cert == nil && key == nil:
		p.lacks = "it does not have certs/" + config.CLICertName + " yet"
	case !p.whole || !cs.isCLICert(cert):
		p.lacks = "its " + config.CLICertName + " and the key are not the current ones"
	case oldKey != nil:
		p.lacks = "a copy of its old key is still there"
	}
	return nil
}

// stopped says that a run ended in the middle of a change of the pair: the old one is there beside
// the files, as only send-ca does it. It takes the names away one after the other, so the old
// certificate can still be in its place.
func (cs *caCopies) stopped(cert, oldCert, oldKey []byte) bool {
	if oldCert == nil {
		oldCert = cert
	}
	return cs.isClientPEM(oldCert) && isKeyOf(oldCert, oldKey)
}

// hasMore says that a file has something beside its first block. send-ca does not write such files:
// somebody put it together and needs the rest.
func hasMore(data []byte) bool {
	block, rest := pem.Decode(data)
	return block != nil && (!bytes.HasPrefix(bytes.TrimSpace(data), []byte("-----BEGIN ")) || len(bytes.TrimSpace(rest)) > 0)
}

func (cs *caCopies) isCLICert(data []byte) bool {
	cert, err := parseCertificatePEM(data)
	return err == nil && cert.Equal(cs.cli.cert)
}

// isClientPEM says that a file begins with a client certificate of a CA of this cluster, also one of
// an earlier CA. The certificates of the servers can log in as a client too, but have other names.
func (cs *caCopies) isClientPEM(data []byte) bool {
	cert, err := parseCertificatePEM(data)
	if err != nil || cert.IsCA || !slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageClientAuth) ||
		!strings.HasPrefix(cert.Subject.CommonName, "client.") || !strings.HasSuffix(cert.Subject.CommonName, ".norca") {
		return false
	}
	return trustedBy(cert, cs.trusted) || trustedBy(cert, cs.others)
}

// sendPair writes the pair. mark is the file that says that a service has to restart, if one does.
func (cs *caCopies) sendPair(c *caCopy, mark string) error {
	p := c.pair
	if err := c.files().writePair(p, c.file.path, cs.cli.certPEM, cs.cli.keyPEM, mark); err != nil {
		return fmt.Errorf("%s and its key cannot be written: %w", p.cert.path, err)
	}
	p.lacks, p.sent = "", true
	return nil
}

// swapPosix puts the pair in its place. The key goes first when there is an old one, so nobody finds
// the new certificate with the old key. What fails brings the old pair back. The pair gets the owner
// of the CA file, which has to be a file for that: a link could name the file of somebody else.
const swapPosix = `norca_staged=
norca_moved=
norca_end() {
  if [ "$norca_moved" = yes ]; then
    for norca_file in "$norca_key" "$norca_cert"; do
      if [ ! -e "norca-old/$norca_file" ] || norca_put "norca-old/$norca_file"; then rm -f "../$norca_file$norca_kept"; fi
    done
  fi
  cd /
  if [ -n "$norca_staged" ]; then norca_unstage "$norca_dir" "$norca_stage" || :; fi
  rm -rf "$norca_up"
}
trap norca_end EXIT
norca_owner=$(norca_in "$norca_ca_dir"; set -f; set -- $(ls -ldn "./$norca_ca"); case $1 in -*) echo "$3:$4" ;; esac)
[ -n "$norca_owner" ] || norca_fail 'the CA file there is a link now, or no file'
norca_staged=yes
norca_stage "$norca_dir" "$norca_stage"
norca_make() {
  ( set -C; : >"norca-new/$2" )
  chmod "$3" "norca-new/$2"
  cat "$norca_up/$1" >"norca-new/$2"
  norca_give "$norca_owner" "norca-new/$2" 'the CA file there belongs to somebody else, and the pair cannot get its owner'
  chcon --reference="$norca_ca_dir/$norca_ca" "norca-new/$2" 2>/dev/null || :
}
norca_make key "$norca_key" 0600
norca_make cert "$norca_cert" 0644
for norca_file in "$norca_key" "$norca_cert"; do
  if [ "$norca_whole" != yes ] && norca_there "$norca_file$norca_kept"; then norca_pin "$norca_file$norca_kept" "norca-old/$norca_file"
  elif norca_there "$norca_file"; then norca_pin "$norca_file" "norca-old/$norca_file"; fi
done
norca_moved=yes
for norca_file in "$norca_key" "$norca_cert"; do
  if [ -e "norca-old/$norca_file" ]; then
    ln "norca-old/$norca_file" "norca-new/$norca_file$norca_kept" 2>/dev/null || cp -p "norca-old/$norca_file" "norca-new/$norca_file$norca_kept"
    norca_put "norca-new/$norca_file$norca_kept"
  fi
done
if [ -n "$norca_mark" ]; then norca_set_mark "$norca_mark_dir" "$norca_mark"; fi
if norca_there "$norca_key"; then
  norca_put "norca-new/$norca_key"
  norca_put "norca-new/$norca_cert"
else
  norca_put "norca-new/$norca_cert"
  norca_put "norca-new/$norca_key"
fi
norca_moved=done
rm -f "../$norca_key$norca_kept" "../$norca_cert$norca_kept"`

// swapWindows is swapPosix for Windows. The key gets rights for the owner of the CA file, the
// administrators and the system only, and the certificate those of the CA file.
const swapWindows = `
  $owner = Owner $ca
  Put "$up\key" $upKey $null $owner
  Put "$up\cert" $upCert $ca $owner
  $pair = @($key, $cert)
  if ($whole) { foreach ($file in $pair) { Drop ($file + $kept) } }
  ` + markWindows + `  try {
    foreach ($file in $pair) {
      if (Test-Path -LiteralPath ($file + $kept)) { Drop $file } elseif (Test-Path -LiteralPath $file) { [IO.File]::Move($file, $file + $kept) }
    }
    [IO.File]::Move($upKey, $key)
    [IO.File]::Move($upCert, $cert)
  } catch {
    $why = $_
    foreach ($file in $pair) { if (Test-Path -LiteralPath ($file + $kept)) { Place ($file + $kept) $file } }
    throw $why
  }
  foreach ($file in $pair) { Drop ($file + $kept) }
} finally { Drop $upKey; Drop $upCert }`

// writePair puts the pair in its place. The old one is there under other names only until the new one
// is in its place.
func (m remoteFiles) writePair(p *pairCopy, ca string, certPEM, keyPEM []byte, mark string) error {
	parts := []uploadPart{{"key", keyPEM}, {"cert", certPEM}}
	if m.windows {
		return m.writePairWindows(p, ca, parts, mark)
	}
	dir, key := place(p.key.path)
	certDir, cert := place(p.cert.path)
	if certDir != dir {
		return errors.New("the certificate and the key are not in one directory. Run the command again")
	}
	up, err := m.upload(parts...)
	if err != nil {
		return err
	}
	caDir, caName := place(ca)
	markDir, markName := place(mark)
	whole := "no"
	if p.whole {
		whole = "yes"
	}
	cmd := safePosix + m.vars([2]string{"ca_dir", caDir}, [2]string{"ca", caName}, [2]string{"dir", dir}, [2]string{"cert", cert}, [2]string{"key", key},
		[2]string{"up", up}, [2]string{"mark_dir", markDir}, [2]string{"mark", markName}, [2]string{"seen", m.seen}, [2]string{"kept", keptSuffix}, [2]string{"whole", whole},
		[2]string{"stage", key + uploadSuffix + callName()}) + swapPosix
	if out, err := connector.Change(m.conn, p.cert.path+" and its key are written", cmd); err != nil {
		return errors.Join(fmt.Errorf("%w (output: %s)", err, strings.TrimSpace(out)), m.removeUpload(up))
	}
	return nil
}

func (m remoteFiles) writePairWindows(p *pairCopy, ca string, parts []uploadPart, mark string) error {
	id, whole := uploadSuffix+callName(), ""
	if p.whole {
		whole = "yes"
	}
	script := holdWindows + putWindows + m.vars([2]string{"ca", ca}, [2]string{"cert", p.cert.path}, [2]string{"key", p.key.path}, [2]string{"upCert", p.cert.path + id},
		[2]string{"upKey", p.key.path + id}, [2]string{"mark", mark}, [2]string{"seen", m.seen}, [2]string{"kept", keptSuffix}, [2]string{"whole", whole}) +
		"try {\n" + m.hold(p.key.path) + swapWindows
	up, err := m.upload(append(parts, uploadPart{uploadScript, []byte(script)})...)
	if err != nil {
		return err
	}
	return m.runUpload(p.cert.path+" and its key are written", up)
}
