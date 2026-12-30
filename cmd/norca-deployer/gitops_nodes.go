// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
	"github.com/bacanoo-io/norca-deployer/internal/engine"
	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// nodeCheck is the check of the nodes of gitops daemon for a plan with
// node_drift_interval: what the command plan finds on the installed nodes. It is nil
// without the setting. The daemon does not start when a key that the check needs is
// missing: who turns the check on hears of it at once, and not after hours in a log. The
// warnings are about SSH logins, such as one that cannot work now and can later: the daemon
// starts with it, as the bindings do not need it.
func nodeCheck(plan *config.DeploymentPlan) (check func(context.Context) (gitops.NodeCheckResult, error), warnings []string, err error) {
	if plan.NodeDriftInterval() == 0 {
		return nil, nil, nil
	}
	vault, err := vaultIfAvailable()
	if err != nil {
		return nil, nil, err
	}
	checker := engine.NewNodeChecker(plan, vault)
	warnings, err = checker.Ready()
	if err != nil {
		return nil, nil, fmt.Errorf("gitops: node_drift_interval: the daemon cannot compare the nodes with the plan: %w", err)
	}
	return func(ctx context.Context) (gitops.NodeCheckResult, error) {
		var changed string
		for range 2 {
			if err := planUnchanged(plan); err != nil {
				return gitops.NodeCheckResult{}, err
			}
			found, err := checker.Check(ctx)
			if err == nil {
				err = planUnchanged(plan) // a check can take hours
			}
			if err != nil {
				return gitops.NodeCheckResult{}, err
			}
			if len(found.ChangedFiles) == 0 {
				res := nodeCheckResult(&found)
				if changed != "" {
					res.Notes = slices.Insert(res.Notes, 0, "the nodes were compared twice, as files that the plan names changed the first time: "+changed)
				}
				return res, nil
			}
			changed = strings.Join(found.ChangedFiles, ", ")
		}
		return gitops.NodeCheckResult{Void: "files that the plan names changed while they were compared, and again the second time: " + changed}, nil
	}, warnings, nil
}

// planUnchanged is an error when the files of the plan are not those that the daemon
// loaded: after an apply of a new plan each healthy node would differ from the old one.
func planUnchanged(plan *config.DeploymentPlan) error {
	changed, err := plan.SourceChanged()
	if err == nil && changed {
		err = errors.New("the plan changed since the daemon started; restart the daemon")
	}
	return err
}

// nodeCheckResult is what the daemon tells of a check. The warnings of the plan stay out:
// the command plan prints them, and they would be in the log at each check.
func nodeCheckResult(found *engine.NodeCheck) gitops.NodeCheckResult {
	res := gitops.NodeCheckResult{Certificates: found.Certificates}
	for i := range found.Nodes {
		res.Nodes = append(res.Nodes, checkedNode(&found.Nodes[i]))
	}
	if found.Stopped {
		res.Notes = append(res.Notes, "the check took too long and was stopped, so the nodes that were left are not compared")
	}
	if found.Rotation != "" {
		res.Notes = append(res.Notes, found.Rotation)
	}
	for _, f := range found.CertificateFaults {
		res.Notes = append(res.Notes, "a certificate on this machine has no metric: "+f)
	}
	for _, r := range found.Notes.Refusals {
		res.Notes = append(res.Notes, "an apply would stop: "+r.Reason)
	}
	for _, k := range found.Notes.NewHostKeys {
		res.Notes = append(res.Notes, "the host key of "+k.Host+" is new and was not recorded: "+k.Fingerprint)
	}
	return res
}

// checkedNode is a node with the class that the command plan gives it.
func checkedNode(n *engine.NodePlan) gitops.CheckedNode {
	res := gitops.CheckedNode{Name: n.Key, CertEnd: n.CertEnd}
	switch classOf(n) {
	case nodeUnchanged:
	case nodeToChange:
		res.Changes, res.Digest = nodeDifferences(n)
		res.RestartOpen = len(res.Changes) == 1 && n.Restart && n.Reason == engine.RestartLeftOpen
	case nodeNotReached:
		res.NotReached, res.Unknown = true, strings.TrimPrefix(n.Error, "not reached: ")
	case nodeNotCompared:
		res.Unknown = strings.TrimPrefix(n.Error, "not compared: ")
		if n.Error == "" {
			res.Unknown = strings.Join(uncompared(n), ", ")
		}
	}
	return res
}

func uncompared(n *engine.NodePlan) []string {
	var res []string
	for i := range n.Changes {
		if c := &n.Changes[i]; !c.EveryTime && c.Kind == string(connector.ChangeUnknown) {
			res = append(res, c.What)
		}
	}
	return res
}

// daysLeftRe finds the days that a certificate has left, in the reason for a new one.
var daysLeftRe = regexp.MustCompile(`\bin -?[0-9]+ days?\b`)

// nodeDifferences are the differences of a node in words, and a digest that is another one
// when they are others, also when only the lines of a file differ in another way. The number
// of days that goes down by itself is not in it: it would be news each day. Neither is what
// was not compared.
func nodeDifferences(n *engine.NodePlan) (words []string, digest string) {
	sum := sha256.New()
	enc := json.NewEncoder(sum)
	for i := range n.Changes {
		c := n.Changes[i]
		if c.EveryTime || c.Kind == string(connector.ChangeUnknown) {
			continue
		}
		words = append(words, changeWords(&c))
		c.Detail = daysLeftRe.ReplaceAllString(c.Detail, "")
		_ = enc.Encode(c) // strings, numbers and bools: it cannot fail, and neither does a digest
	}
	if n.Restart {
		text := "the agent restarts: " + n.Reason
		if n.Starts {
			text = n.Reason // the agent does not run
		}
		words = append(words, text)
		_ = enc.Encode(text)
	}
	return words, hex.EncodeToString(sum.Sum(nil))
}

func changeWords(c *engine.PlanChange) string {
	text := c.What
	if c.Kind != string(connector.ChangeRun) {
		text = c.Kind + " " + text
	}
	if c.Detail != "" {
		text += " (" + c.Detail + ")"
	}
	if c.DependsOn != "" {
		text += ", which depends on: " + c.DependsOn
	}
	return text
}
