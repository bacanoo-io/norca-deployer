// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"crypto/tls"
	"encoding/pem"
	"fmt"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/platform/storage"
	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// admissionFile is a file of an admission webhook that apply uploads into
// the TLS directory of every server.
type admissionFile struct {
	name    string // in the TLS directory (admissionFileName)
	content []byte
	mode    os.FileMode
}

// resolveAdmissionFiles reads the files of the admission webhooks of the
// plan on the deployer machine, once for every server: the CA bundles and
// the client certificates as they are, the keys decrypted when the master
// key encrypted them. A file that holds no certificate, or a key that is
// not the one of its certificate, is an error before any node is changed.
func resolveAdmissionFiles(plan *config.DeploymentPlan, store *state.Store) ([]admissionFile, error) {
	if plan.Admission.Empty() {
		return nil, nil
	}
	var res []admissionFile
	for _, w := range plan.Admission.Webhooks {
		what := "admission.webhooks[" + w.Name + "]"
		if w.CAFile != "" {
			data, err := readCertificates(store, plan.ResolveLocalPath(w.CAFile))
			if err != nil {
				return nil, fmt.Errorf("%s: ca_file: %w", what, err)
			}
			res = append(res, admissionFile{admissionFileName(w.Name, admissionCA), data, 0o644})
		}
		if w.CertFile == "" {
			continue
		}
		cert, err := readCertificates(store, plan.ResolveLocalPath(w.CertFile))
		if err != nil {
			return nil, fmt.Errorf("%s: cert_file: %w", what, err)
		}
		keyPath := plan.ResolveLocalPath(w.KeyFile)
		key, ok, err := store.ReadUserSecret(keyPath)
		if err != nil {
			return nil, fmt.Errorf("%s: key_file: %w", what, err)
		}
		if !ok {
			return nil, fmt.Errorf("%s: key_file %s not found", what, keyPath)
		}
		keyPEM := []byte(key + "\n")
		if _, err := tls.X509KeyPair(cert, keyPEM); err != nil {
			return nil, fmt.Errorf("%s: cert_file and key_file are not a certificate and its key: %w", what, err)
		}
		res = append(res,
			admissionFile{admissionFileName(w.Name, admissionCert), cert, 0o644},
			admissionFile{admissionFileName(w.Name, admissionKey), keyPEM, 0o600})
	}
	return res, nil
}

// readCertificates reads a PEM file that must hold certificates only, at
// least one.
func readCertificates(store *state.Store, path string) ([]byte, error) {
	data, err := store.ReadUserFile(path)
	if err != nil {
		return nil, err
	}
	n := 0
	for rest := data; ; {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("%s holds a %s block; only certificates belong there", path, block.Type)
		}
		n++
	}
	if n == 0 {
		return nil, fmt.Errorf("%s holds no PEM certificate", path)
	}
	return data, nil
}

// syncAdmissionFiles writes the files of the admission webhooks into the
// TLS directory of a server and removes the files of webhooks the plan no
// longer has. It reports whether a file was written: the agent reads them
// when it starts.
func syncAdmissionFiles(conn connector.Connector, paths *storage.ResolvedPaths, files []admissionFile) (bool, error) {
	changed := false
	keep := make([]string, 0, len(files))
	for _, f := range files {
		c, err := connector.SyncFile(conn, joinPath(paths, paths.TLSDir, f.name), f.content, f.mode)
		if err != nil {
			return false, err
		}
		changed = changed || c
		keep = append(keep, f.name)
	}
	if p, ok := conn.(*connector.PreviewConn); ok {
		return changed, previewAdmissionCleanup(p, paths, keep)
	}
	if _, err := connector.Change(conn, "the files of former admission webhooks are removed", admissionCleanupCommand(paths, keep)); err != nil {
		return false, fmt.Errorf("removing the files of former admission webhooks: %w", err)
	}
	return changed, nil
}

// previewAdmissionCleanup records what admissionCleanupCommand would remove.
func previewAdmissionCleanup(p *connector.PreviewConn, paths *storage.ResolvedPaths, keep []string) error {
	cmd, sep := "for f in "+connector.ShellQuote(paths.TLSDir)+"/admission-*.pem; do [ ! -e \"$f\" ] || printf '%s\\n' \"$f\"; done", "/"
	if strings.EqualFold(paths.Platform, "windows") {
		cmd, sep = "Get-ChildItem -LiteralPath "+connector.PSQuote(paths.TLSDir)+" -Filter 'admission-*.pem' -ErrorAction SilentlyContinue | "+
			"ForEach-Object { $_.FullName }", `\`
	}
	out, err := connector.Query(p, cmd)
	if err != nil {
		return fmt.Errorf("the files of former admission webhooks: %w (output: %s)", err, strings.TrimSpace(out))
	}
	for line := range strings.Lines(out) {
		file := strings.TrimSpace(line)
		name := file[strings.LastIndex(file, sep)+1:]
		if !strings.HasPrefix(name, "admission-") || slices.Contains(keep, name) {
			continue
		}
		if _, err := p.Remove(joinPath(paths, paths.TLSDir, name), true); err != nil {
			return err
		}
	}
	return nil
}

// admissionCleanupCommand removes the admission-*.pem files of the TLS
// directory that keep does not name: the files of webhooks the plan no
// longer has.
func admissionCleanupCommand(paths *storage.ResolvedPaths, keep []string) string {
	sort.Strings(keep)
	if strings.EqualFold(paths.Platform, "windows") {
		names := make([]string, len(keep))
		for i, k := range keep {
			names[i] = connector.PSQuote(k)
		}
		return "Get-ChildItem -LiteralPath " + connector.PSQuote(paths.TLSDir) + " -Filter 'admission-*.pem' -ErrorAction SilentlyContinue | " +
			"Where-Object { @(" + strings.Join(names, ", ") + ") -notcontains $_.Name } | Remove-Item -Force"
	}
	q := connector.ShellQuote
	if len(keep) == 0 {
		return "rm -f " + q(paths.TLSDir) + "/admission-*.pem"
	}
	names := make([]string, len(keep))
	for i, k := range keep {
		names[i] = q(k)
	}
	return "for f in " + q(paths.TLSDir) + "/admission-*.pem; do [ -e \"$f\" ] || continue; " +
		"case \"${f##*/}\" in " + strings.Join(names, "|") + ") ;; *) rm -f \"$f\" ;; esac; done"
}
