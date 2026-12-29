// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/tree"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// deployTree applies the tree the plan's tree line names, as the last
// stage after the rigger section (platform-management-design.md §3): the
// same run as a tree binding's, with the management token of the plan. An
// ACL policy, secret, Variable or stack the plan has too is an error, and
// stage A holds for the whole tree.
func (r *Runner) deployTree(first *target, token string) error {
	ts := r.plan.Tree
	if ts == nil {
		return nil
	}
	if r.plan.Security.ACL != nil && r.plan.Security.ACL.Enabled && token == "" {
		fmt.Println("    [WARN] No management token: the workbook is not applied")
		return nil
	}

	root := ts.Path
	if !filepath.IsAbs(root) {
		root = filepath.Join(r.plan.BaseDir(), root)
	}

	applier := &tree.BindingApplier{PruneJobs: ts.PruneJobs, Plan: r.plan}
	if ts.Config != "" {
		path := ts.Config
		if !filepath.IsAbs(path) {
			path = filepath.Join(r.plan.BaseDir(), path)
		}
		cfg, _, err := tree.LoadConfig(path, root)
		if err != nil {
			return fmt.Errorf("workbook: %w", err)
		}
		applier.Config = cfg
	}

	cli := first.cli(r, token)
	if cli.isWindows() {
		return fmt.Errorf("workbook: a workbook can't be sent through a Windows server; run the first master on Linux or use norca-deployer workbook apply")
	}

	mode := ts.Mode
	if mode == "" {
		mode = config.GitOpsModeApply
	}
	region := ts.Region
	if region == "" {
		region = r.plan.Metadata.Region
	}
	b := &config.GitOpsBinding{Name: "workbook", Region: region, Tree: &config.GitOpsTree{},
		Policy: &config.GitOpsPolicy{Mode: mode, Prune: ts.Prune, PruneData: ts.PruneData}}

	fmt.Printf("    Applying the workbook %s (mode %s)...\n", ts.Path, mode)
	// The layers of the workbook stay in the directory of the plan, opened
	// as an os.Root so that no link leads a read out of it.
	base, dir, bound, err := tree.LocalRootIn(r.plan.BaseDir(), root)
	if err != nil {
		return fmt.Errorf("workbook %s: %w", ts.Path, err)
	}
	applier.LayerBound = bound
	baseRoot, err := os.OpenRoot(base)
	if err != nil {
		return fmt.Errorf("workbook %s: %w", ts.Path, err)
	}
	defer baseRoot.Close()
	// The workbook is the plan's own directory: no isolation check.
	ctx := gitops.WithAdoptFlag(gitops.WithPacker(r.abortCtx(), r.riggerPacker()), ApplyAdoptFlag)
	if r.Adopt {
		// --adopt is this apply's: the plan never carries it.
		ctx = gitops.WithAdopt(ctx)
	}
	res, err := applier.ApplyFS(ctx, b, baseRoot.FS(), dir, "", nil, remoteAPI{cli: cli}, func(e gitops.Event) {
		fmt.Printf("    [%s] %s\n", e.Phase, e.Details)
	}, nil)
	if err != nil {
		return fmt.Errorf("workbook %s: %w", ts.Path, err)
	}
	fmt.Printf("    [OK] %s\n", res)
	return nil
}
