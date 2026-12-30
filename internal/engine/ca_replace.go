// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// apply --replace-machines: node scaling makes new machines in place of those from before a step
// of a rotation, instead of at the end of their certificates. A node group replaces all machines
// whose generation is lower than its own, so raising that is enough.

const nodeGroupKind = "norca.io/NodeGroup"

// caReplaced is the generation that a node group gets for a step.
type caReplaced struct {
	Step       caStep `json:"step"`
	Generation int64  `json:"generation"`
}

// nodeGroup is a node group as the servers have it. All of it is sent back with a change.
type nodeGroup map[string]any

// UnmarshalJSON keeps the numbers as they are written, so that a change sends the same ones back.
func (g *nodeGroup) UnmarshalJSON(data []byte) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	return dec.Decode((*map[string]any)(g))
}

func (g nodeGroup) spec() map[string]any {
	spec, _ := g["Spec"].(map[string]any)
	return spec
}

func (g nodeGroup) rolling() map[string]any {
	rolling, _ := g.spec()["rolling"].(map[string]any)
	return rolling
}

// wholeNumber reads a number of an object. The servers can send 3 as 3.0.
func wholeNumber(v any) int64 {
	n, _ := v.(json.Number)
	f, _ := n.Float64()
	return int64(f)
}

func (g nodeGroup) name() string {
	name, _ := g["Name"].(string)
	return name
}

const (
	// joinDeadline is how long the operator gives a machine to join when its group has no
	// join.deadline. After that it deletes the machine.
	joinDeadline = 15 * time.Minute
	// joinSlack is for the time that the operator and the provider need before the deadline begins,
	// and for clocks that differ. The operator adds the same to the life of a join token.
	joinSlack = 5 * time.Minute
)

// joinDeadline reads join.deadline as the operator does it: a value that is no time counts as none.
func (g nodeGroup) joinDeadline() time.Duration {
	join, _ := g.spec()["join"].(map[string]any)
	text, _ := join["deadline"].(string)
	d, err := time.ParseDuration(text)
	if days, ok := strings.CutSuffix(text, "d"); ok {
		var n int64
		n, err = strconv.ParseInt(days, 10, 32)
		d = time.Duration(n) * 24 * time.Hour
	}
	if err != nil || d <= 0 {
		return joinDeadline
	}
	return d
}

func (g nodeGroup) generation() int64 { return wholeNumber(g.rolling()["generation"]) }

func (g nodeGroup) raise(to int64) {
	rolling := g.rolling()
	if rolling == nil {
		rolling = map[string]any{}
		g.spec()["rolling"] = rolling
	}
	rolling["generation"] = to
}

// enforces says that the operator changes the machines of the group. Otherwise it only reports.
func (g nodeGroup) enforces() bool {
	enforce, ok := g.spec()["enforce"].(bool)
	return enforce || !ok
}

// replacesNothing is the setting with which a node group replaces no machine, "" without one.
func (g nodeGroup) replacesNothing() string {
	if !g.enforces() {
		return "enforce = false"
	}
	if g.rolling()["mode"] == "paused" {
		return `rolling.mode = "paused"`
	}
	return ""
}

// replaceMachines raises the generation of the node groups that have machines from before the
// step, once in each step. A failure is a warning: nothing is lost, and the next step waits.
func (r *Runner) replaceMachines(ctx context.Context, all []*target) error {
	if !r.ReplaceMachines || r.Selection != nil {
		return nil
	}
	behind := map[string]bool{}
	var protected []string
	if r.caMachines != nil {
		// A new generation replaces every machine of a group. That is too much for one that is
		// down, as it counts only until the servers forget it, and for one that is not replaced then.
		for _, f := range r.caMachines.open(kindScaled) {
			switch {
			case f.Protected:
				protected = append(protected, f.Name)
			case !f.Down:
				behind[f.ID] = true
			}
		}
	}
	if len(protected) > 0 {
		r.printf("    [WARN] --replace-machines: nobody replaces a protected machine (norca.scale.protect): %s\n", someNames(protected, machinesNamed))
	}
	if len(behind) == 0 {
		r.printf("    --replace-machines: no machine of node scaling has to be replaced now\n")
		return nil
	}
	token, err := r.sealToken()
	if err != nil {
		return err
	}
	q := r.machineQuery(ctx, all, token)
	groups, err := r.groupsOf(q, behind)
	if err != nil {
		r.printf("    [WARN] --replace-machines: %v\n", err)
		return nil
	}
	owners, ownersErr := objectOwners(q, nodeGroupKind)
	if ownersErr != nil {
		r.printf("    [WARN] --replace-machines: nobody can tell which releases own the node groups: %v\n", ownersErr)
	}
	for _, name := range groups {
		if err := r.replaceGroup(q, name, owners[name]); err != nil {
			if errors.Is(err, errRegionNotSaved) {
				return err
			}
			r.printf("    [WARN] --replace-machines: the node group %s: %v\n", name, err)
		}
	}
	return nil
}

// groupsOf are the node groups of some machines. The node list does not have them, but the servers
// can filter by them.
func (r *Runner) groupsOf(q *machineQuery, machines map[string]bool) ([]string, error) {
	list, err := q.groups()
	if err != nil {
		return nil, err
	}
	var res []string
	left := len(machines)
	for _, g := range list {
		nodes, err := q.nodes(inGroup(g.name()))
		if err != nil {
			return nil, err
		}
		n := 0
		for i := range nodes {
			if machines[nodes[i].ID] {
				n++
			}
		}
		if n > 0 {
			res = append(res, g.name())
			left -= n
		}
	}
	if left > 0 {
		r.printf("    [WARN] --replace-machines: %d machines have no node group any more, so nothing replaces them\n", left)
	}
	slices.Sort(res)
	return res, nil
}

// objectOwners are the releases that own the objects of a kind, by the name of the object. When
// the kind has namespaces, that of the object comes before its name: team-a/web.
func objectOwners(q *machineQuery, kind string) (map[string]string, error) {
	var releases []struct {
		Namespace, Name string
		Spec            struct {
			Owner *struct{ Kind, Namespace, Name string }
		}
		Status struct {
			Resources []struct{ Type, Namespace, Name string }
		}
	}
	if _, err := q.get("the releases", "/v1/releases?"+url.Values{"namespace": {"*"}}.Encode(), &releases); err != nil {
		return nil, err
	}
	res := map[string]string{}
	for _, rel := range releases {
		owner := "the release " + rel.Namespace + "/" + rel.Name
		if o := rel.Spec.Owner; o != nil {
			owner += fmt.Sprintf(" of the %s %s/%s", o.Kind, o.Namespace, o.Name)
		}
		for _, ref := range rel.Status.Resources {
			if name, ok := strings.CutPrefix(ref.Name, kind+"/"); ok && ref.Type == "object" {
				if kind == bindingKind {
					name = cmp.Or(ref.Namespace, "default") + "/" + name
				}
				res[name] = owner
			}
		}
	}
	return res, nil
}

// groupTries is how often a run begins again when somebody else changes the node group.
const groupTries = 3

func (r *Runner) replaceGroup(q *machineQuery, name, owner string) error {
	path, step := "/v1/object/"+nodeGroupKind+"/"+url.PathEscape(name), r.rotation.Step
	for try := 1; ; try++ {
		var g nodeGroup
		found, err := q.get("the node group", path, &g)
		if err == nil && (!found || g.spec() == nil) {
			err = errors.New("the servers do not have it any more")
		}
		if err != nil {
			return err
		}
		note, noted := r.caProgress.Replaced[name]
		if !noted || note.Step != step {
			note = caReplaced{Step: step, Generation: g.generation() + 1}
			if r.caProgress.Replaced == nil {
				r.caProgress.Replaced = map[string]caReplaced{}
			}
			r.caProgress.Replaced[name] = note
			// Before the change. A run that stops after it raises the group only up to this.
			if err := r.caRotationFiles().writeRegion(r.plan.Metadata.Region, r.caProgress); err != nil {
				return errors.Join(errRegionNotSaved, err)
			}
		}
		if g.generation() >= note.Generation {
			r.printf("    The node group %s replaces its machines already%s\n", name, stopsAt(g))
			return nil
		}
		g.raise(note.Generation)
		body, err := json.Marshal(g)
		if err != nil {
			return err
		}
		index := wholeNumber(g["ModifyIndex"])
		status, out, err := q.clis[0].api(writes, http.MethodPut, path+"?cas="+strconv.FormatInt(index, 10), body)
		switch {
		case err == nil && status == http.StatusConflict && try < groupTries:
			continue
		case err != nil || status != http.StatusOK:
			return apiError("the change", status, out, err)
		}
		r.printf("    [OK] The node group %s replaces all its machines from before the step %q (generation %d). Their tasks move%s\n",
			name, step, note.Generation, stopsAt(g))
		if owner != "" {
			r.printf("    [WARN] The node group %s belongs to %s, whose next run sets the old generation again. "+
				"Machines that are not replaced by then stay. Raise rolling.generation there too\n", name, owner)
		}
		return nil
	}
}

func stopsAt(g nodeGroup) string {
	if why := g.replacesNothing(); why != "" {
		return ". But it has " + why + ", so it replaces nothing before you change that"
	}
	return ""
}

var errRegionNotSaved = errors.New("no node group was changed")
