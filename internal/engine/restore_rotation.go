// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// restoreInRotation is the error of a restore while a rotation of the cluster CA runs, with the way
// on. A restore gives all nodes certificates at once, and the steps of a rotation need a cluster.
func (r *Runner) restoreInRotation() error {
	rot, files := r.rotation, r.caRotationFiles()
	text := fmt.Sprintf("a rotation of the cluster CA is at the step %q, and a restore does not go on with it (nothing was changed)", rot.Step)
	if rot.Step == caPrepared && !rot.other {
		return fmt.Errorf("%s. No node knows the next CA yet: `norca-deployer pki rotate-ca --cancel` ends the rotation, and then the restore can begin", text)
	}
	paths, err := files.ofTheRotation(rot)
	if err != nil {
		return fmt.Errorf("%s, and nobody can tell which files are those of the rotation: %w", text, err)
	}
	ca := "Then the restore makes a new CA. The clients of the old cluster do not trust it: the restore gives each client that answers " +
		"a certificate of the new CA, and the others stay out until an apply reaches them. All that is outside the plan needs the new CA too"
	if files.planNames {
		ca = "Then the restore goes on with the CA that the plan names"
	}
	others := ""
	if regions, err := files.regionNames(); err != nil {
		others = fmt.Sprintf("\nNobody can tell whether other regions use this directory (%v). If one does, its cluster needs these files: then move them only in a copy of the directory, and run the restore there", err)
	} else if regions = slices.DeleteFunc(regions, func(name string) bool { return name == files.region }); len(regions) > 0 {
		others = fmt.Sprintf("\nThe regions %s use this directory too, and their clusters need these files. So make a copy of the directory, move the files only in the copy, and run the restore there", strings.Join(regions, ", "))
	}
	return fmt.Errorf("%s. The nodes know the next CA already, so the rotation cannot end without the cluster.\n"+
		"To restore all the same, move these files into another directory. Keep them, and do not delete them. All other files of %s stay where they are:\n    %s\n"+
		"%s. The deployer makes its own client certificates again. It does not make a node CA or an intermediate CA again: use `norca-deployer pki issue-node-ca` and `pki issue-intermediate` after the restore%s",
		text, files.dir, strings.Join(paths, "\n    "), ca, others)
}

// ofTheRotation are the files in certs/ without which the directory knows neither the rotation nor
// its two CAs: the CA that the deployer keeps, the next one, the state, and the certificates that one
// of the two signed. The directory can have other files, such as the libvirt CA and a link root.
func (f caRotationFiles) ofTheRotation(rot *caRotation) ([]string, error) {
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() {
			names = append(names, e.Name())
		}
	}
	move := []string{f.state, f.nextCert, f.nextKey, f.newKey(rot)}
	stays := []byte(nil) // the CA that signs after the files are away
	if f.planNames {
		if stays, err = f.store.ReadUserFile(f.planCert); err != nil {
			return nil, err
		}
	} else {
		move = append(move, f.cert, f.key)
	}
	kept := pemCertificates(stays)
	for _, name := range names {
		path := filepath.Join(f.dir, name)
		if strings.HasPrefix(name, caRegionPrefix) && strings.HasSuffix(name, ".json") {
			move = append(move, path)
			continue
		}
		base, isCert := strings.CutSuffix(name, ".pem")
		if !isCert || slices.Contains(move, path) || strings.HasSuffix(base, "-key") {
			continue
		}
		data, err := f.store.ReadUserFile(path)
		if err != nil {
			return nil, err
		}
		certs := pemCertificates(data)
		if len(certs) == 0 || certs[0].CheckSignatureFrom(rot.old) != nil && certs[0].CheckSignatureFrom(rot.next) != nil {
			continue
		}
		if len(kept) > 0 && certs[0].CheckSignatureFrom(kept[0]) == nil {
			continue
		}
		move = append(move, path, filepath.Join(f.dir, base+"-key.pem"))
	}
	slices.Sort(move)
	return slices.DeleteFunc(slices.Compact(move), noLocalFile), nil
}
