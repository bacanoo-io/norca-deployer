// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"

	"github.com/bacanoo-io/norca-deployer/internal/tree"
)

// newTreeConnectCmd is tree connect: how this process reaches the regions
// (design §11b).
func newTreeConnectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "connect",
		Short: "How this process reaches the regions: placement, proxies, probes",
		Args:  usageArgs(cobra.NoArgs),
	}
	cmd.AddCommand(newTreeConnectTestCmd())
	return cmd
}

// newTreeConnectTestCmd is tree connect test: the read-only probes of each
// region through its placement, remembered in placement.json.
func newTreeConnectTestCmd() *cobra.Command {
	var (
		f       treeFlags
		wait    time.Duration
		noCache bool
	)
	cmd := &cobra.Command{
		Use:   "test",
		Short: "Probe how each region is reached, and remember it",
		Long: `Probe each region of the startup configuration (or --region) through its placement:
the name of the endpoint's certificate (with the fix when it does not fit), the
identity of the endpoint (its region; for placement node, that the local agent is a
client), a blocking query held past the idle_timeout of the proxy (20s when it is
not known; --wait), and the heartbeat of the event stream, which a buffering proxy
swallows. Nothing is written to the cluster. The results go into placement.json in
the cache directory of the user, and workbook status shows them. A probe that failed
makes the command exit with 1.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			if f.format != "text" && f.format != "json" {
				return usageError{fmt.Errorf("--format %q: text or json", f.format)}
			}
			cfg, _, err := tree.LoadConfig(f.config, "")
			if err != nil {
				return err
			}

			regions := []*tree.RegionConfig{}
			switch {
			case f.region != "" || len(cfg.Regions) <= 1:
				r, err := cfg.Region(f.region)
				if err != nil {
					return err
				}
				regions = append(regions, r)
			default:
				for i := range cfg.Regions {
					regions = append(regions, &cfg.Regions[i])
				}
			}

			out := cmd.OutOrStdout()
			var results []*tree.ProbeResult
			failed := false
			for _, region := range regions {
				res, err := f.probe(cmd, cfg, region, wait)
				if err != nil {
					return err
				}
				if !noCache {
					if err := tree.Remember(tree.PlacementCache(), res); err != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s was not written: %v\n", tree.PlacementCache(), err)
					}
				}
				failed = failed || res.Failed()
				results = append(results, res)
				if f.format == "text" {
					tree.RenderProbe(out, res)
				}
			}
			if f.format == "json" {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				if err := enc.Encode(results); err != nil {
					return err
				}
			}
			if failed {
				return silentError{errors.New("a probe failed")}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&f.config, "config", "", "The startup configuration (default: "+tree.ConfigEnv+", then ./"+tree.DefaultConfigFile+" if there)")
	cmd.Flags().StringVar(&f.region, "region", "", "Only this region (default: every region of the startup configuration)")
	f.registerEndpoint(cmd)
	f.registerFormat(cmd)
	cmd.Flags().DurationVar(&wait, "wait", 0, "How long the blocking query is held (default: the proxy's idle_timeout plus 5s, else 20s)")
	cmd.Flags().BoolVar(&noCache, "no-cache", false, "Do not write placement.json")
	return cmd
}

// probe probes one region through its placement.
func (f *treeFlags) probe(cmd *cobra.Command, cfg *tree.Config, region *tree.RegionConfig, wait time.Duration) (*tree.ProbeResult, error) {
	server := firstOf(f.server, region.Address, os.Getenv("NORCA_ADDR"), "http://127.0.0.1:4646")
	s := &treeSetup{cfg: cfg, region: region}

	// The probes take the placement even without a connection layer: a
	// direct path, as the configuration has it.
	place, err := cfg.RegionPlacement(region, server, f.placement, f.proxy, secretResolver())
	if err != nil {
		return nil, usageError{err}
	}
	warnPath(cmd, place.Path)
	s.place = place

	client, err := f.client(s, region.TokenSource())
	if err != nil {
		return nil, err
	}

	var pool *x509.CertPool
	if caFile := firstOf(f.caCert, cfg.Path(region.CACert), os.Getenv("NORCA_CACERT")); caFile != "" {
		data, err := os.ReadFile(caFile) //nolint:gosec // G703: the CA file is named by the operator
		if err != nil {
			return nil, err
		}
		pool = x509.NewCertPool()
		pool.AppendCertsFromPEM(data)
	}

	res := tree.Probe(cmd.Context(), tree.ProbeOptions{
		Region: firstOf(region.Name, offlineRegion), Address: server, Placement: place, Client: client,
		RootCAs: pool, Insecure: f.insecure || region.Insecure, Wait: wait,
	})
	res.ConfigHash = cfg.PlacementHash(region, f.placement, f.proxy)
	return res, nil
}
