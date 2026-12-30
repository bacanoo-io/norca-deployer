// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/state"
)

// How far the regions are in a rotation of the cluster CA. The next step waits for all of them.

// caRegion is the progress of a region, in certs/ca-rotation-<region>.json. Only an apply of this
// region writes it, so two regions can work side by side, and pki send-ca, which has the lock alone.
type caRegion struct {
	Version int `json:"version"`
	// Next is the next CA of the rotation. The file of an earlier rotation says nothing about
	// this one.
	Next string `json:"next"`
	// OtherCA: the plan of the region has another CA, or no TLS, so no step waits for it.
	OtherCA bool `json:"other_ca,omitempty"`
	// Nodes are the steps that the nodes finished last, by config.NodeKey.
	Nodes map[string]caStep `json:"nodes,omitempty"`
	// Behind are the servers that came back with older CAs than the step can use, by
	// config.NodeKey, until their agents were healthy after a restart. The CA files on them can be
	// new while the agents still run with the old ones.
	Behind []string `json:"behind,omitempty"`
	// NodeScaling: the region makes machines, which get the CAs of the step from a Variable.
	NodeScaling bool `json:"node_scaling,omitempty"`
	// VariableStep is the step whose CAs are in that Variable, and VariableAt is when the servers
	// got it, by their clock. It has no time when the region never had the Variable.
	VariableAt   time.Time `json:"variable_at,omitzero"`
	VariableStep caStep    `json:"variable_step,omitempty"`
	// Followed is the step that every machine outside the plan followed, when an apply looked last.
	Followed caStep `json:"followed,omitempty"`
	// JoinsUntil is until when a machine with the CAs of the step before could still join, when an
	// apply looked last. It is zero when none could any more.
	JoinsUntil time.Time `json:"joins_until,omitzero"`
	// FirstEnd is the certificate of the region that ends first, when the key is lost and nobody
	// can renew it before the step issue.
	FirstEnd *certEnd `json:"first_end,omitempty"`
	// Renewed are the IDs of the machines that got a new certificate from norca-join after
	// VariableAt. Each needs a request, so nobody asks for them again.
	Renewed []string `json:"renewed,omitempty"`
	// Confirmed are the machines of which only a person knows that they followed a step.
	Confirmed *caConfirmed `json:"confirmed,omitempty"`
	// Sent are the clients outside the plan that pki send-ca saw run with the files of a step, by
	// their IDs. A note is about this one machine and says nothing about others.
	Sent map[string]caSent `json:"sent,omitempty"`
	// Replaced are the node groups that --replace-machines gave a new generation, by their names.
	Replaced map[string]caReplaced `json:"replaced,omitempty"`
}

// caConfirmed are the machines that somebody confirmed for a step, their names by their IDs.
type caConfirmed struct {
	Step     caStep            `json:"step"`
	Machines map[string]string `json:"machines"`
}

func (rot *caRotation) newRegion() *caRegion {
	return &caRegion{Version: caRotationVersion, Next: rot.Next, Nodes: map[string]caStep{}}
}

const caRegionPrefix = "ca-rotation-"

func (f caRotationFiles) regionPath(region string) string {
	return filepath.Join(f.dir, caRegionPrefix+region+".json")
}

// readRegion reads the progress of a region, nil when it has none in this rotation. The store
// does not note this file: it changes while an apply runs, and that is no reason for a check of
// the daemon to begin again.
func (f caRotationFiles) readRegion(rot *caRotation, region string) (*caRegion, error) {
	path := f.regionPath(region)
	data, err := state.ReadFile(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("the progress of the region %q: %w", region, err)
	}
	reg := &caRegion{}
	err = caRotationVersionOf(data)
	if err == nil {
		err = json.Unmarshal(data, reg)
	}
	switch {
	case err != nil:
		return nil, fmt.Errorf("the progress of the region %q (%s): %w", region, path, err)
	case reg.Next != rot.Next:
		return nil, nil
	case reg.Nodes == nil:
		reg.Nodes = map[string]caStep{}
	}
	return reg, nil
}

func (f caRotationFiles) writeRegion(region string, reg *caRegion) error {
	data, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return err
	}
	if err := f.disk.write(f.regionPath(region), append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("failed to save the progress of the region %q in the rotation of the cluster CA: %w", region, err)
	}
	return nil
}

// removeRegions removes the progress of all regions.
func (f caRotationFiles) removeRegions() error {
	entries, err := os.ReadDir(f.dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if name := e.Name(); strings.HasPrefix(name, caRegionPrefix) && strings.HasSuffix(name, ".json") {
			if err := f.disk.remove(filepath.Join(f.dir, name)); err != nil {
				return err
			}
		}
	}
	return nil
}

// installedRegion is a region with nodes that an apply installed from this directory.
type installedRegion struct {
	name string
	// own: it is the region of the plan.
	own bool
	// list is the path of its list of installed nodes, and nodes are their names. err: nobody
	// can read it.
	list  string
	nodes []string
	err   error
}

// installedRegions are the regions with a list of installed nodes beside the plan. The files
// tell which names are one region, as the disk can take "EU" and "eu" for the same name.
func (f caRotationFiles) installedRegions() ([]installedRegion, error) {
	lists := f.store.ReadOnly() // another store could write over a list that an apply changes now
	entries, err := os.ReadDir(lists.Dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("the lists of installed nodes: %w", err)
	}
	var res []installedRegion
	for _, e := range entries {
		name, isJSON := strings.CutSuffix(e.Name(), ".json")
		name, isNodes := strings.CutPrefix(name, "nodes-")
		if !isJSON || !isNodes {
			continue
		}
		reg := installedRegion{name: name, own: name == f.region, list: lists.Path(e.Name())}
		if strings.EqualFold(name, f.region) && sameLocalFile(reg.list, lists.Path("nodes-"+f.region+".json")) {
			reg.name, reg.own = f.region, true
		}
		installed, err := lists.LoadInstalled(reg.name)
		if err != nil {
			reg.err = fmt.Errorf("the installed nodes of the region %q, which can use this CA too: %w", reg.name, err)
		} else {
			reg.nodes = installed.Keys()
		}
		if err != nil || len(reg.nodes) > 0 {
			res = append(res, reg)
		}
	}
	return res, nil
}

// regionNames are the region of the plan and those with installed nodes.
func (f caRotationFiles) regionNames() ([]string, error) {
	regions, err := f.installedRegions()
	if err != nil {
		return nil, err
	}
	names := []string{f.region}
	for _, reg := range regions {
		if reg.err != nil {
			return nil, reg.err
		}
		if !reg.own {
			names = append(names, reg.name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// caWait is a region that has not finished the step of the rotation.
type caWait struct {
	region string
	own    bool
	// list is the path of the list of installed nodes, and nodes are those without the step. err:
	// nobody knows how far the region is.
	list  string
	nodes []string
	// variable: the Variable of node scaling does not have the CAs of the step. machines: nobody
	// saw yet that all machines outside the plan followed it.
	variable, machines bool
	// joinsUntil and firstEnd are those of the region.
	joinsUntil time.Time
	firstEnd   *certEnd
	err        error
}

func (w caWait) open() bool { return w.err != nil || len(w.nodes) > 0 || w.variable || w.machines }

// onlyMachines says that an immediate rotation does not wait for this region.
func (w caWait) onlyMachines() bool {
	return w.err == nil && len(w.nodes) == 0 && !w.variable
}

// waits are the regions that have not finished the step. The next one can begin when there is
// none. A region that never took part counts, except after a cancel: its nodes do not have the
// next CA, which a cancel takes from them.
func (f caRotationFiles) waits(rot *caRotation) ([]caWait, error) {
	if rot.Step == caPrepared {
		return nil, nil
	}
	regions, err := f.installedRegions()
	if err != nil {
		return nil, err
	}
	var res []caWait
	for _, reg := range regions {
		w := caWait{region: reg.name, own: reg.own, list: reg.list, err: reg.err}
		if w.err == nil {
			var progress *caRegion
			progress, w.err = f.readRegion(rot, reg.name)
			switch {
			case w.err != nil:
			case progress != nil && progress.OtherCA, progress == nil && rot.Step == caCancel:
				continue
			default:
				w.nodes = slices.DeleteFunc(reg.nodes, func(key string) bool {
					return progress != nil && progress.Nodes[key] == rot.Step
				})
				w.others(progress, rot)
			}
		}
		if w.open() {
			res = append(res, w)
		}
	}
	return res, nil
}

// others looks what is open in a region beside its nodes.
func (w *caWait) others(progress *caRegion, rot *caRotation) {
	w.variable = progress != nil && progress.NodeScaling && progress.VariableStep != rot.Step
	w.machines = progress != nil && rot.Step.needsMachines() && !rot.Immediately && progress.Followed != rot.Step
	if w.machines {
		w.joinsUntil = progress.JoinsUntil
	}
	if progress != nil && rot.LostKey && !rot.Step.nextSigns() {
		w.firstEnd = progress.FirstEnd
	}
}

// text says in one line for what the rotation waits.
func (w caWait) text(step caStep) string {
	var what string
	if w.err != nil {
		what = fmt.Sprintf("nobody can tell how far the region %q is: %v", w.region, w.err)
	} else {
		what = fmt.Sprintf("the region %q has not finished the step %q", w.region, step)
		if len(w.nodes) > 0 {
			what += " on " + fewNames(w.nodes)
		}
		switch {
		case w.variable:
			what += ": the Variable of node scaling does not have the CAs of the step, and an apply of the whole plan writes it"
		case w.machines && len(w.nodes) == 0:
			what += ": no apply saw yet that the machines outside the plan followed. `norca-deployer plan` for this region names them"
			if !w.joinsUntil.IsZero() {
				what += ". Machines that boot now can still join until " + w.joinsUntil.Format(minuteLayout)
			}
		}
	}
	if w.firstEnd != nil {
		what += ". " + w.firstEnd.text()
	}
	if w.own && len(w.nodes) > 0 {
		what += ". If one of these nodes is gone for good, put it into inventory.decommission with unreachable: true"
	}
	if w.own {
		return what
	}
	return what + ". Apply its plan. If that plan has another CA or no TLS, its apply says so, and no step waits for the region " +
		"any more. If the region is gone, move " + w.list + " away: no step waits for it then, and the rotation does not reach " +
		"nodes of it that still run"
}
