// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/bacanoo-io/norca-deployer/internal/state"
	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// answering is a user who says yes or no. asked is all that the command showed.
func answering(yes bool) (ask AskUser, asked *string) {
	asked = new(string)
	return func(found []string, question string) bool {
		*asked += strings.Join(append(found, question), "\n")
		return yes
	}, asked
}

// olderCopy brings the region to a step, and takes the directory back to an earlier one.
func (c *caCluster) olderCopy(of, now caStep) {
	c.t.Helper()
	c.to(of)
	dir := c.t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(c.plan.BaseDir())); err != nil {
		c.t.Fatal(err)
	}
	for range 3 {
		if c.step() == now {
			break
		}
		c.applied()
	}
	c.want(now)
	plan := *c.plan
	c.plan = loadPlanFile(c.t, filepath.Join(dir, "plan.yaml"))
	c.plan.Release, c.plan.Upgrade = plan.Release, plan.Upgrade
}

func (c *caCluster) certs() map[string]string {
	c.t.Helper()
	return onlyBelow(dirTree(c.t, c.plan.BaseDir()), filepath.Join(c.plan.BaseDir(), "certs"))
}

// unlist takes a node from the list of installed nodes, as in an older copy.
func (c *caCluster) unlist(name string) {
	c.t.Helper()
	store := state.New(c.plan, nil)
	list, err := store.LoadInstalled("eu")
	if err != nil {
		c.t.Fatal(err)
	}
	delete(list.Nodes, name)
	if err := store.SaveInstalled(list); err != nil {
		c.t.Fatal(err)
	}
}

func (c *caCluster) allDown(hosts ...string) {
	clear(c.down)
	for _, host := range hosts {
		c.down[host] = true
	}
}

// What a cancel does depends on what the nodes have. It asks only when it cannot know.
func TestCancelCARotation(t *testing.T) {
	servers := []string{"10.0.0.1", "10.0.0.2", "10.0.0.3"}
	all := append([]string{"10.0.0.11", "10.0.0.12"}, servers...)
	for _, tt := range []struct {
		name  string
		setup func(t *testing.T, c *caCluster)
		asks  []string // what it says when it asks, none: it does not
		err   []string
		step  caStep // after a yes
		warns string // what it says without a question
	}{
		{"no apply began it", func(_ *testing.T, c *caCluster) { c.to(caPrepared) }, nil, nil, "", ""},
		{"the nodes trust it", func(_ *testing.T, c *caCluster) { c.to(caTrust) }, nil, nil, caCancel, ""},
		{"an older copy, and the nodes trust it", func(_ *testing.T, c *caCluster) { c.olderCopy(caPrepared, caTrust) }, nil, nil, caCancel, ""},
		{"an older copy, and one agent has a certificate of it", func(_ *testing.T, c *caCluster) {
			c.to(caTrust)
			_, next := c.caPEMs() // it signed itself
			c.hosts["10.0.0.12"].files["/etc/norca.d/tls/client.pem"] = next
		}, nil, []string{"agents use the next CA already: c2", "--step-from-nodes"}, caTrust, ""},
		{"no node answers", func(_ *testing.T, c *caCluster) {
			c.to(caTrust)
			c.allDown(all...)
		}, []string{`no node of the region "eu"`, "s1 (", "no route to host", "Cancel it?"}, nil, caCancel, ""},
		{"no server answers", func(_ *testing.T, c *caCluster) {
			c.to(caTrust)
			c.allDown(servers...)
		}, []string{"These servers did not say", "s1 (", "s2 (", "s3 (", "Cancel it?"}, nil, caCancel, ""},
		{"an older copy, and the one server that is ahead is away", func(_ *testing.T, c *caCluster) {
			c.to(caTrust)
			old, next := c.caPEMs()
			c.hosts["10.0.0.1"].files[nodeCAFile] = slices.Concat(next, old)
			c.allDown("10.0.0.1", "10.0.0.12")
		}, []string{"These servers did not say", "s1 (", "These clients did not say", "c2 (", "Cancel it?"}, nil, caCancel, ""},
		{"a client does not answer", func(_ *testing.T, c *caCluster) {
			c.to(caTrust)
			c.allDown("10.0.0.12")
		}, nil, nil, caCancel, "These clients did not say whether they use the next CA: c2 ("},
		{"a connection that breaks", func(_ *testing.T, c *caCluster) {
			c.to(caTrust)
			h := c.hosts["10.0.0.12"]
			h.remove("/etc/norca.d/tls/client.pem")
			answer := h.answer
			h.answer = func(cmd string) (string, error, bool) {
				if strings.Contains(cmd, "norca yes") {
					return "", errors.New("connection reset"), true
				}
				return answer(cmd)
			}
		}, nil, nil, caCancel, "c2 (the node does not answer: connection reset"},
		{"the nodes have another CA", func(t *testing.T, c *caCluster) {
			c.to(caPrepared)
			other, _ := testCA(t, func(*x509.Certificate) {})
			for _, h := range c.hosts {
				h.files[nodeCAFile] = []byte(other)
			}
		}, []string{`no node of the region "eu"`, "s1 (it has another CA)"}, nil, "", ""},
		{"another region", func(t *testing.T, c *caCluster) {
			c.to(caTrust)
			install(t, c.plan, c.vault, "us", "u1")
		}, []string{"the region us are not in this plan", "Cancel it?"}, nil, caCancel, ""},
		{"a new node of the plan", func(_ *testing.T, c *caCluster) {
			c.to(caTrust)
			c.addNode("10.0.0.13", "c3")
		}, nil, nil, caCancel, ""},
		{"a list that lacks the one node that is ahead", func(t *testing.T, c *caCluster) {
			c.to(caTrust)
			c.unlist("c2")
			old, next := c.caPEMs()
			c.hosts["10.0.0.12"].files[nodeCAFile] = slices.Concat(next, old)
		}, nil, []string{"agents use the next CA already: c2"}, caTrust, ""},
		{"a node that is gone", func(_ *testing.T, c *caCluster) {
			c.to(caTrust)
			c.allDown("10.0.0.12")
			c.plan.Inventory.Decommission = []config.DecommissionNode{{Hostname: "c2", Unreachable: true}}
			c.plan.Inventory.Clients = c.plan.Inventory.Clients[:1]
		}, nil, nil, caCancel, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, yes := range []bool{false, true} {
				if !yes && tt.asks == nil {
					continue
				}
				c := newCACluster(t)
				tt.setup(t, c)
				_, next := c.caPEMs()
				nextKey, before, files := c.nextKey(), c.certs(), c.caFiles()
				answer, asked := answering(yes)
				warned := ""
				r, _ := c.newRun()
				res, err := r.CancelCARotation(t.Context(), func(found []string, question string) bool {
					if question == "" {
						warned = strings.Join(found, "\n")
						if c.step() != caTrust {
							t.Error("it warns after the cancel")
						}
						return true
					}
					return answer(found, question)
				})
				if contains(t, *asked, tt.asks...); (*asked != "") != (tt.asks != nil) {
					t.Errorf("it asked %q", *asked)
				}
				if !yes || tt.err != nil {
					if err == nil || !yes && !errors.Is(err, errNotWanted) {
						t.Fatalf("got %+v, %v", res, err)
					}
					contains(t, err.Error(), append(tt.err, "nothing was changed")...)
					sameTree(t, before, c.certs())
					continue
				}
				if err != nil {
					t.Fatal(err)
				}
				if c.want(tt.step); res.Ended != (tt.step == "") {
					t.Errorf("got %+v", res)
				}
				if (warned != "") != (tt.warns != "") || !strings.Contains(warned, tt.warns) {
					t.Errorf("it warns %q", warned)
				}
				if len(res.Retired) != 2 || readFile(t, res.Retired[0]) != string(next) || strings.TrimSpace(readFile(t, res.Retired[1])) != strings.TrimSpace(nextKey) {
					t.Errorf("the next CA is not in %q", res.Retired)
				}
				if !mapsEqual(files, c.caFiles()) {
					t.Error("a node was changed")
				}
			}
		})
	}
}

// Nobody is asked, and nothing is changed, after an interrupt.
func TestCancelCARotation_Interrupted(t *testing.T) {
	c := newCACluster(t)
	c.to(caTrust)
	before := c.certs()
	ctx, stop := context.WithCancel(t.Context())
	stop()
	for name, do := range map[string]func(*Runner, context.Context, AskUser) (*CARotationReport, error){
		"cancel": (*Runner).CancelCARotation, "step": (*Runner).StepFromNodes,
	} {
		ask, asked := answering(true)
		r, _ := c.newRun()
		if _, err := do(r, ctx, ask); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "nothing was changed") || *asked != "" {
			t.Errorf("%s: %v, asked %q", name, err, *asked)
		}
	}
	sameTree(t, before, c.certs())
}

func TestCARotation_NoneToChange(t *testing.T) {
	c := newCACluster(t)
	for _, tls := range []bool{true, false} {
		c.plan.Security.TLSEnabled = tls
		want := map[bool]error{true: errNoCARotation, false: errNoTLS}[tls]
		r, _ := c.newRun()
		if _, err := r.CancelCARotation(t.Context(), nil); !errors.Is(err, want) {
			t.Errorf("cancel: %v, want %v", err, want)
		}
		if _, err := r.StepFromNodes(t.Context(), nil); !errors.Is(err, want) {
			t.Errorf("the step: %v, want %v", err, want)
		}
	}
}

// The step comes from the nodes only when all servers and most nodes say the same, and it is a
// later one.
func TestStepOfNodes(t *testing.T) {
	rot := newRotationCase(t, nil, false).rot
	for _, tt := range []struct {
		name string
		from caStep
		// nodes: s a server, c a client, + one that only the plan has. Then the level: o the old CA,
		// b both, n the next one signs, d only the next one, f another CA, - no file, ? no answer
		nodes string
		want  caStep
		err   string
	}{
		{"all", caPrepared, "sn sn sn cn", caIssue, ""},
		{"a step ahead", caTrust, "sn cn", caIssue, ""},
		{"the last step", caPrepared, "sd cd", caDrop, ""},
		{"the first step", caPrepared, "sb cb", caTrust, ""},
		{"a client does not answer", caPrepared, "sn cn c?", caIssue, ""},
		{"a client lost its file", caPrepared, "sn cn c-", caIssue, ""},
		{"a new node", caPrepared, "sn +s- +c- +c-", caIssue, ""},
		{"half of the nodes", caPrepared, "sn sn c? c?", "", "only 2 of 4 nodes answered"},
		{"a server does not answer", caPrepared, "sn sn s? cn", "", "every server has to answer, and these did not: n2"},
		{"a server lost its file", caPrepared, "sn s- cn", "", "every server has to answer, and these did not: n1"},
		{"a server that the list does not have", caPrepared, "sn +s? cn", "", "every server has to answer, and these did not: n1"},
		{"clients that the list does not have", caPrepared, "sn +c? +c?", "", "only 1 of 3 nodes answered"},
		{"in the middle of the first step", caPrepared, "so sb co", caTrust, ""},
		{"in the middle of a step", caPrepared, "sn sb cb", caIssue, ""},
		{"in the middle of a step that begins", caTrust, "sb sb sn cb", caIssue, ""},
		{"one client missed the step", caTrust, "sn sn cb", caIssue, ""},
		{"in the middle of the last step", caTrust, "sn sd cn", caDrop, ""},
		{"in the middle, and a server does not answer", caTrust, "sn sb s?", "", "every server has to answer"},
		{"in the middle, and half of the nodes", caTrust, "sn cb c? c?", "", "only 2 of 4 nodes answered"},
		{"in the middle of the step of the state", caIssue, "sn cb", "", "no later step than the state"},
		{"an old node", caPrepared, "sn sn co", "", "not those of two steps that follow each other"},
		{"not neighbours", caPrepared, "sb sd", "", "not those of two steps that follow each other"},
		{"three steps", caPrepared, "sb sn sd", "", "not those of two steps that follow each other"},
		{"another CA beside the old one", caPrepared, "so cf", "", "not those of two steps that follow each other"},
		{"another CA", caPrepared, "sf cf", "", "another CA than the two"},
		{"one with another CA", caPrepared, "sn cf", "", "not those of two steps that follow each other"},
		{"the same step", caTrust, "sb cb", "", "no later step than the state"},
		{"an earlier step", caIssue, "sb cb", "", "no later step than the state"},
		{"nothing began", caPrepared, "so co", "", "no later step than the state"},
		{"no node", caPrepared, "+s-", "", "no installed node"},
	} {
		levels := map[string]caLevel{"o": caHasOld, "b": caHasBoth, "n": caNextSigns, "d": caHasNext, "f": caForeign, "-": caNoFile}
		var nodes []*caNode
		for i, text := range strings.Fields(tt.nodes) {
			kind, listed := strings.CutPrefix(text, "+")
			listed = !listed
			n := &caNode{target: &target{isMaster: kind[0] == 's', caLevel: levels[kind[1:]]}, key: fmt.Sprintf("n%d", i), listed: listed}
			if kind[1] == '?' {
				n.err, n.why = errors.New("away"), "away"
			}
			nodes = append(nodes, n)
		}
		rot.Step = tt.from
		to, found, err := stepOfNodes(rot, nodes)
		if to != tt.want || (err != nil) != (tt.err != "") || err != nil && !strings.Contains(err.Error(), tt.err) {
			t.Errorf("%s: %q, %v", tt.name, to, err)
		}
		if strings.Contains(tt.nodes, "?") && !strings.Contains(strings.Join(found, "\n"), "(away)") {
			t.Errorf("%s: %q does not say who is away", tt.name, found)
		}
	}
}

// The text names every node with its step when nobody can tell the step.
func TestStepOfNodes_NamesAll(t *testing.T) {
	rot := newRotationCase(t, nil, false).rot
	var nodes []*caNode
	for i := range 98 {
		level := caHasOld
		if i%2 == 1 {
			level = caHasNext
		}
		nodes = append(nodes, &caNode{target: &target{caLevel: level}, key: fmt.Sprintf("node-%02d", i), listed: true})
	}
	_, found, err := stepOfNodes(rot, nodes)
	if text := strings.Join(found, "\n"); err == nil || strings.Count(text, "node-") != 98 || !strings.Contains(text, `(step "drop"): node-01`) {
		t.Errorf("%v\n%s", err, text)
	}
}

// The computer broke during an apply, and the backup is from the step before. The step of the nodes
// is the one that has begun, and an apply brings it to the others.
func TestStepFromNodes_MiddleOfAStep(t *testing.T) {
	quickPolls(t)
	for _, tt := range []struct {
		name       string
		backup, at caStep
		stop       func(c *caCluster)
	}{
		{"one server restarted", caTrust, caIssue, func(c *caCluster) { stopsAfter(c, "10.0.0.1") }},
		{"two servers restarted", caTrust, caIssue, func(c *caCluster) { stopsAfter(c, "10.0.0.2") }},
		{"the first step", caPrepared, caTrust, func(c *caCluster) { stopsAfter(c, "10.0.0.2") }},
		{"the last step", caIssue, caDrop, func(c *caCluster) { stopsAfter(c, "10.0.0.2") }},
		{"a client was away", caTrust, caIssue, func(c *caCluster) {
			c.down["10.0.0.12"] = true
			if _, err := c.run(); err == nil {
				t.Error("the apply does not miss the client")
			}
			c.down["10.0.0.12"] = false
		}},
	} {
		c := newCACluster(t)
		c.to(tt.backup)
		_, next := c.caPEMs()
		nextKey := c.nextKey()
		dir := t.TempDir()
		if err := os.CopyFS(dir, os.DirFS(c.plan.BaseDir())); err != nil {
			t.Fatal(err)
		}
		tt.stop(c)
		c.want(tt.at)
		plan := *c.plan
		c.plan = loadPlanFile(t, filepath.Join(dir, "plan.yaml"))
		c.plan.Release, c.plan.Upgrade = plan.Release, plan.Upgrade
		c.want(tt.backup)
		r, _ := c.newRun()
		ask, asked := answering(true)
		if _, err := r.StepFromNodes(t.Context(), ask); err != nil {
			t.Fatalf("%s: %v", tt.name, err)
		}
		contains(t, *asked, fmt.Sprintf("so the step %q has begun, and it is not on all nodes", tt.at))
		c.want(tt.at)
		c.applied()
		c.ends(tt.name, next, nextKey)
	}
}

// stopsAfter is an apply that ends with the restart of a server.
func stopsAfter(c *caCluster, host string) {
	c.t.Helper()
	ctx, cancel := context.WithCancel(c.t.Context())
	defer cancel()
	h := c.hosts[host]
	answer := h.answer
	h.answer = func(cmd string) (string, error, bool) {
		if strings.Contains(cmd, "systemctl restart norca") {
			cancel()
		}
		return answer(cmd)
	}
	if _, err := c.runUntil(ctx); !errors.Is(err, context.Canceled) {
		c.t.Fatal(err)
	}
	h.answer = answer
}

// With a CA of the user the plan names the CA that signs at the step of the nodes. So the command
// works from a backup of each step, and no error sends the user from one CA to the other for ever.
func TestStepFromNodes_CAOfTheUser(t *testing.T) {
	ofNext := &config.PKIConfig{CACertPath: "pki/next.pem", CAKeyPath: "pki/next-key.pem"}
	for _, backup := range []caStep{caPrepared, caTrust, caIssue} {
		for _, at := range []caStep{caTrust, caIssue, caDrop} {
			if backup == at || backup == caIssue && at == caTrust {
				continue
			}
			c := caClusterOf(t, loadPlan(t, caPlanEU))
			o, _ := c.ownCA()
			ofOld := c.plan.Security.PKI
			c.applied()
			us := c.beside(strings.Replace(caPlanUS, "tls_enabled: true",
				fmt.Sprintf("tls_enabled: true, pki: {ca_cert_path: %s, ca_key_path: %s}", ownCACert, ownCAKey), 1))
			c.rotate(o)
			var dir string
			for {
				if c.step() == backup && dir == "" {
					dir = t.TempDir()
					if err := os.CopyFS(dir, os.DirFS(c.plan.BaseDir())); err != nil {
						t.Fatal(err)
					}
				}
				if c.step() == at {
					break
				}
				if c.step() == caIssue {
					c.plan.Security.PKI, us.plan.Security.PKI = ofNext, ofNext
				}
				c.applied()
				if c.step() != at {
					us.applied()
				}
			}
			plan := *c.plan
			c.plan = loadPlanFile(t, filepath.Join(dir, "plan.yaml"))
			c.plan.Release, c.plan.Upgrade = plan.Release, plan.Upgrade
			from := func(pki *config.PKIConfig) error {
				c.plan.Security.PKI = pki
				r, _ := c.newRun()
				ask, _ := answering(true)
				_, err := r.StepFromNodes(t.Context(), ask)
				return err
			}
			what := fmt.Sprintf("backup %s, nodes %s", backup, at)
			good, bad, hint := ofNext, ofOld, "before the plan names the next one"
			if at == caTrust {
				good, bad, hint = ofOld, ofNext, "too early"
			}
			if at != caIssue { // both CAs go with this step
				err := from(bad)
				if err == nil || !strings.Contains(err.Error(), hint) || !strings.Contains(err.Error(), "set security.pki") &&
					!strings.Contains(err.Error(), "Set security.pki") || strings.Contains(err.Error(), "--step-from-nodes") {
					t.Errorf("%s, the wrong CA in the plan: %v", what, err)
				}
			}
			if backup != caIssue {
				c.plan.Security.PKI = ofNext
				if _, err := c.run(); err == nil || !strings.Contains(err.Error(), "--step-from-nodes") {
					t.Errorf("%s: the apply does not name the command: %v", what, err)
				}
			}
			if err := from(good); err != nil {
				t.Errorf("%s: %v", what, err)
				continue
			}
			if c.want(at); at == caDrop {
				c.applied()
			}
		}
	}
}

// The last step needs the files of the next CA in the plan, if the CA is one of the user.
func TestCARotationFiles_CanJump(t *testing.T) {
	c := newRotationCase(t, nil, true).at(t, caPrepared)
	for _, step := range []caStep{caTrust, caIssue} {
		if err := c.files().canJump(c.rot, step); err != nil {
			t.Errorf("%s: %v", step, err)
		}
	}
	if err := c.files().canJump(c.rot, caDrop); err == nil || !strings.Contains(err.Error(), "security.pki.ca_cert_path") {
		t.Errorf("the plan has the old CA: %v", err)
	}
	c.nameCA(nextCACert, nextCAKey)
	writeFiles(t, c.plan.BaseDir(), map[string]string{nextCACert: string(c.next.CertPEM), nextCAKey: string(c.next.KeyPEM)})
	if err := c.files().canJump(c.rot, caDrop); err != nil {
		t.Error(err)
	}
}

// The command refuses without a change when it cannot go on from the step of the nodes.
func TestStepFromNodes_Refuses(t *testing.T) {
	for _, tt := range []struct {
		name  string
		setup func(c *caCluster)
		want  string
	}{
		{"a server is away", func(c *caCluster) { c.allDown("10.0.0.2") }, "s2 ("},
		{"a server is away that the list does not have", func(c *caCluster) {
			c.allDown("10.0.0.2")
			c.unlist("s2")
		}, "s2 ("},
		{"the key is missing", func(c *caCluster) {
			if err := os.Remove(filepath.Join(c.plan.BaseDir(), "certs", "norca-ca-next-key.pem")); err != nil {
				c.t.Fatal(err)
			}
		}, "the key of the next CA"},
		{"the key is of another CA", func(c *caCluster) {
			_, key := testCA(c.t, func(*x509.Certificate) {})
			writeFiles(c.t, c.plan.BaseDir(), map[string]string{"certs/norca-ca-next-key.pem": key})
		}, "the key of the next CA"},
		{"a list that nobody can read", func(c *caCluster) {
			writeFiles(c.t, c.plan.BaseDir(), map[string]string{".norca-deployer/nodes-us.json": "{"})
		}, "nodes-us.json"},
		{"it was given up", func(c *caCluster) {
			f := newCARotationFiles(c.plan, state.New(c.plan, nil), false)
			rot, err := f.read()
			if err == nil {
				err = f.advance(rot, caCancel)
			}
			if err != nil {
				c.t.Fatal(err)
			}
		}, "restore certs/ from the backup once more"},
	} {
		c := newCACluster(t)
		c.olderCopy(caPrepared, caIssue)
		tt.setup(c)
		before := c.certs()
		ask, asked := answering(true)
		r, _ := c.newRun()
		if _, err := r.StepFromNodes(t.Context(), ask); err == nil || !strings.Contains(err.Error(), tt.want) || *asked != "" {
			t.Errorf("%s: %v, asked %q", tt.name, err, *asked)
		}
		sameTree(t, before, c.certs())
	}
}

// The directory does not say any more how far another region is. That region counts all the same, for
// the next step and for a cancel. No apply runs while the command asks.
func TestStepFromNodes_OtherRegion(t *testing.T) {
	c := newCACluster(t)
	us := c.beside(caPlanUS)
	c.to(caPrepared)
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(c.plan.BaseDir())); err != nil {
		t.Fatal(err)
	}
	c.applied()
	us.applied()
	c.want(caTrust)
	old, _ := c.caPEMs()
	for of, name := range map[*caCluster]string{c: "plan.yaml", us: "other.yaml"} {
		plan := *of.plan
		of.plan = loadPlanFile(t, filepath.Join(dir, name))
		of.plan.Release, of.plan.Upgrade = plan.Release, plan.Upgrade
	}
	f := newCARotationFiles(c.plan, state.New(c.plan, nil), false)
	ask := func(_ []string, question string) bool {
		if _, err := f.lock(); !errors.Is(err, errFileLocked) {
			t.Errorf("another run can change the rotation: %v", err)
		}
		return true
	}
	rot, err := f.read()
	if err != nil {
		t.Fatal(err)
	}
	other := rot.newRegion()
	other.OtherCA = true // from before the region used this CA
	if err := f.writeRegion("us", other); err != nil {
		t.Fatal(err)
	}
	r, _ := c.newRun()
	if _, err := r.StepFromNodes(t.Context(), func(found []string, question string) bool {
		contains(t, question, "No other region is looked at", "Each one has to apply its plan")
		return ask(found, question)
	}); err != nil {
		t.Fatal(err)
	}
	c.applied()
	c.applied()
	c.want(caTrust) // the region us has to apply first
	r, _ = c.newRun()
	if _, err := r.CancelCARotation(t.Context(), ask); err != nil {
		t.Fatal(err)
	}
	c.applied()
	c.want(caCancel) // the nodes of us trust the next CA
	us.applied()
	c.want("")
	c.allHave("eu", old)
	us.allHave("us", old)
}

// The change can stop before each of its writes. The command does it again then, or the step is
// there, and the rotation goes to its end with the right key.
func TestStepFromNodes_StopAtEveryPoint(t *testing.T) {
	for _, now := range []caStep{caTrust, caIssue, caDrop} {
		c := newCACluster(t)
		us := c.beside(caPlanUS) // so that the step drop is not the end
		c.to(caPrepared)
		dir := t.TempDir()
		if err := os.CopyFS(dir, os.DirFS(c.plan.BaseDir())); err != nil {
			t.Fatal(err)
		}
		_, next := c.caPEMs()
		nextKey := c.nextKey()
		for range 3 {
			if c.applied(); c.step() == now {
				break
			}
			us.applied()
		}
		c.want(now)
		plan := *c.plan
		for stop := 0; ; stop++ {
			again := t.TempDir()
			if err := os.CopyFS(again, os.DirFS(dir)); err != nil {
				t.Fatal(err)
			}
			c.plan = loadPlanFile(t, filepath.Join(again, "plan.yaml"))
			c.plan.Release, c.plan.Upgrade = plan.Release, plan.Upgrade
			ask, _ := answering(true)
			r, _ := c.newRun()
			r.caDisk = &stoppingDisk{localCADisk{state.New(c.plan, nil)}, stop}
			_, err := r.StepFromNodes(t.Context(), ask)
			if err != nil && !errors.Is(err, errStopped) {
				t.Fatalf("%s: stop %d: %v", now, stop, err)
			}
			if c.step() != now {
				r, _ = c.newRun()
				if _, err := r.StepFromNodes(t.Context(), ask); err != nil {
					t.Fatalf("%s: stop %d, and again: %v", now, stop, err)
				}
			}
			f := newCARotationFiles(c.plan, state.New(c.plan, nil), false)
			rot, readErr := f.read()
			if readErr != nil || rot.Step != now {
				t.Fatalf("%s: stop %d: %+v, %v", now, stop, rot, readErr)
			}
			if ca, setErr := f.set(rot, true); setErr != nil || now != caTrust && string(ca.Signer.KeyPEM) != nextKey {
				t.Fatalf("%s: stop %d: the key: %v", now, stop, setErr)
			}
			// Nobody knows how far the regions are.
			if waits, waitErr := f.waits(rot); waitErr != nil || len(waits) != 2 || len(waits[0].nodes) != 5 || len(waits[1].nodes) != 2 {
				t.Fatalf("%s: stop %d: it waits for %+v, %v", now, stop, waits, waitErr)
			}
			if err == nil {
				if stop < 4 {
					t.Errorf("%s: only %d changes", now, stop)
				}
				break
			}
		}
		// Both regions go on with the copy.
		us.plan = loadPlanFile(t, filepath.Join(c.plan.BaseDir(), "other.yaml"))
		us.plan.Release, us.plan.Upgrade = plan.Release, plan.Upgrade
		c.applied()
		if len(c.starts) > 0 {
			t.Errorf("%s: %q started, and they had the step", now, c.starts)
		}
		c.want(now) // the other region has to apply first
		for range 4 {
			us.applied()
			c.applied()
		}
		c.want("")
		c.allHave(string(now), next)
		us.allHave(string(now), next)
		c.hasKey(string(now), c.plan, next, nextKey)
	}
}
