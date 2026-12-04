// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	config "github.com/bacanoo-io/norca-deployer/pkg/plan"
)

// VerifyWebhookSignature verifies the cryptographic HMAC or secret token from the request.
func VerifyWebhookSignature(r *http.Request, payload []byte, secret string) (string, error) {
	if secret == "" {
		return "", errors.New("empty webhook secret configured")
	}

	// 1. Forgejo
	if sig := r.Header.Get("X-Forgejo-Signature"); sig != "" {
		if !verifyHMACSHA256(payload, secret, sig) {
			return "", errors.New("invalid Forgejo HMAC signature")
		}
		return "forgejo", nil
	}

	// 2. Gitea
	if sig := r.Header.Get("X-Gitea-Signature"); sig != "" {
		if !verifyHMACSHA256(payload, secret, sig) {
			return "", errors.New("invalid Gitea HMAC signature")
		}
		return "gitea", nil
	}

	// 3. GitHub
	if sig := r.Header.Get("X-Hub-Signature-256"); sig != "" {
		sigHex := strings.TrimPrefix(sig, "sha256=")
		if !verifyHMACSHA256(payload, secret, sigHex) {
			return "", errors.New("invalid GitHub HMAC signature")
		}
		return "github", nil
	}

	// 4. GitLab
	if token := r.Header.Get("X-Gitlab-Token"); token != "" {
		if subtle.ConstantTimeCompare([]byte(token), []byte(secret)) != 1 {
			return "", errors.New("invalid GitLab secret token")
		}
		return "gitlab", nil
	}

	return "", errors.New("missing or unrecognized webhook signature headers")
}

func verifyHMACSHA256(payload []byte, secret, expectedHex string) bool {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	expectedMAC := hex.EncodeToString(mac.Sum(nil))
	return subtle.ConstantTimeCompare([]byte(expectedMAC), []byte(expectedHex)) == 1
}

// WebhookEventType returns the event of a request: push, release, or the
// event of the provider for the ones that deploy nothing, such as ping.
func WebhookEventType(provider string, r *http.Request) string {
	event := ""
	switch provider {
	case "forgejo":
		event = r.Header.Get("X-Forgejo-Event")
		if event == "" {
			event = r.Header.Get("X-Gitea-Event")
		}
	case "gitea":
		event = r.Header.Get("X-Gitea-Event")
	case "github":
		event = r.Header.Get("X-GitHub-Event")
	case "gitlab":
		switch h := r.Header.Get("X-Gitlab-Event"); h {
		case "Push Hook", "Tag Push Hook":
			event = "push"
		case "Release Hook":
			event = "release"
		default:
			event = h
		}
	}
	return strings.ToLower(event)
}

// ParseWebhookPayload extracts metadata from Forgejo, Gitea, GitHub, or GitLab
// push and release payloads. The event comes from WebhookEventType.
func ParseWebhookPayload(provider, eventType string, payload []byte) (*WebhookEvent, error) {
	var raw struct {
		Ref         string `json:"ref"`
		After       string `json:"after"`
		CheckoutSHA string `json:"checkout_sha"`
		Deleted     bool   `json:"deleted"`
		Action      string `json:"action"`
		Tag         string `json:"tag"` // GitLab release
		Release     struct {
			TagName string `json:"tag_name"`
		} `json:"release"`
		Pusher struct {
			Name  string `json:"name"`
			Email string `json:"email"`
		} `json:"pusher"`
		UserName   string `json:"user_name"`
		UserEmail  string `json:"user_email"`
		Repository struct {
			CloneURL string `json:"clone_url"`
			HTMLURL  string `json:"html_url"`
			GitHTTP  string `json:"git_http_url"`
		} `json:"repository"`
		// Project is where a GitLab hook names its project; a release
		// hook has no repository.
		Project struct {
			GitHTTP string `json:"git_http_url"`
			WebURL  string `json:"web_url"`
		} `json:"project"`
		Commits []struct {
			ID      string `json:"id"`
			Message string `json:"message"`
			Author  struct {
				Name  string `json:"name"`
				Email string `json:"email"`
			} `json:"author"`
		} `json:"commits"`
	}

	if err := json.Unmarshal(payload, &raw); err != nil {
		return nil, fmt.Errorf("failed to parse %s payload: %w", provider, err)
	}

	event := &WebhookEvent{
		Provider:    provider,
		Event:       eventType,
		Ref:         raw.Ref,
		DeliveredAt: time.Now().UTC(),
		RawPayload:  payload,
	}

	// A release counts when it is published.
	if eventType == "release" {
		event.Tag = raw.Release.TagName
		if event.Tag == "" {
			event.Tag = raw.Tag
		}
		if raw.Action != "published" && raw.Action != "create" {
			event.Event = "release:" + raw.Action
		}
	}

	// Determine branch or tag
	if after, ok := strings.CutPrefix(raw.Ref, "refs/heads/"); ok {
		event.Branch = after
	} else if after, ok := strings.CutPrefix(raw.Ref, "refs/tags/"); ok {
		event.Tag = after
	}

	// Commit SHA. A deleted ref has the zero commit.
	event.CommitSHA = raw.After
	if event.CommitSHA == "" {
		event.CommitSHA = raw.CheckoutSHA
	}
	if event.CommitSHA == "" && len(raw.Commits) > 0 {
		event.CommitSHA = raw.Commits[len(raw.Commits)-1].ID
	}
	event.Deleted = raw.Deleted || zeroCommit.MatchString(event.CommitSHA)

	// Author and Message
	if raw.Pusher.Name != "" {
		event.Author = raw.Pusher.Name
	} else if raw.UserName != "" {
		event.Author = raw.UserName
	}
	if len(raw.Commits) > 0 {
		last := raw.Commits[len(raw.Commits)-1]
		event.Message = strings.TrimSpace(last.Message)
		if event.Author == "" {
			event.Author = last.Author.Name
		}
	}

	// The repository: the first URL the payload has.
	for _, u := range []string{raw.Repository.CloneURL, raw.Repository.GitHTTP, raw.Repository.HTMLURL, raw.Project.GitHTTP, raw.Project.WebURL} {
		if u != "" {
			event.RepoURL = u
			break
		}
	}

	return event, nil
}

// MatchEvent verifies whether the incoming event matches the binding filters.
// Without events only pushes count, and an event without a branch or tag, or
// a deleted one, has nothing to deploy.
func MatchEvent(event *WebhookEvent, filterEvents, filterBranches, filterTags []string, targetBranch string) bool {
	// 1. Event Type Filter
	if !matchEventType(event, filterEvents) {
		return false
	}

	// 2. Tag Filter
	if event.Tag != "" {
		return matchAny(filterTags, event.Tag)
	}

	// 3. Branch Filter
	if event.Branch == "" {
		return false
	}
	if len(filterBranches) > 0 {
		return matchAny(filterBranches, event.Branch)
	}
	if targetBranch == "" {
		targetBranch = "main"
	}
	return event.Branch == targetBranch
}

// matchEventType tells whether an event is of a kind the filter names
// (default: push) and does not delete its branch or tag.
func matchEventType(event *WebhookEvent, filterEvents []string) bool {
	if event.Deleted {
		return false
	}
	if len(filterEvents) == 0 {
		filterEvents = []string{"push"}
	}
	return slices.ContainsFunc(filterEvents, func(e string) bool { return strings.EqualFold(e, event.Event) })
}

// isDeployEvent tells whether an event is of a kind that can deploy: a push
// or a published release, not a ping.
func isDeployEvent(event *WebhookEvent) bool {
	return event.Event == "push" || event.Event == "release"
}

// bindingMatches tells whether an event runs a binding: MatchEvent with the
// binding's filters. A binding pinned by `ref` follows no branch and no tag
// stream: an event runs it only when it moves the ref itself, a push to the
// branch the ref names or of the tag it names; a push to main must not
// deploy main in place of the pinned revision.
func bindingMatches(event *WebhookEvent, b *config.GitOpsBinding) bool {
	repo := b.EffectiveRepo()
	w := b.Webhook
	if repo.Ref == "" {
		return MatchEvent(event, w.Events, w.FilterBranches, w.FilterTags, repo.Branch)
	}
	if event.Tag != "" {
		// The tag is the ref: the ref names it, so filter_tags does not
		// have to; only the kind of event counts.
		return event.Tag == strings.TrimPrefix(repo.Ref, "refs/tags/") && matchEventType(event, w.Events)
	}
	if event.Branch != strings.TrimPrefix(repo.Ref, "refs/heads/") {
		return false
	}
	return MatchEvent(event, w.Events, nil, nil, event.Branch)
}

// WebhookRunsBinding tells whether an event runs a binding: it names the
// binding's repository (an event that names none runs nothing: one secret
// may sign the events of several repositories, a group webhook) and passes
// the binding's filters (bindingMatches).
func WebhookRunsBinding(event *WebhookEvent, b *config.GitOpsBinding) bool {
	if event.RepoURL == "" || repoPath(event.RepoURL) != repoPath(b.EffectiveRepo().URL) {
		return false
	}

	return bindingMatches(event, b)
}

// matchAny matches with path patterns: * stops at a /, on every platform.
func matchAny(patterns []string, name string) bool {
	for _, pattern := range patterns {
		if ok, _ := path.Match(pattern, name); ok {
			return true
		}
	}
	return false
}

// ClaimedProvider is the provider whose signature header a request has,
// before it is verified: only for counting deliveries.
func ClaimedProvider(r *http.Request) string {
	for _, h := range []struct{ header, provider string }{
		{"X-Forgejo-Signature", "forgejo"}, {"X-Gitea-Signature", "gitea"},
		{"X-Hub-Signature-256", "github"}, {"X-Gitlab-Token", "gitlab"},
	} {
		if r.Header.Get(h.header) != "" {
			return h.provider
		}
	}
	return ""
}
