// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	stackCheckCall = "POST /v1/rigger/stack/check"
	stackPlanCall  = "PUT /v1/rigger/stack/plan"
	answer500      = "< HTTP/1.1 500 Internal Server Error\n"
)

// planStacks is a runner of c that has the servers plan its stack.
func (c *readCluster) planStacks() *Runner {
	r := c.runner()
	r.PlanStacks = true
	return r
}

// An error of the servers is cut to a length. A secret that lies over the cut must
// not leave its beginning.
func TestPreviewCluster_SecretOverTheCut(t *testing.T) {
	c, f := appliedClusterRead(t, clusterPlan)
	f.answers[stackCheckCall] = stackAnswer("send", "values")
	for _, call := range []string{stackPlanCall, stackCheckCall} {
		for _, inside := range []int{1, 8, 9, 10} {
			f.answers[call] = answer500 + strings.Repeat("x", 4096-inside) + planSecretMark + "-var"
			got := strings.Join(clusterOf(t, c, c.planStacks(), ""), "\n")
			if rest := got[strings.LastIndex(got, "xxx")+3:]; !strings.Contains(got, "HTTP 500") || !strings.HasPrefix(notShown, rest) {
				t.Errorf("%s: with %d characters before the cut the end is %q", call, inside, rest)
			}
		}
		f.answers[call] = stackAnswer("send", "values")
	}
}

// Every value of the stack goes to the servers, so an error can have each of them,
// also one that nobody called a secret. The names stay.
func TestPreviewCluster_StackValuesInErrors(t *testing.T) {
	c, f := appliedClusterRead(t, clusterPlan)
	changePlan(t, c, "  vars: {", "  vars: {dsn: \"app:hunter2xyz@tcp(db)\", size: \"4938172045\", list: \"[\\\"inner-value\\\"]\", kind: \"platform\", ")
	f.answers[stackCheckCall] = stackAnswer("send", "values")
	f.answers[stackPlanCall] = answer500 + `the stack platform: "app:hunter2xyz@tcp(db)" is no URL, 4938172045, inner-value`
	const no = notShown
	sameLines(t, clusterOf(t, c, c.planStacks(), ""), []string{
		"unknown Rigger stack platform: not compared: the Rigger stack platform: plan: HTTP 500: the stack " + no + ": \"" + no + "\" is no URL, " + no + ", " + no,
	})
}

// A server of sources that accepts a connection and says nothing ends only that part
// of the plan, after a limit.
func TestPreviewCluster_SourcesThatHang(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() { _, _ = io.Copy(io.Discard, conn) }()
		}
	}()
	c, _ := appliedClusterRead(t, clusterPlan)
	writeFiles(t, c.plan.BaseDir(), map[string]string{
		"stack/stack.hcl": strings.Replace(testStackHCL, "}\n", "\n  registry \"acme\" {\n    source = \"http://"+ln.Addr().String()+"/acme.git\"\n  }\n}\n", 1) +
			"module \"api\" {\n  source  = \"acme/api\"\n  version = \"~> 1.0\"\n}\n",
	})
	changePlan(t, c, "stack_dir: stack\n  vars: {password: \""+planSecretMark+"-var\"}", "stack: |\n    "+strings.ReplaceAll(strings.TrimSpace(string(readBytes(t, filepath.Join(c.plan.BaseDir(), "stack/stack.hcl")))), "\n", "\n    "))
	old := stackSourcesLimit
	stackSourcesLimit = 200 * time.Millisecond
	defer func() { stackSourcesLimit = old }()
	start := time.Now()
	sameLines(t, clusterOf(t, c, c.runner(), ""), []string{"unknown Rigger stack: not compared: its sources did not answer within 200ms"})
	if d := time.Since(start); d > 20*time.Second {
		t.Errorf("the plan took %s", d)
	}
	if old != 3*time.Minute {
		t.Errorf("the limit is %s", old)
	}
}
