// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// Notification is what the daemon sends when a binding is applied, fails,
// turns Degraded, drifts or is healed (gitops-rigger-design.md 5.8), and when
// the nodes that differ from the plan change: Binding is empty then, and Nodes
// is set. The json format posts it as it is.
type Notification struct {
	Event     string           `json:"event"`
	Binding   string           `json:"binding"`
	Commit    string           `json:"commit,omitempty"`
	Operation string           `json:"operation,omitempty"`
	Summary   string           `json:"summary"`
	Error     string           `json:"error,omitempty"`
	Drifted   []DriftedRelease `json:"drifted,omitempty"`
	Nodes     *NodesNote       `json:"nodes,omitempty"`
	Time      time.Time        `json:"time"`
}

// The limits of a delivery: a notification never holds a run up, and a
// receiver that is down gets a few tries.
const (
	notifyTimeout  = 10 * time.Second
	notifyAttempts = 3
)

// Notifier posts the notifications of the daemon to its webhooks, each in
// its own goroutine; Wait waits for those under way.
type Notifier struct {
	mu      sync.RWMutex
	targets []config.GitOpsNotification
	client  *http.Client
	logger  *RingLogger
	metrics *Metrics
	// backoff is the wait before the n-th retry; tests shorten it.
	backoff func(n int) time.Duration

	// wg is shared with the notifiers derived by forTargets.
	wg *sync.WaitGroup
}

// forTargets returns a notifier of other targets that shares the client,
// logger, metrics and the Wait of n: the notifier of one run, which leaves
// the targets of n, and the runs of other bindings, alone. A nil n gets a
// plain notifier of the targets, with logger and metrics.
func (n *Notifier) forTargets(targets []config.GitOpsNotification, logger *RingLogger, metrics *Metrics) *Notifier {
	if n == nil {
		return NewNotifier(targets, logger, metrics)
	}
	return &Notifier{targets: targets, client: n.client, logger: n.logger, metrics: n.metrics, backoff: n.backoff, wg: n.wg}
}

// NewNotifier returns a notifier of targets, whose URLs are resolved. A
// nil logger or metrics records nothing.
func NewNotifier(targets []config.GitOpsNotification, logger *RingLogger, metrics *Metrics) *Notifier {
	return &Notifier{
		targets: targets,
		client:  &http.Client{Timeout: notifyTimeout},
		logger:  logger,
		metrics: metrics,
		wg:      &sync.WaitGroup{},
		backoff: func(n int) time.Duration { return time.Duration(n*n) * time.Second },
	}
}

// Notify sends a notification to every target that wants it, without
// waiting for the deliveries.
func (n *Notifier) Notify(note Notification) {
	if n == nil {
		return
	}
	if note.Time.IsZero() {
		note.Time = time.Now().UTC()
	}
	n.mu.RLock()
	targets := n.targets
	n.mu.RUnlock()
	for i := range targets {
		t := &targets[i]
		if !t.Wants(note.Event, note.Binding) {
			continue
		}
		n.wg.Go(func() { n.deliver(t, note) })
	}
}

// SetTargets replaces the targets (a reload); deliveries under way go on.
func (n *Notifier) SetTargets(targets []config.GitOpsNotification) {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.targets = targets
}

// Wait waits for the deliveries under way, at most until ctx ends.
func (n *Notifier) Wait(ctx context.Context) {
	if n == nil {
		return
	}
	done := make(chan struct{})
	go func() {
		n.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// deliver posts a notification to a target, trying again after a network
// error, a 5xx or a 429. A failure is logged with the name of the target,
// never its URL: the URL holds a token.
func (n *Notifier) deliver(t *config.GitOpsNotification, note Notification) {
	body, err := notificationBody(t.Format, note)
	if err != nil {
		n.failed(t, note, err)
		return
	}

	var last error
	for attempt := range notifyAttempts {
		if attempt > 0 {
			time.Sleep(n.backoff(attempt))
		}
		retry, err := n.post(t.URL, body)
		if err == nil {
			n.metrics.notified(t.Name, "sent")
			return
		}
		last = err
		if !retry {
			break
		}
	}
	n.failed(t, note, last)
}

// post posts one body; retry says whether another try may succeed.
func (n *Notifier) post(target string, body []byte) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		// The URL itself is wrong; its text is not repeated.
		return false, fmt.Errorf("the request was not built")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "norca-deployer")

	resp, err := n.client.Do(req)
	if err != nil {
		return true, redactURL(err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 512))

	if resp.StatusCode/100 == 2 {
		return false, nil
	}
	retry := resp.StatusCode >= http.StatusInternalServerError || resp.StatusCode == http.StatusTooManyRequests
	return retry, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(answer)))
}

// redactURL drops the URL from an error of the HTTP client: a url.Error
// names it, and it holds the token of the webhook.
func redactURL(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return fmt.Errorf("%s: %w", ue.Op, ue.Err)
	}
	return err
}

// failed records a delivery that did not succeed.
func (n *Notifier) failed(t *config.GitOpsNotification, note Notification, err error) {
	n.metrics.notified(t.Name, "failed")
	if n.logger != nil {
		n.logger.Log(LogEntry{BindingName: note.Binding, Trigger: "notification", Phase: "WARN",
			Details: "The notification " + t.Name + " of the event " + note.Event + " was not delivered", Error: err.Error()})
	}
}

// notificationBody is the body of a notification in a format: the
// notification itself, or a text message for Slack and Mattermost.
func notificationBody(format string, note Notification) ([]byte, error) {
	switch format {
	case config.NotificationFormatSlack:
		return json.Marshal(map[string]string{"text": notificationText(note)})
	case config.NotificationFormatMattermost:
		return json.Marshal(map[string]string{"text": notificationText(note), "username": "norca-deployer"})
	default:
		return json.Marshal(note)
	}
}

// notificationText is a notification as one message.
func notificationText(note Notification) string {
	var b strings.Builder
	if note.Nodes != nil {
		fmt.Fprintf(&b, "[%s] %s%s", note.Event, note.Summary, nodesText(note.Nodes))
		return b.String()
	}
	fmt.Fprintf(&b, "[%s] gitops binding %s: %s", note.Event, note.Binding, note.Summary)
	if note.Commit != "" {
		fmt.Fprintf(&b, " (commit %s)", shortCommit(note.Commit))
	}
	if note.Operation != "" {
		fmt.Fprintf(&b, ", operation %s", note.Operation)
	}
	if note.Error != "" {
		fmt.Fprintf(&b, "\n%s", clip(note.Error, maxMessageBytes))
	}
	for _, d := range note.Drifted {
		fmt.Fprintf(&b, "\n- %s", driftText([]DriftedRelease{d}))
	}
	return b.String()
}
