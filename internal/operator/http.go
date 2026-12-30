// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package operator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/bacanoo-io/norca/norca/controller"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
)

const (
	// webhookKeyTTL is how long the key of a webhook is kept: a rotated or
	// revoked secret counts from the next read.
	webhookKeyTTL = 30 * time.Second
	// webhookKeyErrorTTL is how long a failed read of the key is kept, so a
	// stranger's requests don't read the secret again and again.
	webhookKeyErrorTTL = 5 * time.Second
	// webhookKeyReadTimeout bounds a read of the key; the requests that wait
	// for it wait that long at most.
	webhookKeyReadTimeout = 10 * time.Second
	// webhookKeyIdle is how long the key entry of a binding that no request
	// named is kept.
	webhookKeyIdle = 10 * time.Minute
	// refusedLogEvery is how often a refused webhook is logged at most:
	// anyone can send them.
	refusedLogEvery = time.Minute

	readHeaderTimeout = 10 * time.Second
	readTimeout       = 60 * time.Second
	writeTimeout      = 60 * time.Second
	idleTimeout       = 2 * time.Minute
	shutdownTimeout   = 10 * time.Second
)

// webhookState is what the webhook handler keeps between requests; its zero
// value is ready.
type webhookState struct {
	// readers are the slots of the webhook bodies read at once.
	readersOnce sync.Once
	readers     chan struct{}

	keysMu sync.Mutex
	keys   map[string]*webhookKey

	refusedMu     sync.Mutex
	refusedLogged time.Time
	refusedSince  int
}

// webhookKey is the key of the signatures of a binding, read from its
// secret.
type webhookKey struct {
	// mu is held while the key is read: the requests that arrive meanwhile
	// share the answer.
	mu        sync.Mutex
	namespace string
	path      string
	key       string
	err       error
	readAt    time.Time
	ttl       time.Duration

	// usedAt is the last request that named the binding (under keysMu).
	usedAt time.Time
}

// entry returns the key entry of the binding name and drops the entries
// that no request named for a long time (a deleted binding's).
func (s *webhookState) entry(name string) *webhookKey {
	s.keysMu.Lock()
	defer s.keysMu.Unlock()

	now := time.Now()

	for n, e := range s.keys {
		if now.Sub(e.usedAt) > webhookKeyIdle {
			delete(s.keys, n)
		}
	}

	if s.keys == nil {
		s.keys = map[string]*webhookKey{}
	}

	e, ok := s.keys[name]
	if !ok {
		e = &webhookKey{}
		s.keys[name] = e
	}

	e.usedAt = now

	return e
}

// slot takes one of the slots of the bodies read at once; false when all are
// taken.
func (s *webhookState) slot() bool {
	s.readersOnce.Do(func() { s.readers = make(chan struct{}, gitops.WebhookReaders) })

	select {
	case s.readers <- struct{}{}:
		return true
	default:
		return false
	}
}

func (s *webhookState) release() { <-s.readers }

// newMux returns the endpoints of the operator: the webhook (also at
// /v1/gitops/webhook), the health checks, and the metrics.
func newMux(c *bindingController) *http.ServeMux {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /webhook", c.handleWebhook)
	mux.HandleFunc("POST /v1/gitops/webhook", c.handleWebhook)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /healthz/leader", c.handleLeader)
	mux.Handle("GET /metrics", c.metricsHandler())

	return mux
}

// handleLeader passes the leader only: the service check of the job uses
// it, so a route that follows the healthy instances reaches the leader.
func (c *bindingController) handleLeader(w http.ResponseWriter, _ *http.Request) {
	if !c.ctrl.IsLeader() {
		http.Error(w, "not the leader", http.StatusServiceUnavailable)
		return
	}

	_, _ = io.WriteString(w, "leader\n")
}

// metricsHandler serves the series of the controller SDK and the gitops
// series of the runs, in the Prometheus text format.
func (c *bindingController) metricsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")

		if t, ok := c.sdkMetrics.(io.WriterTo); ok {
			_, _ = t.WriteTo(w)
		}

		c.metrics.Write(w)
	})
}

// webhookAnswer is the answer to a verified webhook.
type webhookAnswer struct {
	Status          string `json:"status"`
	MatchedBindings int    `json:"matched_bindings"`
	Provider        string `json:"provider"`
}

// handleWebhook runs the binding named by ?binding=<namespace>.<name> for a
// push or release of its repository that its webhook key signed. An
// instance that does not lead answers 503 before it reads anything (the next
// poll of the leader catches the push up); an unknown binding, one without a
// webhook or key, and a wrong signature all get the same 401.
func (c *bindingController) handleWebhook(w http.ResponseWriter, r *http.Request) {
	if !c.ctrl.IsLeader() {
		http.Error(w, "Not the leader", http.StatusServiceUnavailable)
		return
	}

	// The body is read before the binding is looked at, as the daemon does:
	// the answers about the body are the same for every name, so a stranger
	// can't tell which bindings exist or have a key.
	if !c.web.slot() {
		http.Error(w, "Busy: too many webhook requests at once", http.StatusServiceUnavailable)
		return
	}

	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, gitops.MaxWebhookBytes))

	c.web.release()

	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			http.Error(w, "Payload too large", http.StatusRequestEntityTooLarge)
			return
		}

		http.Error(w, "Failed to read request body", http.StatusBadRequest)

		return
	}

	name := r.URL.Query().Get("binding")

	key, err := c.webhookKey(r.Context(), name)
	if err != nil {
		c.refuseWebhook(w, r, err)
		return
	}

	provider, err := gitops.VerifyWebhookSignature(r, payload, key)
	if err != nil {
		c.refuseWebhook(w, r, err)
		return
	}

	// The binding as it is now: it can have been changed or deleted while
	// the body was read.
	spec, objKey, ok := c.spec(name)

	// Leadership lost meanwhile (the loop ended): the leader catches the push
	// up by its poll.
	rec := c.loop()
	if rec == nil || !c.ctrl.IsLeader() {
		http.Error(w, "Not the leader", http.StatusServiceUnavailable)
		return
	}

	if !ok || spec.Webhook == nil {
		c.refuseWebhook(w, r, fmt.Errorf("binding %q is not registered", name))
		return
	}

	b, err := spec.GitOpsBinding(objKey.Namespace, objKey.Name)
	if err != nil {
		c.refuseWebhook(w, r, err)
		return
	}

	if !gitops.ProviderMatches(b.EffectiveProvider(), provider) {
		c.refuseWebhook(w, r, fmt.Errorf("a %s signature for the %s binding %s", provider, b.EffectiveProvider(), name))
		return
	}

	event, err := gitops.ParseWebhookPayload(provider, gitops.WebhookEventType(provider, r), payload)
	if err != nil {
		c.metrics.Webhook(provider, "invalid")
		http.Error(w, "Bad request: "+err.Error(), http.StatusBadRequest)

		return
	}

	w.Header().Set("Content-Type", "application/json")

	answer := webhookAnswer{Status: "ignored", Provider: provider}

	if gitops.WebhookRunsBinding(event, &b) {
		answer.Status, answer.MatchedBindings = "accepted", 1
		rec.AwaitRecords(r.Context(), rec.Schedule(name, event))
		w.WriteHeader(http.StatusAccepted)
	}

	c.metrics.Webhook(provider, answer.Status)

	_ = json.NewEncoder(w).Encode(answer)
}

// refuseWebhook answers 401 to every request that is not proven to come from
// the forge of the binding, alike for each reason, and logs the reason: at
// most once in refusedLogEvery, as the strangers' requests would fill the
// log.
func (c *bindingController) refuseWebhook(w http.ResponseWriter, r *http.Request, cause error) {
	c.metrics.Webhook(gitops.ClaimedProvider(r), "unauthorized")

	s := &c.web

	s.refusedMu.Lock()

	now, last := time.Now(), s.refusedLogged
	if !last.IsZero() && now.Sub(last) < refusedLogEvery {
		s.refusedSince++
		s.refusedMu.Unlock()
		http.Error(w, "Unauthorized", http.StatusUnauthorized)

		return
	}

	more := s.refusedSince
	s.refusedLogged, s.refusedSince = now, 0
	s.refusedMu.Unlock()

	// The error names no secret value: the signature errors say which
	// provider failed, the read errors the path of the secret.
	c.logger.Warn("a webhook was refused", "remote", r.RemoteAddr, "binding", r.URL.Query().Get("binding"),
		"error", cause, "refused_since_last_log", more)
	http.Error(w, "Unauthorized", http.StatusUnauthorized)
}

// webhookKey returns the key of the signatures of the registered binding
// name: the key item of the secret its webhook names, read through the
// SecretReader and kept for webhookKeyTTL. A binding that is not registered,
// has no webhook, or has no readable key gives an error.
func (c *bindingController) webhookKey(ctx context.Context, name string) (string, error) {
	spec, objKey, ok := c.spec(name)
	if !ok || spec.Webhook == nil {
		return "", fmt.Errorf("no binding %q with a webhook", name)
	}

	path := spec.Webhook.Secret

	e := c.web.entry(name)

	e.mu.Lock()
	defer e.mu.Unlock()

	if e.namespace == objKey.Namespace && e.path == path && !e.readAt.IsZero() && time.Since(e.readAt) < e.ttl {
		return e.key, e.err
	}

	// A read shared by the requests waiting for it does not end with the one
	// that started it.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), webhookKeyReadTimeout)
	defer cancel()

	e.namespace, e.path, e.readAt = objKey.Namespace, path, time.Now()
	e.key, e.err = c.readWebhookKey(readCtx, objKey, path)
	e.ttl = webhookKeyTTL

	if e.err != nil {
		e.ttl = webhookKeyErrorTTL
	}

	return e.key, e.err
}

// readWebhookKey reads the key item of the secret path of the Binding key.
func (c *bindingController) readWebhookKey(ctx context.Context, key controller.ObjectKey, path string) (string, error) {
	if err := CheckSecretRef(key.Name, path); err != nil {
		return "", fmt.Errorf("webhook.secret: %w", err)
	}

	items, err := c.preparer.Secrets.ReadSecret(ctx, key.Namespace, path)
	if err != nil {
		return "", fmt.Errorf("webhook.secret: %w", err)
	}

	// A key written with a line end by an editor is no part of the key.
	secret := strings.TrimRight(items[KeyItem], "\r\n")
	if secret == "" {
		return "", fmt.Errorf("webhook.secret: the secret %s has no %s item", path, KeyItem)
	}

	return secret, nil
}

// listen opens the address of an endpoint; the error names what it is for.
func listen(ctx context.Context, addr, what string) (net.Listener, error) {
	var lc net.ListenConfig

	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("the %s endpoint: %w", what, err)
	}

	return ln, nil
}

// serve serves h on ln until ctx ends, then shuts the server down (the
// requests under way get shutdownTimeout). Its goroutines belong to wg.
func serve(ctx context.Context, wg *sync.WaitGroup, ln net.Listener, h http.Handler, logger *slog.Logger, what string) {
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}

	wg.Go(func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("an endpoint failed", "endpoint", what, "error", err)
		}
	})

	wg.Go(func() {
		<-ctx.Done()

		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()

		if err := srv.Shutdown(shutdownCtx); err != nil {
			_ = srv.Close()
		}
	})
}
