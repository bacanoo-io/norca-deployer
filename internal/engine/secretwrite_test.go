// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/connector"
)

// commandError is the error of a connector for a command that failed. It has the output.
func commandError(out string) error {
	return fmt.Errorf("remote command failed: Process exited with status 1 (output: %s)", out)
}

// answerOf is the output of operator api for an answer of the servers. full is the length that the
// servers named.
func answerOf(status, body string, full int) string {
	return fmt.Sprintf("> PUT http://127.0.0.1:4646/v1\n* Sending request and receiving response...\n< HTTP/1.1 %s\n< Content-Length: %d\n%s", status, full, body)
}

// A write of a secret can end in many ways, and its error never has a part of the secret.
func TestWriteSecret_NoPartOfASecret(t *testing.T) {
	const key = "-----BEGIN PRIVATE KEY-----\nMC4CAQAwBQYDK2VwBCIEIFq0aA1bB2cC3dD4eE5fF6gG7hH8iI9jJ0kK1lL2mM3n\n-----END PRIVATE KEY-----\n"
	inJSON, err := json.Marshal(map[string]any{"Path": "p", "Items": map[string]string{"key": key}})
	if err != nil {
		t.Fatal(err)
	}
	text := "the value " + key + " is not allowed"
	answers := map[string]string{}
	for _, status := range []string{"200 OK", "400 Bad Request", "409 Conflict", "500 Internal Server Error"} {
		for kind, body := range map[string]string{"JSON": string(inJSON), "text": text} {
			answers[status+" whole "+kind] = answerOf(status, body, len(body))
			// Cut at each place from the start of the key.
			for i := strings.Index(body, "-----"); i < len(body); i += 7 {
				answers[fmt.Sprintf("%s %s cut at %d", status, kind, i)] = answerOf(status, body[:i], len(body))
			}
			answers[status+" no length "+kind] = "< HTTP/1.1 " + status + "\n" + body[:len(body)/2]
		}
	}
	answers["no status"] = string(inJSON)
	answers["the answer before the status"] = string(inJSON)[:70] + "\n" + "< HTTP/1.1 500 Internal Server Error\n< Content-Length: 4000"
	answers["a request that failed"] = "Error performing request: Put \"http://127.0.0.1:4646/v1/var/p?x=MC4CAQAwBQYDK2Vw\": EOF"
	for name, out := range answers {
		for _, failed := range []bool{true, false} {
			conn := connector.NewFakeConnector()
			conn.Handler = func(cmd string) (string, error, bool) {
				if !strings.Contains(cmd, "'operator' 'api'") {
					return "", nil, true
				}
				if failed {
					return out, commandError(out), true
				}
				return out, nil, true
			}
			r, first, _ := bootstrapRunner(t, bootstrapPlan)
			first.conn = conn
			status, answer, err := first.cli(r, "token-of-the-run").writeSecret(secretWrite{label: "variable ns/p", path: "/v1/var/p", body: inJSON,
				secrets: []string{key}, look: lookAtVariable("ns", "p")})
			if err == nil && status != 200 {
				err, answer = fmt.Errorf("variable ns/p: %s", answer), ""
			}
			if !failed && strings.HasPrefix(name, "200") {
				if err != nil || answer == "" {
					t.Errorf("%s: %q, %v", name, answer, err)
				}
				continue
			}
			if err == nil || answer != "" {
				t.Fatalf("%s: no error, or an answer beside it: %q", name, answer)
			}
			for e := err; e != nil; e = errors.Unwrap(e) {
				for i := 0; i+6 <= len(key); i++ {
					if strings.Contains(strings.ReplaceAll(e.Error(), "----", ""), strings.ReplaceAll(key, "\n", " ")[i:i+6]) {
						t.Fatalf("%s: a part of the key is in %q", name, e)
					}
				}
			}
			if !strings.HasPrefix(err.Error(), "variable ns/p: ") || !strings.Contains(err.Error(), "`norca var get -namespace=ns -out=none p`") {
				t.Errorf("%s: %v", name, err)
			}
			if status := name[:3]; status[0] >= '2' && status[0] <= '5' && !strings.Contains(err.Error(), "HTTP "+status) {
				t.Errorf("%s: no status in %v", name, err)
			}
		}
	}
}

// A text of the servers that surely has no value is shown, and so is the reason why there is no
// answer.
func TestWriteSecret_ShowsWhatIsSafe(t *testing.T) {
	const denied = "Permission denied"
	encoded := "bad value " + base64.StdEncoding.EncodeToString([]byte("a-long-secret"))
	for name, tt := range map[string]struct {
		out  string
		err  error
		want string
	}{
		"a whole text":   {answerOf("403 Forbidden", denied, len(denied)), commandError("x"), "HTTP 403: Permission denied. `look` says"},
		"with CRLF":      {answerOf("403 Forbidden", denied+"\r\n", len(denied)), commandError("x"), "HTTP 403: Permission denied"},
		"a short secret": {answerOf("403 Forbidden", "not xy", 6), commandError("x"), "HTTP 403 (the text is not shown"},
		"a few letters":  {answerOf("500 Internal Server Error", "bad value a-lon", 40), commandError("x"), "HTTP 500 (the text is not shown"},
		"in base64":      {answerOf("500 Internal Server Error", encoded, len(encoded)), commandError("x"), "HTTP 500 (the text is not shown"},
		"no text":        {answerOf("403 Forbidden", "", 0), commandError("x"), "HTTP 403 (the text is not shown"},
		"refused": {"> PUT x\nError performing request: Put \"http://127.0.0.1:4646/v1/var/p\": connect: connection refused", commandError("x"),
			"connect: connection refused"},
		"no output": {"", errors.New("ssh: connection lost"), "variable p: ssh: connection lost"},
	} {
		conn := connector.NewFakeConnector()
		conn.Handler = func(cmd string) (string, error, bool) {
			if strings.Contains(cmd, "'operator' 'api'") {
				return tt.out, tt.err, true
			}
			return "", nil, true
		}
		r, first, _ := bootstrapRunner(t, bootstrapPlan)
		first.conn = conn
		_, text, err := first.cli(r, "").writeSecret(secretWrite{label: "variable p", path: "/v1/var/p", body: []byte("{}"), secrets: []string{"xy", "a-long-secret"}, look: "look"})
		if err != nil {
			text = err.Error()
		}
		if !strings.Contains(text, tt.want) {
			t.Errorf("%s: %s, want %q", name, text, tt.want)
		}
	}
}

// An interrupt is still an interrupt, and it does not bring the output.
func TestWriteSecret_Interrupt(t *testing.T) {
	const out = "< HTTP/1.1 200 OK\nthe-secret"
	aborted := fmt.Errorf("remote command failed: %w (output: %s)", context.Canceled, out)
	conn := connector.NewFakeConnector()
	conn.Handler = func(string) (string, error, bool) { return out, aborted, true }
	r, first, _ := bootstrapRunner(t, bootstrapPlan)
	first.conn = conn
	_, _, err := first.cli(r, "").writeSecret(secretWrite{label: "p", body: []byte("{}"), secrets: []string{"the-secret"}})
	_, _, stack := remoteAPI{cli: first.cli(r, "")}.API(t.Context(), "PUT", "/v1/rigger/stack/apply", []byte("{}"))
	for _, err := range []error{err, stack, withoutToken(out, "the-secret", aborted)} {
		if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "the-secret") {
			t.Errorf("got %v", err)
		}
	}
}

// Every write of the apply that has secrets, with an answer that broke off.
func TestApplyWrites_CutAnswers(t *testing.T) {
	const secret = "s3cr3t-0f-th3-us3r"
	cut := func(r *Runner, first *target) {
		conn := connector.NewFakeConnector()
		conn.Handler = func(cmd string) (string, error, bool) {
			body := string(conn.Files[callFile(cmd, "body")])
			if body == "" {
				return "", nil, true
			}
			out := "< HTTP/1.1 200 OK\n" + body[:len(body)-len(body)/8]
			return out, commandError(out), true
		}
		first.conn = conn
	}
	t.Run("the bootstrap Variable", func(t *testing.T) {
		r, first, _ := bootstrapRunner(t, nodeScalingPlan)
		if err := r.initPKI(); err != nil {
			t.Fatal(err)
		}
		files, err := IssueNodeCA(r.plan, NodeCAOptions{})
		if err != nil {
			t.Fatal(err)
		}
		key, err := os.ReadFile(files[1])
		if err != nil {
			t.Fatal(err)
		}
		cut(r, first)
		err = r.publishNodeScaling(first, "token")
		if err == nil || hasSecret(err.Error(), []string{string(key)}) || strings.Contains(err.Error(), "PRIVATE KEY") {
			t.Errorf("got %v", err)
		}
	})
	t.Run("a secret and a Variable of the plan", func(t *testing.T) {
		for _, kind := range []string{"secret", "variable"} {
			r, first, _ := bootstrapRunner(t, bootstrapPlan)
			b := &r.plan.Secrets.Bootstrap[0]
			b.Type, b.Items = kind, map[string]string{"password": secret}
			cut(r, first)
			err := r.bootstrapSecrets(first, "token")
			if err == nil || hasSecret(err.Error(), []string{secret}) || !strings.Contains(err.Error(), "HTTP 200") {
				t.Errorf("%s: got %v", kind, err)
			}
			if want := map[string]string{"secret": "`norca secret info -namespace=default nats/users/app`", "variable": "`norca var get -namespace=default -out=none nats/users/app`"}[kind]; err != nil && !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v does not say %s", kind, err, want)
			}
		}
	})
	t.Run("a stack", func(t *testing.T) {
		r, first, _ := bootstrapRunner(t, bootstrapPlan)
		cut(r, first)
		_, out, err := remoteAPI{cli: first.cli(r, "token")}.API(t.Context(), "PUT", "/v1/rigger/stack/apply", []byte(`{"Values":{"password":"`+secret+`"},"x":"more text than the end that is cut"}`))
		if err == nil || strings.Contains(err.Error()+out, secret[:6]) {
			t.Errorf("got %q, %v", out, err)
		}
	})
}

// The commands for the management token.
func TestACLCommands_NoToken(t *testing.T) {
	old := healthPollInterval
	healthPollInterval = time.Millisecond
	t.Cleanup(func() { healthPollInterval = old })
	const token = "8f2c1a6e-5d4b-4c3a-9e1f-0a7b6c5d4e3f"
	whole := `{"AccessorID": "a", "SecretID": "` + token + `"`
	for name, tt := range map[string]struct {
		out  string
		err  bool
		show string
	}{
		"cut, with an error":  {whole[:len(whole)-9], true, ""},
		"cut, no error":       {whole[:len(whole)-9], false, ""},
		"another output":      {"Secret ID = " + token[:30], true, ""},
		"an error with a cut": {"Error bootstrapping: bad token " + token[:20], true, ""},
		"no leader":           {"Error bootstrapping: Unexpected response code: 500 (No cluster leader)", true, "No cluster leader"},
	} {
		r, first, _ := bootstrapRunner(t, bootstrapPlan)
		r.plan.Upgrade.HealthTimeout = 0
		conn := connector.NewFakeConnector()
		conn.Handler = func(cmd string) (string, error, bool) {
			if !strings.Contains(cmd, "'acl'") {
				return "", nil, true
			}
			if tt.err {
				return tt.out, commandError(tt.out), true
			}
			return tt.out, nil, true
		}
		first.conn = conn
		_, err := r.bootstrapACL(first, token)
		errs := []error{err}
		if tt.err {
			_, err = r.tokenAccepted(first, token)
			errs = append(errs, err)
		}
		for _, err := range errs {
			if err == nil || strings.Contains(err.Error(), token[:6]) || !strings.Contains(err.Error(), tt.show) {
				t.Errorf("%s: got %v", name, err)
			}
		}
	}
}

// Every call has the token in the headers that -verbose prints. An output that ends in the middle of
// it has only a part.
func TestCLI_CutTokenHeader(t *testing.T) {
	const token = "8f2c1a6e-5d4b-4c3a-9e1f-0a7b6c5d4e3f"
	cut := "> GET /v1/nodes\n> X-Nomad-Token: " + token[:20]
	conn := connector.NewFakeConnector()
	conn.Handler = func(string) (string, error, bool) { return cut, commandError(cut), true }
	r, first, _ := bootstrapRunner(t, bootstrapPlan)
	first.conn = conn
	_, out, err := first.cli(r, token).api(reads, "GET", "/v1/nodes", nil)
	if err == nil || strings.Contains(out+err.Error(), token[:6]) || !strings.Contains(err.Error(), "X-Nomad-Token: <redacted>)") {
		t.Errorf("got %q, %v", out, err)
	}
}
