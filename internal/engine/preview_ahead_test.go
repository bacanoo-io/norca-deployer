// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/platform/libvirt"
)

// Nodes that answer at first and stop at a question of the checks, which go through
// the nodes one after the other, cost their wait together, whichever question it is.
func TestPreviewNodes_HangInChecks(t *testing.T) {
	const limit = 500 * time.Millisecond
	plan := strings.NewReplacer("migration: {enabled: true}", "migration: {enabled: true, interface: eth0}",
		"libvirt:\n", "network: {interface_prefix: eth}\nlibvirt:\n", ", cluster_address: 10.1.0.4", "").Replace(readOnlyPlan) +
		"    - {host: 10.0.0.5, hostname: vm-02}\n    - {host: 10.0.0.6, hostname: vm-03}\n"
	for name, tt := range map[string]struct {
		what  string // in the question at which the nodes stop
		noKey bool
	}{
		"the CA of the cluster":     {"/ca.pem", false},
		"a certificate":             {"/client.pem", true},
		"the key of a certificate":  {"/client-key.pem", true},
		"the record of libvirt":     {libvirt.RecordPath, false},
		"the CA of libvirt":         {libvirtHostCAPath, false},
		"the addresses of the node": {linuxCards, false},
		"the migration interface":   {"ip -4 -o addr show dev ", false},
	} {
		t.Run(name, func(t *testing.T) {
			c := newReadCluster(t, plan)
			for host, h := range c.hosts {
				agreeHost(h)
				answerFirst(h, func(cmd string) (string, error, bool) {
					return "2: eth0    inet " + host + "/24 brd 10.0.0.255 scope global eth0\\\n", nil, strings.HasPrefix(cmd, "ip -4 -o addr show")
				})
			}
			c.apply(t)
			if tt.noKey {
				_, key, _ := caPaths(c.plan)
				if err := os.Remove(key); err != nil {
					t.Fatal(err)
				}
			}
			setReadLimit(t, limit)
			end := make(chan struct{})
			defer close(end)
			var mu sync.Mutex
			hung := map[string]time.Time{}
			for host, h := range c.hosts {
				if host == "10.0.0.1" {
					continue
				}
				var asked, stopped atomic.Bool
				h.before = func(what string) {
					if strings.Contains(what, "norca yes") { // the first question to all
						asked.Store(true)
						return
					}
					if !asked.Load() || !stopped.Load() && (!strings.Contains(what, tt.what) || tt.what == linuxCards && what != linuxCards) {
						return
					}
					stopped.Store(true)
					mu.Lock()
					if hung[host].IsZero() {
						hung[host] = time.Now()
					}
					mu.Unlock()
					<-end
				}
			}
			nodes, err := c.previewWith(t, c.runner())
			if err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			defer mu.Unlock()
			times := slices.SortedFunc(maps.Values(hung), time.Time.Compare)
			if len(times) != 3 || times[2].Sub(times[0]) >= limit {
				t.Errorf("the nodes are asked one after the other: %v", times)
			}
			for _, n := range nodes {
				if ok := n.Host == "10.0.0.1"; !ok && !strings.HasSuffix(n.Error, ": the node gave no answer within 500ms") {
					t.Errorf("%s: %q", n.Host, n.Error)
				}
			}
		})
	}
}
