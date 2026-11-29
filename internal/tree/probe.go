// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package tree

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/bacanoo-io/norca-deployer/internal/gitops"
	"github.com/bacanoo-io/norca-deployer/internal/netpath"
)

// The waits of the probes: a blocking query is held past what a proxy may
// cut, and an event stream must show its first heartbeat (the servers send
// one every 10 seconds).
const (
	defaultBlockingProbe = 20 * time.Second
	blockingProbeMargin  = 5 * time.Second
	eventStreamWait      = 15 * time.Second
)

// eventStreamProbe is how long the event stream probe waits; tests
// shorten it.
var eventStreamProbe = eventStreamWait

// ProbeOptions say what the probes of a region go through.
type ProbeOptions struct {
	Region    string
	Address   string
	Placement *Placement
	// Client is the client of the region over the placement's path.
	Client gitops.APIClient
	// RootCAs and Insecure are the TLS settings of the endpoint.
	RootCAs  *x509.CertPool
	Insecure bool
	// Wait is how long the blocking query is held; 0 is a few seconds past
	// the idle_timeout of the profile, else 20 seconds.
	Wait time.Duration
}

// ProbeCheck is the outcome of one probe.
type ProbeCheck struct {
	OK      bool   `json:"ok"`
	Skipped bool   `json:"skipped,omitempty"`
	Detail  string `json:"detail"`
}

// ProbeResult is what the probes found of how a region is reached; it is
// remembered in placement.json.
type ProbeResult struct {
	Region        string    `json:"region"`
	Address       string    `json:"address"`
	Placement     string    `json:"placement"`
	Path          string    `json:"path"`
	TLSServerName string    `json:"tls_server_name,omitempty"`
	Inbound       string    `json:"inbound"`
	Time          time.Time `json:"time"`
	// ConfigHash is a hash of the placement settings: a change of them
	// makes the record stale.
	ConfigHash string `json:"config_hash"`

	TLS         ProbeCheck `json:"tls"`
	Identity    ProbeCheck `json:"identity"`
	Blocking    ProbeCheck `json:"blocking_query"`
	EventStream ProbeCheck `json:"event_stream"`
	// MaxWait is the longest wait of a blocking query that came back; the
	// watcher keeps below it, or polls.
	MaxWait string `json:"max_wait,omitempty"`
	// SourceChanges is what the inbound setting leaves: webhooks or
	// polling.
	SourceChanges string `json:"source_changes"`
}

// Failed reports whether a probe that ran failed.
func (r *ProbeResult) Failed() bool {
	for _, c := range []ProbeCheck{r.TLS, r.Identity, r.Blocking, r.EventStream} {
		if !c.OK && !c.Skipped {
			return true
		}
	}
	return false
}

// Probe runs the read-only probes of a region through its path (design
// §11b): the name of the certificate, the identity of the endpoint, a
// blocking query held past the proxy's idle limit, and an event stream.
// Nothing is written to the cluster.
func Probe(ctx context.Context, o ProbeOptions) *ProbeResult {
	r := &ProbeResult{
		Region: o.Region, Address: netpath.Redact(o.Address), Placement: o.Placement.Type, Path: o.Placement.Path.Name(),
		TLSServerName: o.Placement.TLSServerName, Inbound: o.Placement.Inbound, Time: time.Now().UTC(),
		SourceChanges: "webhooks or polling",
	}
	if o.Placement.Inbound == InboundNone {
		r.SourceChanges = "polling only: no webhook reaches this process"
	}

	r.TLS = probeTLS(ctx, o)
	if !r.TLS.OK && !r.TLS.Skipped {
		r.Identity = ProbeCheck{Skipped: true, Detail: "not tried: TLS failed"}
		r.Blocking, r.EventStream = r.Identity, r.Identity
		return r
	}
	r.Identity = probeIdentity(ctx, o)
	if !r.Identity.OK {
		r.Blocking = ProbeCheck{Skipped: true, Detail: "not tried: the endpoint was not identified"}
		r.EventStream = r.Blocking
		return r
	}
	r.Blocking, r.MaxWait = probeBlocking(ctx, o)
	r.EventStream = probeEventStream(ctx, o)
	return r
}

// probeTLS checks the certificate of the endpoint against the name it is
// checked by, and says the fix when it does not fit.
func probeTLS(ctx context.Context, o ProbeOptions) ProbeCheck {
	u, err := url.Parse(o.Address)
	if err != nil || u.Host == "" {
		return ProbeCheck{Detail: fmt.Sprintf("the address %q is no URL", netpath.Redact(o.Address))}
	}
	if u.Scheme != "https" {
		return ProbeCheck{Skipped: true, OK: true, Detail: "plain HTTP: no certificate"}
	}
	if o.Insecure {
		return ProbeCheck{Skipped: true, OK: true, Detail: "the certificate is not checked (insecure_skip_tls_verify)"}
	}

	host := u.Host
	if u.Port() == "" {
		host = net.JoinHostPort(u.Hostname(), "443")
	}
	name := o.Placement.TLSServerName
	if name == "" {
		name = u.Hostname()
	}

	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	conn, err := o.Placement.Path.DialContext(ctx, "tcp", host)
	if err != nil {
		return ProbeCheck{Detail: fmt.Sprintf("connecting to %s via %s: %v", host, o.Placement.Path.Name(), err)}
	}
	defer conn.Close()

	tc := tls.Client(conn, &tls.Config{ServerName: name, RootCAs: o.RootCAs, MinVersion: tls.VersionTLS12})
	err = tc.HandshakeContext(ctx)
	if err == nil {
		return ProbeCheck{OK: true, Detail: "the certificate names " + name}
	}

	if hostErr, ok := errors.AsType[x509.HostnameError](err); ok && hostErr.Certificate != nil {
		names := hostErr.Certificate.DNSNames
		hint := ""
		for _, n := range names {
			if strings.HasPrefix(n, "server.") && strings.HasSuffix(n, ".norca") {
				hint = fmt.Sprintf(": set tls_server_name = %q in the placement of the region", n)
				break
			}
		}
		if hint == "" && len(names) > 0 {
			hint = fmt.Sprintf(": set tls_server_name to one of them (%s)", strings.Join(names, ", "))
		}
		return ProbeCheck{Detail: fmt.Sprintf("the certificate does not name %s; it names %s%s", name, strings.Join(names, ", "), hint)}
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); ok {
		return ProbeCheck{Detail: "the certificate is signed by an unknown CA: set ca_cert of the region (or of the proxy, when it inspects TLS)"}
	}
	return ProbeCheck{Detail: "the TLS handshake: " + err.Error()}
}

// probeSelf is what the identity probe reads of GET /v1/agent/self.
type probeSelf struct {
	Config struct {
		Region string
		Client *struct {
			Enabled bool
		}
	} `json:"config"`
	Member struct {
		Name string
	} `json:"member"`
	NorcaVersion string `json:"norca_version"`
}

// probeIdentity checks that the endpoint is of the region, and, for node,
// that this machine's agent is a client.
func probeIdentity(ctx context.Context, o ProbeOptions) ProbeCheck {
	var self probeSelf
	if err := getJSON(ctx, o.Client, "/v1/agent/self", &self); err != nil {
		return ProbeCheck{Detail: "GET /v1/agent/self: " + err.Error()}
	}
	if self.Config.Region != "" && self.Config.Region != o.Region {
		return ProbeCheck{Detail: fmt.Sprintf("the endpoint answers for the region %s, the configuration says %s", self.Config.Region, o.Region)}
	}
	if o.Placement.Type == PlacementNode && (self.Config.Client == nil || !self.Config.Client.Enabled) {
		return ProbeCheck{Detail: "placement node: the agent at 127.0.0.1 is no client of the cluster"}
	}
	detail := fmt.Sprintf("agent %s of the region %s", self.Member.Name, firstOf(self.Config.Region, o.Region))
	if self.NorcaVersion != "" {
		detail += ", Norca " + self.NorcaVersion
	}
	return ProbeCheck{OK: true, Detail: detail}
}

// probeBlocking holds a blocking query past the idle limit of the path
// and says whether it came back.
func probeBlocking(ctx context.Context, o ProbeOptions) (ProbeCheck, string) {
	wait := o.Wait
	if wait == 0 {
		wait = defaultBlockingProbe
		if p := o.Placement.Path.Profile; p != nil && p.IdleTimeout > 0 {
			wait = p.IdleTimeout + blockingProbeMargin
		}
	}

	status, _, index, err := apiIndex(ctx, o.Client, "/v1/namespaces")
	if err != nil || status != http.StatusOK {
		return ProbeCheck{Detail: fmt.Sprintf("GET /v1/namespaces: HTTP %d %v", status, err)}, ""
	}

	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, wait+30*time.Second)
	defer cancel()
	path := "/v1/namespaces?index=" + strconv.FormatUint(index, 10) + "&wait=" + strconv.Itoa(int(wait.Seconds())) + "s"
	status, _, _, err = apiIndex(ctx, o.Client, path)
	took := time.Since(start).Round(time.Second)
	switch {
	case err != nil:
		return ProbeCheck{Detail: fmt.Sprintf("a blocking query of %s was cut after %s (%v): the watcher waits less, or polls", wait, took, err)}, ""
	case status != http.StatusOK:
		return ProbeCheck{Detail: fmt.Sprintf("a blocking query of %s ended with HTTP %d after %s", wait, status, took)}, ""
	}
	return ProbeCheck{OK: true, Detail: fmt.Sprintf("a blocking query of %s came back after %s", wait, took)}, wait.String()
}

// apiIndex calls the API and returns the X-Nomad-Index of the answer, for
// a client that keeps headers; else 0.
func apiIndex(ctx context.Context, c gitops.APIClient, path string) (int, string, uint64, error) {
	if hc, ok := c.(*gitops.HTTPClient); ok {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, hc.BaseURL+path, nil)
		if err != nil {
			return 0, "", 0, err
		}
		if hc.Token != "" {
			req.Header.Set("X-Nomad-Token", hc.Token)
		}
		resp, err := hc.HTTP.Do(req)
		if err != nil {
			return 0, "", 0, err
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		index, _ := strconv.ParseUint(resp.Header.Get("X-Nomad-Index"), 10, 64)
		return resp.StatusCode, string(body), index, err
	}
	status, body, err := c.API(ctx, http.MethodGet, path, nil)
	return status, body, 0, err
}

// probeEventStream opens the event stream and waits for its first
// heartbeat: a proxy that buffers the answer swallows it.
func probeEventStream(ctx context.Context, o ProbeOptions) ProbeCheck {
	hc, ok := o.Client.(*gitops.HTTPClient)
	if !ok {
		return ProbeCheck{Skipped: true, OK: true, Detail: "no HTTP client"}
	}
	ctx, cancel := context.WithTimeout(ctx, eventStreamProbe)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hc.BaseURL+"/v1/event/stream?topic=Namespace", nil)
	if err != nil {
		return ProbeCheck{Detail: err.Error()}
	}
	if hc.Token != "" {
		req.Header.Set("X-Nomad-Token", hc.Token)
	}
	resp, err := hc.HTTP.Do(req)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			// A buffering proxy holds the headers too.
			return ProbeCheck{Detail: fmt.Sprintf("no answer of the event stream within %s: a proxy buffers it; the drift is polled", eventStreamProbe)}
		}
		return ProbeCheck{Detail: "opening the event stream: " + err.Error()}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return ProbeCheck{Detail: fmt.Sprintf("the event stream: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))}
	}
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil && strings.TrimSpace(line) == "" {
		return ProbeCheck{Detail: fmt.Sprintf("no heartbeat of the event stream within %s: a proxy buffers it; the drift is polled", eventStreamProbe)}
	}
	return ProbeCheck{OK: true, Detail: "the event stream sends its heartbeats"}
}

// PlacementHash is a hash of what decides how a region is reached: a
// changed placement makes a remembered record stale. The credentials of
// the proxies (password, ssh_password) are left out: the hash is stored in
// placement.json, and a hash of a short password can be guessed. A changed
// password changes no path.
func (c *Config) PlacementHash(r *RegionConfig, typ, proxy string) string {
	proxies := make([]ProxyConfig, len(c.Proxies))
	for i, p := range c.Proxies {
		p.Password, p.SSHPassword = "", ""
		proxies[i] = p
	}
	data, _ := json.Marshal(struct {
		P      *PlacementConfig
		R      *PlacementConfig
		A      string
		Prox   []ProxyConfig
		T, Pro string
	}{c.Placement, r.Placement, netpath.Redact(r.Address), proxies, typ, proxy})
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:8])
}

// PlacementCache is the file of the remembered probe results:
// placement.json in the cache directory of the user, by region.
func PlacementCache() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "norca-deployer", "placement.json")
}

// Remember writes a probe result into the cache file, next to the results
// of the other regions.
func Remember(file string, r *ProbeResult) error {
	records := map[string]*ProbeResult{}
	if data, err := os.ReadFile(file); err == nil {
		_ = json.Unmarshal(data, &records)
	}
	records[r.Region] = r
	data, err := json.MarshalIndent(records, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	return os.WriteFile(file, append(data, '\n'), 0o600)
}

// Remembered returns the probe result of a region, when its placement
// settings are still the same.
func Remembered(file, region, hash string) *ProbeResult {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	records := map[string]*ProbeResult{}
	if json.Unmarshal(data, &records) != nil {
		return nil
	}
	r := records[region]
	if r == nil || r.ConfigHash != hash {
		return nil
	}
	return r
}

// RenderProbe writes a probe result as text.
func RenderProbe(w io.Writer, r *ProbeResult) {
	fmt.Fprintf(w, "Region %s at %s\n", r.Region, netpath.Redact(r.Address))
	fmt.Fprintf(w, "  placement: %s, via %s", r.Placement, r.Path)
	if r.TLSServerName != "" {
		fmt.Fprintf(w, ", certificate name %s", r.TLSServerName)
	}
	fmt.Fprintln(w)
	for _, c := range []struct {
		name  string
		check ProbeCheck
	}{{"tls", r.TLS}, {"identity", r.Identity}, {"blocking query", r.Blocking}, {"event stream", r.EventStream}} {
		mark := "ok"
		switch {
		case c.check.Skipped:
			mark = "--"
		case !c.check.OK:
			mark = "FAIL"
		}
		fmt.Fprintf(w, "  %-15s %-4s %s\n", c.name, mark, c.check.Detail)
	}
	fmt.Fprintf(w, "  source changes: %s\n", r.SourceChanges)
}
