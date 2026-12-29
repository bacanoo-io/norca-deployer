// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package plan

import (
	"fmt"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"
)

// GitOpsNotification is an outgoing webhook of the GitOps daemon
// (gitops-rigger-design.md 5.8): it is sent when a binding is applied,
// fails, turns Degraded, drifts or is healed, and when the nodes that differ
// from the plan change.
type GitOpsNotification struct {
	Name string `yaml:"name" json:"name"`
	// URL is where the notification is posted. It is a secret (a Slack or
	// Mattermost webhook URL holds its token): !enc: and !file: work.
	URL string `yaml:"url" json:"url"`
	// Format is json (default: the notification as a JSON object), slack
	// or mattermost (a text message).
	Format string `yaml:"format,omitempty" json:"format,omitempty"`
	// Events are the events sent (default: all of them).
	Events []string `yaml:"events,omitempty" json:"events,omitempty"`
	// Bindings are the bindings whose events are sent (default: all). With
	// it, the event of the nodes is not sent.
	Bindings []string `yaml:"bindings,omitempty" json:"bindings,omitempty"`
}

// LabelledBlock marks notification "name" { ... } in HCL.
func (GitOpsNotification) LabelledBlock() {}

// UnmarshalYAML reads a notification and refuses a key it does not have.
func (n *GitOpsNotification) UnmarshalYAML(node *yaml.Node) error {
	if err := knownKeys(node, reflect.TypeFor[GitOpsNotification](), "gitops notification"); err != nil {
		return err
	}
	type plain GitOpsNotification
	return node.Decode((*plain)(n))
}

// The formats and the events of a notification.
const (
	NotificationFormatJSON       = "json"
	NotificationFormatSlack      = "slack"
	NotificationFormatMattermost = "mattermost"

	NotifyApplied  = "applied"
	NotifyFailed   = "failed"
	NotifyDegraded = "degraded"
	NotifyDrifted  = "drifted"
	NotifyHealed   = "healed"
	// NotifyImageUpdated and NotifyImageFailed are the pending image
	// updates (gitops-rigger-design.md 5.11) cleared and failed.
	NotifyImageUpdated = "image-updated"
	NotifyImageFailed  = "image-failed"
	// NotifyAwaitingApproval is an apply whose deployments wait for an
	// operator's approval; NotifyRejected a deployment the operator
	// rejected. A deployment that succeeds after the approval is applied,
	// one that fails is failed.
	NotifyAwaitingApproval = "awaiting-approval"
	NotifyRejected         = "rejected"
	// NotifyNodeDrifted says that the nodes that differ from the plan are
	// others than before, or differ in another way, or that none does any
	// more (node_drift_interval). It belongs to no binding.
	NotifyNodeDrifted = "node-drifted"
)

// NotificationEvents are the events of a binding a notification can name.
// One of the GitOps daemon can also name NotifyNodeDrifted.
var NotificationEvents = []string{NotifyApplied, NotifyFailed, NotifyDegraded, NotifyDrifted, NotifyHealed,
	NotifyImageUpdated, NotifyImageFailed, NotifyAwaitingApproval, NotifyRejected}

// AllNotifications returns the notifications regardless of syntax; none
// when GitOps is not enabled.
func (g *GitOpsConfig) AllNotifications() []GitOpsNotification {
	if g == nil || !g.Enabled {
		return nil
	}
	res := append([]GitOpsNotification{}, g.Notifications...)
	return append(res, g.Notification...)
}

// Wants reports whether a notification is sent for an event of a binding.
func (n *GitOpsNotification) Wants(event, binding string) bool {
	if len(n.Events) > 0 && !slices.Contains(n.Events, event) {
		return false
	}
	return len(n.Bindings) == 0 || slices.Contains(n.Bindings, binding)
}

// validateNotifications checks the notifications of a GitOps block against
// its bindings.
func validateNotifications(g *GitOpsConfig, bindings map[string]bool) error {
	seen := map[string]bool{}
	for _, n := range g.AllNotifications() {
		switch {
		case n.Name == "":
			return fmt.Errorf("gitops notification: a name is required")
		case seen[n.Name]:
			return fmt.Errorf("gitops notification %s: the name is given twice", n.Name)
		case n.URL == "":
			return fmt.Errorf("gitops notification %s: url is required", n.Name)
		}
		seen[n.Name] = true

		if !strings.HasPrefix(n.URL, FilePrefix) && !strings.HasPrefix(strings.TrimSpace(n.URL), "!enc:") {
			if err := checkNotificationURL(n.URL); err != nil {
				return fmt.Errorf("gitops notification %s: %w", n.Name, err)
			}
		}

		switch n.Format {
		case "", NotificationFormatJSON, NotificationFormatSlack, NotificationFormatMattermost:
		default:
			return fmt.Errorf("gitops notification %s: format %q is not %s, %s or %s", n.Name, n.Format,
				NotificationFormatJSON, NotificationFormatSlack, NotificationFormatMattermost)
		}
		for _, e := range n.Events {
			if e == NotifyNodeDrifted && len(n.Bindings) > 0 {
				return fmt.Errorf("gitops notification %s: the event %s belongs to no binding, so it is never sent with a filter of bindings: use a notification without bindings", n.Name, e)
			}
			if e != NotifyNodeDrifted && !slices.Contains(NotificationEvents, e) {
				return fmt.Errorf("gitops notification %s: event %q is not one of %s, %s", n.Name, e, strings.Join(NotificationEvents, ", "), NotifyNodeDrifted)
			}
		}
		for _, b := range n.Bindings {
			if !bindings[b] {
				return fmt.Errorf("gitops notification %s: binding %q is not in the plan", n.Name, b)
			}
		}
	}
	return nil
}

// checkNotificationURL refuses a URL that is not http or https with a host.
func checkNotificationURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("url: an http or https URL with a host")
	}
	return nil
}

// ResolvedGitOpsNotifications returns copies of the notifications of the
// enabled GitOps blocks with their URLs decrypted by resolve and their
// !file: URLs read.
func (p *DeploymentPlan) ResolvedGitOpsNotifications(resolve func(string) (string, error)) ([]GitOpsNotification, error) {
	var notifications []GitOpsNotification
	for _, g := range p.enabledGitOpsConfigs() {
		notifications = append(notifications, g.AllNotifications()...)
	}
	for i := range notifications {
		n := &notifications[i]
		v := n.URL
		if file, ok := strings.CutPrefix(v, FilePrefix); ok {
			data, err := os.ReadFile(p.ResolveLocalPath(file))
			if err != nil {
				return nil, fmt.Errorf("gitops notification %s: %w", n.Name, err)
			}
			v = string(data)
		} else {
			res, err := resolve(v)
			if err != nil {
				return nil, fmt.Errorf("gitops notification %s: %w", n.Name, err)
			}
			v = res
		}
		n.URL = strings.TrimSpace(v)
		if err := checkNotificationURL(n.URL); err != nil {
			return nil, fmt.Errorf("gitops notification %s: %w", n.Name, err)
		}
	}
	return notifications, nil
}
