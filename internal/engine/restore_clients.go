// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"net/http"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// resyncByHand is the procedure for a client with auto_resync = false, as Norca names it.
const resyncByHand = "Norca does not resync these clients by itself, as they have auto_resync = false, which is also the default without security.tls_enabled. " +
	"On each of them: save the dynamic node metadata, stop the agent, restart the machine, remove client/ and the allocation directory below the data directory " +
	"but keep client/client-id and client/secret-id, start the agent, and set the metadata again"

// followClients waits until each client has the state of the restored cluster. One that does not
// come is no error: the scheduler puts its tasks on others, and the user is told.
func (s *restoreRun) followClients(ctx context.Context) error {
	r := s.r
	limit := time.Duration(r.plan.Upgrade.HealthTimeout) * time.Second
	open, why := s.clients, map[*target]string{}
	s.byHand, s.open = nil, nil
	// Each client that comes back gives the others the whole time again.
	for deadline := time.Now().Add(limit); len(open) > 0; {
		var wait []*target
		for _, t := range open {
			back, byHand, text := s.clientBack(t)
			switch {
			case back:
				r.printf("    [OK] [%s] has the state of the restored cluster\n", t.node.Host)
				deadline = time.Now().Add(limit)
			case byHand:
				s.byHand = append(s.byHand, config.NodeKey(t.node))
			default:
				wait, why[t] = append(wait, t), text
			}
		}
		if open = wait; len(open) == 0 || time.Now().After(deadline) {
			break
		}
		if err := sleep(ctx, healthPollInterval); err != nil {
			return interrupted(ctx, "all clients were back")
		}
	}
	for _, t := range open {
		s.open = append(s.open, config.NodeKey(t.node))
		r.printf("    [WARN] The client %s is not back: %s\n", config.NodeKey(t.node), why[t])
	}
	if len(s.byHand) > 0 {
		r.printf("    [WARN] These clients are not back: %s. %s\n", strings.Join(s.byHand, ", "), resyncByHand)
	}
	return nil
}

// clientBack asks the first server for a client: whether it is back, or waits for somebody, or why
// not.
func (s *restoreRun) clientBack(t *target) (back, byHand bool, why string) {
	id := t.clientID
	if id == "" { // the agent had none yet when it was asked
		client, _ := agentIDPaths(t.paths)
		text, _, err := readNodeFile(t.conn, client)
		if id = strings.ToLower(strings.TrimSpace(string(text))); err != nil || !agentIDRe.MatchString(id) {
			return false, false, "its agent has no ID yet"
		}
		t.clientID = id
	}
	var node struct {
		Status      string
		ModifyIndex uint64
		Resync      *struct{ Manual bool }
	}
	status, err := s.get("/v1/node/"+id, false, &node)
	switch {
	case status == http.StatusNotFound:
		return false, false, "the servers do not know it"
	case err != nil:
		return false, false, err.Error()
	case node.Resync != nil && node.Resync.Manual:
		return false, true, ""
	case node.Resync != nil:
		return false, false, "it still stops the tasks of before the restore"
	case node.ModifyIndex <= s.st.BackupIndex:
		return false, false, "it has not reached the servers since the restore" // the status is the one of the backup
	case node.Status != "ready":
		return false, false, "its status is " + printable(node.Status, "")
	}
	return true, false, ""
}
