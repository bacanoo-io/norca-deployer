// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package backupstore

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// checkLimit is how long the whole check of a store may take.
	checkLimit = 20 * time.Second
	// maxAnswer is the most that is read of an answer: a list with one object is much smaller.
	maxAnswer = 64 << 10
	// defaultRegion is what the agents take for a store that names no region.
	defaultRegion = "us-east-1"
)

// DefaultPrefix is the prefix of Norca for a destination without one.
const DefaultPrefix = "norca/${region}"

// Dialer opens a TCP connection from the network of a server.
type Dialer func(ctx context.Context, address string) (net.Conn, error)

// Store is an S3 store as a server has it in norca.hcl.
type Store struct {
	Endpoint  string // <host>[:<port>] or a URL, "" for Amazon S3
	Bucket    string
	Prefix    string // without ${region}
	Region    string // "" when the plan has none
	PathStyle bool
	// Roots are the CAs that the server trusts for the store, nil for those of this machine.
	Roots *x509.CertPool
	// Login is nil when only the server can find it.
	Login *Login
}

// ErrNoConnection says that nothing answered at the address of the store.
var ErrNoConnection = errors.New("no connection")

// ErrMayNotList says that the store refuses the request without the reason. The login can be good for
// the backups all the same. Some stores give this answer for a key that they do not know, too.
var ErrMayNotList = errors.New("it refuses the request: the login is wrong, or it may not list the bucket. This check cannot say which. " +
	"To know it at once, take a backup after the apply: norca operator backup save")

// ErrClock says that the store compared the time of the request, which is that of this machine.
var ErrClock = errors.New("the clock of this machine is wrong for the store, so the login was not checked")

var errNoStore = errors.New("it answers, but not as an S3 store: look at the endpoint")

// Check asks the store for at most one name below the prefix. That is a read, and the only
// request: a write can start what nobody here knows, such as a replication. Without a Login it
// only connects, and looks at the certificate.
//
// ErrMayNotList and ErrClock are answers that say nothing against the store. Any other error says
// that the backups would fail.
func (s Store) Check(ctx context.Context, dial Dialer) error {
	ctx, cancel := context.WithTimeoutCause(ctx, checkLimit, fmt.Errorf("%w: no answer within %s", ErrNoConnection, checkLimit))
	defer cancel()
	err := s.check(ctx, dial)
	if err != nil && ctx.Err() != nil {
		err = context.Cause(ctx)
	}
	if err != nil {
		return fmt.Errorf("the store %s: %w", s.shownHost(), err)
	}
	return nil
}

// hasLogin says whether a text has a value of the login.
func (s Store) hasLogin(text string) bool {
	return s.Login != nil && slices.ContainsFunc(s.Login.Values(), func(v string) bool { return strings.Contains(text, v) })
}

func (s Store) check(ctx context.Context, dial Dialer) error {
	region := s.firstRegion()
	target, err := s.address(region)
	if err != nil {
		return err
	}
	if s.Login == nil {
		return s.connect(ctx, dial, target)
	}
	if err := s.Login.Check(); err != nil {
		return err
	}
	a, err := s.list(ctx, dial, target, region)
	if err != nil {
		return err
	}
	// The agents ask for the region of the bucket when the configuration has none.
	if a.region != "" && a.region != region && (a.code == "AuthorizationHeaderMalformed" || a.status/100 == 3) {
		if s.Region != "" {
			return fmt.Errorf("the bucket is in the region %s, and the plan has another one", a.region)
		}
		if s.hostRegion() != "" { // the agents take this one and never ask
			return fmt.Errorf("the bucket is in the region %s, and the endpoint names another one", a.region)
		}
		if target, err = s.address(a.region); err != nil {
			return err
		}
		if a, err = s.list(ctx, dial, target, a.region); err != nil {
			return err
		}
	}
	return s.judge(a)
}

// connect opens a connection, and with TLS looks at the certificate.
func (s Store) connect(ctx context.Context, dial Dialer, target *url.URL) error {
	conn, err := dial(ctx, withPort(target))
	if err != nil {
		return notReached(err)
	}
	defer func() { _ = conn.Close() }()
	if target.Scheme != "https" {
		return nil
	}
	if err := tls.Client(conn, s.tls(target.Hostname())).HandshakeContext(ctx); err != nil {
		return notReached(err)
	}
	return nil
}

func (s Store) tls(host string) *tls.Config {
	return &tls.Config{RootCAs: s.Roots, ServerName: host, MinVersion: tls.VersionTLS12}
}

// answer is what a store said.
type answer struct {
	status int
	list   bool   // the list of a bucket
	code   string // of an error of S3, "" for one that has another form
	region string // that the store names
}

// list sends the request.
func (s Store) list(ctx context.Context, dial Dialer, target *url.URL, region string) (answer, error) {
	u := *target
	u.RawQuery = encodeQuery(url.Values{"list-type": {"2"}, "max-keys": {"1"}, "prefix": {strings.Trim(s.Prefix, "/") + "/"}})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return answer{}, errors.New("its address is no URL")
	}
	sign(req, *s.Login, region, time.Now())
	req.Header.Set("User-Agent", "norca-deployer")

	transport := &http.Transport{
		// No proxy of this machine: the connection starts at the server.
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			conn, err := dial(ctx, address)
			if err != nil {
				return nil, dialError{err}
			}
			return conn, nil
		},
		TLSClientConfig:    s.tls(target.Hostname()),
		DisableKeepAlives:  true,
		DisableCompression: true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse // another host must not get the login
	}}
	resp, err := client.Do(req)
	if err != nil {
		return answer{}, s.noAnswer(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return answer{}, s.noAnswer(err)
	}
	return s.read(resp, body), nil
}

// dialError is an error of the Dialer.
type dialError struct{ error }

func (e dialError) Unwrap() error { return e.error }

// noAnswer is the error of a request with the login. The error of an answer that is no HTTP has a
// part of that answer, and there can be the request in it.
func (s Store) noAnswer(err error) error {
	_, dialed := errors.AsType[dialError](err)
	_, network := errors.AsType[*net.OpError](err)
	_, cert := errors.AsType[*tls.CertificateVerificationError](err)
	if !dialed && !network && !cert && s.hasLogin(err.Error()) {
		return errNoStore
	}
	return notReached(err)
}

var (
	codeRe   = regexp.MustCompile(`^[A-Za-z0-9.]{1,64}$`)
	regionRe = regexp.MustCompile(`^[a-z0-9-]{1,32}$`)
)

// read takes the two words out of an answer that a message can have. All else of it can have a
// part of the login, as the answer to a wrong signature does.
func (s Store) read(resp *http.Response, body []byte) answer {
	var content struct {
		XMLName xml.Name
		Code    string
		Region  string
	}
	_ = xml.NewDecoder(bytes.NewReader(body)).Decode(&content) // else it is none of S3
	a := answer{status: resp.StatusCode, list: content.XMLName.Local == "ListBucketResult"}
	if content.XMLName.Local == "Error" && codeRe.MatchString(content.Code) && !s.hasLogin(content.Code) {
		a.code = content.Code
	}
	if region := cmp.Or(resp.Header.Get("X-Amz-Bucket-Region"), content.Region); regionRe.MatchString(region) && !s.hasLogin(region) {
		a.region = region
	}
	return a
}

// isLoginCode says that a store does not know the login.
func isLoginCode(code string) bool {
	switch code {
	case "InvalidAccessKeyId", "SignatureDoesNotMatch", "InvalidToken", "ExpiredToken":
		return true
	}
	return false
}

// judge says what an answer means for the backups.
func (s Store) judge(a answer) error {
	what := fmt.Sprintf("status %d", a.status)
	if a.code != "" {
		what = a.code + ", " + what
	}
	switch {
	case a.status == http.StatusOK && a.list:
		return nil
	case a.status == http.StatusOK:
		return errNoStore
	case a.code == "NoSuchBucket":
		return fmt.Errorf("the bucket %q does not exist there (the deployer does not make it)", s.Bucket)
	case isLoginCode(a.code):
		return fmt.Errorf("it does not take the login (%s)", what)
	case a.code == "AccessDenied":
		return fmt.Errorf("%w (%s)", ErrMayNotList, what)
	case a.code == "RequestTimeTooSkewed":
		return fmt.Errorf("%w (%s)", ErrClock, what)
	case a.status >= 300 && a.status < 400:
		return fmt.Errorf("it sends the request to another address, and the login does not go there (%s): look at the endpoint and the region", what)
	}
	return fmt.Errorf("it does not list the bucket (%s)", what)
}

// notReached is the error of a request without an answer.
func notReached(err error) error {
	// The outer error has the whole address with its query.
	if u, ok := errors.AsType[*url.Error](err); ok {
		err = u.Err
	}
	if cert, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return fmt.Errorf("its certificate is not trusted: %w", cert.Err)
	}
	return fmt.Errorf("%w: %w", ErrNoConnection, err)
}

var (
	// amazonHostRe are the usual addresses of Amazon S3. The agents choose the one of the region
	// of the bucket in place of them.
	amazonHostRe = regexp.MustCompile(`^s3(?:-external-1|[.-](?:dualstack\.)?([a-z0-9-]+))?\.amazonaws\.com(?:\.cn)?$`)
	// amazonRegionRe finds the region in a special one, such as that of a private link.
	amazonRegionRe = regexp.MustCompile(`\.([a-z]{2}(?:-[a-z]+)+-[0-9])\.`)
)

func (s Store) endpoint() (*url.URL, error) {
	u, err := ParseEndpoint(s.Endpoint)
	if err != nil {
		return nil, fmt.Errorf("the endpoint %w", err)
	}
	return u, nil
}

// shownHost is the host of the store for a message.
func (s Store) shownHost() string {
	u, err := s.endpoint()
	if err != nil {
		return "of the destination"
	}
	return u.Host
}

// firstRegion is the region of the first request.
func (s Store) firstRegion() string {
	return cmp.Or(s.Region, s.hostRegion(), defaultRegion)
}

// hostRegion is the region in an address of Amazon, "" for an address without one.
func (s Store) hostRegion() string {
	u, err := s.endpoint()
	if err != nil {
		return ""
	}
	host := u.Hostname()
	if m := amazonHostRe.FindStringSubmatch(host); m != nil {
		return m[1]
	}
	if m := amazonRegionRe.FindStringSubmatch(host); m != nil && isAmazon(host) {
		return m[1]
	}
	return ""
}

func isAmazon(host string) bool {
	return strings.HasSuffix(host, ".amazonaws.com") || strings.HasSuffix(host, ".amazonaws.com.cn")
}

// address is the bucket as the agents address it.
func (s Store) address(region string) (*url.URL, error) {
	u, err := s.endpoint()
	if err != nil {
		return nil, err
	}
	if amazonHostRe.MatchString(u.Hostname()) {
		if !regionRe.MatchString(region) {
			return nil, errors.New("Amazon S3 has no region with such a name")
		}
		u.Host = "s3.dualstack." + region + ".amazonaws.com"
		if strings.HasPrefix(region, "cn-") {
			u.Host += ".cn"
		}
	}
	// The signature has the host as programs send it: without the usual port.
	if host, port, err := net.SplitHostPort(u.Host); err == nil && (u.Scheme == "http" && port == "80" || u.Scheme == "https" && port == "443") {
		u.Host = host
		if strings.Contains(host, ":") {
			u.Host = "[" + host + "]"
		}
	}
	host := u.Hostname()
	inName := isAmazon(host) && !strings.Contains(host, ".s3-outposts.") || host == "storage.googleapis.com" || strings.HasSuffix(host, "aliyuncs.com")
	if inName && !s.PathStyle && (u.Scheme != "https" || !strings.Contains(s.Bucket, ".")) {
		u.Host = s.Bucket + "." + u.Host
		u.Path = "/"
	} else {
		u.Path = "/" + s.Bucket + "/"
	}
	return u, nil
}

// withPort is the address of a URL for a connection.
func withPort(u *url.URL) string {
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	return net.JoinHostPort(u.Hostname(), port)
}
