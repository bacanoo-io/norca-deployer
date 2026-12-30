// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package backupstore

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

var good = Login{AccessKey: "AKFindMe", SecretKey: "SecretFindMe/+x", SessionToken: "TokenFindMe"}

const (
	list  = `<?xml version="1.0"?><ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>b</Name><KeyCount>0</KeyCount></ListBucketResult>`
	other = "https://other.example/FindMe"
)

func fault(code, more string) string {
	return "<Error><Code>" + code + "</Code><Message>of SecretFindMe/+x</Message><AWSAccessKeyId>AKFindMe</AWSAccessKeyId>" + more + "</Error>"
}

// store is an S3 store of a test. It fails the test for everything but a read, and refuses a
// request that is not signed for its region.
type store struct {
	region string
	answer func(w http.ResponseWriter, r *http.Request)

	mu       sync.Mutex
	requests []string // host and address
}

func (s *store) ServeHTTP(t *testing.T, w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		t.Errorf("the check sends %s %s, which can change something", r.Method, r.URL)
	}
	if n, _ := io.Copy(io.Discard, r.Body); n > 0 {
		t.Errorf("the check sends %d bytes", n)
	}
	s.mu.Lock()
	s.requests = append(s.requests, r.Host+r.URL.String())
	s.mu.Unlock()
	if s.region != "" {
		now, err := time.Parse(amzTime, r.Header.Get("X-Amz-Date"))
		if err != nil {
			t.Errorf("no date: %v", err)
		}
		again := r.Clone(r.Context())
		again.URL.Host = r.Host
		again.Header = http.Header{}
		sign(again, good, s.region, now)
		if r.Header.Get("Authorization") != again.Header.Get("Authorization") {
			if !strings.Contains(r.Header.Get("Authorization"), "/"+s.region+"/s3/") {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, fault("AuthorizationHeaderMalformed", "<Region>"+s.region+"</Region>"))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, fault("SignatureDoesNotMatch", "<StringToSign>AKFindMe</StringToSign>"))
			return
		}
	}
	s.answer(w, r)
}

func status(code int, body string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = io.WriteString(w, body)
	}
}

// start runs the store, with TLS for the names when there are some. The dialer takes each
// address for it and writes them down.
func (s *store) start(t *testing.T, names ...string) (dial Dialer, dialed func() []string, roots *x509.CertPool) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { s.ServeHTTP(t, w, r) }))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	if len(names) > 0 {
		var cert tls.Certificate
		cert, roots = certificate(t, names)
		srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
		srv.StartTLS()
	} else {
		srv.Start()
	}
	t.Cleanup(srv.Close)
	var mu sync.Mutex
	var all []string
	dial = func(ctx context.Context, address string) (net.Conn, error) {
		mu.Lock()
		all = append(all, address)
		mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}
	return dial, func() []string { mu.Lock(); defer mu.Unlock(); return all }, roots
}

func certificate(t *testing.T, names []string) (tls.Certificate, *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "the CA of a store"}, DNSNames: names,
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, key.Public(), key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, roots
}

// Each answer of a store, and what it means. No error has a part of the login or of the text of
// the store.
func TestCheck_Answers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer func(http.ResponseWriter, *http.Request)
		login  Login
		want   string
		is     error
	}{
		{"a list", status(200, list), good, "", nil},
		{"no store", status(200, "<html>FindMe</html>"), good, "it answers, but not as an S3 store", nil},
		{"no bucket", status(404, fault("NoSuchBucket", "")), good, `the bucket "b" does not exist there`, nil},
		{"another path", status(404, "FindMe"), good, "it does not list the bucket (status 404)", nil},
		{"wrong secret key", status(200, list), Login{AccessKey: good.AccessKey, SecretKey: "OtherFindMe"}, "it does not take the login (SignatureDoesNotMatch, status 403)", nil},
		{"unknown key", status(403, fault("InvalidAccessKeyId", "")), good, "it does not take the login (InvalidAccessKeyId, status 403)", nil},
		{"old token", status(400, fault("ExpiredToken", "")), good, "it does not take the login (ExpiredToken, status 400)", nil},
		{"no right to list", status(403, fault("AccessDenied", "")), good,
			"it refuses the request: the login is wrong, or it may not list the bucket. This check cannot say which. " +
				"To know it at once, take a backup after the apply: norca operator backup save (AccessDenied, status 403)", ErrMayNotList},
		{"the clock", status(403, fault("RequestTimeTooSkewed", "")), good, "(RequestTimeTooSkewed, status 403)", ErrClock},
		{"a code with the login", status(403, fault("AKFindMe", "")), good, "it does not list the bucket (status 403)", nil},
		{"a code with a sentence", status(403, fault("SecretFindMe is wrong", "")), good, "it does not list the bucket (status 403)", nil},
		{"down", status(503, fault("SlowDown", "")), good, "it does not list the bucket (SlowDown, status 503)", nil},
		{"a login that is not whole", status(200, list), Login{AccessKey: "AKFindMe"}, "the secret key is empty", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &store{region: "us-east-1", answer: tc.answer}
			dial, _, roots := s.start(t, "store.example")
			err := Store{Endpoint: "https://store.example:9000", Bucket: "b", Prefix: "norca/eu", Roots: roots, Login: &tc.login}.Check(t.Context(), dial)
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				if want := "store.example:9000/b/?list-type=2&max-keys=1&prefix=norca%2Feu%2F"; len(s.requests) != 1 || s.requests[0] != want {
					t.Errorf("requests %q, want %s", s.requests, want)
				}
				return
			}
			if err == nil || !strings.HasPrefix(err.Error(), "the store store.example:9000: ") || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "FindMe") {
				t.Errorf("got %v, want %s", err, tc.want)
			}
			if errors.Is(err, ErrMayNotList) != (tc.is == ErrMayNotList) || errors.Is(err, ErrClock) != (tc.is == ErrClock) { //nolint:errorlint // which one the test wants
				t.Errorf("%v is another kind of error", err)
			}
		})
	}
}

// The region of the answer is in the error, so it must be no part of the login.
func TestCheck_RegionWithTheLogin(t *testing.T) {
	s := &store{answer: status(400, fault("AuthorizationHeaderMalformed", "<Region>findme</Region>"))}
	dial, _, _ := s.start(t)
	err := Store{Endpoint: "http://store.example", Bucket: "b", Region: "eu-1", Login: &Login{AccessKey: "findme", SecretKey: "s"}}.Check(t.Context(), dial)
	if err == nil || strings.Contains(err.Error(), "findme") {
		t.Errorf("got %v", err)
	}
}

// Only the start of an answer is read, so one without an end does not fill the memory.
func TestCheck_AnswerWithoutEnd(t *testing.T) {
	s := &store{answer: func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, list+strings.Repeat(" ", maxAnswer))
		_ = http.NewResponseController(w).Flush()
		<-r.Context().Done()
	}}
	dial, _, _ := s.start(t)
	if err := (Store{Endpoint: "http://store.example", Bucket: "b", Login: &good}).Check(t.Context(), dial); err != nil {
		t.Error(err)
	}
}

// The login does not go where the store sends the request.
func TestCheck_NoRedirect(t *testing.T) {
	s := &store{answer: func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other, http.StatusTemporaryRedirect) }}
	dial, dialed, _ := s.start(t)
	err := Store{Endpoint: "http://store.example", Bucket: "b", Login: &good}.Check(t.Context(), dial)
	if err == nil || !strings.Contains(err.Error(), "to another address") || strings.Contains(err.Error(), "FindMe") {
		t.Errorf("got %v", err)
	}
	if got := dialed(); len(got) != 1 || got[0] != "store.example:80" {
		t.Errorf("connections to %q", got)
	}
}

// Without a region in the plan the agents ask for the one of the bucket, and with a wrong one
// they fail.
func TestCheck_Region(t *testing.T) {
	const amazon = "b.s3.dualstack.eu-west-1.amazonaws.com"
	for _, tc := range []struct {
		name, endpoint, region, storeRegion string
		names                               []string // of the certificate
		hosts                               []string // of the requests
		want                                string
	}{
		{"of the plan", "https://store.example", "My Region", "My Region", []string{"store.example"}, []string{"store.example"}, ""},
		{"found", "https://store.example", "", "eu-1", []string{"store.example"}, []string{"store.example", "store.example"}, ""},
		{"wrong", "https://store.example", "eu-2", "eu-1", []string{"store.example"}, []string{"store.example"}, "the bucket is in the region eu-1, and the plan has another one"},
		{"Amazon, found", "", "", "eu-west-1", []string{"b.s3.dualstack.us-east-1.amazonaws.com", amazon}, []string{"b.s3.dualstack.us-east-1.amazonaws.com", amazon}, ""},
		{"Amazon, of the address", "s3.eu-west-1.amazonaws.com", "", "eu-west-1", []string{amazon}, []string{amazon}, ""},
		{"Amazon, another than the address", "s3.eu-west-1.amazonaws.com", "", "eu-central-1", []string{amazon, "b.s3.dualstack.eu-central-1.amazonaws.com"},
			[]string{amazon}, "the bucket is in the region eu-central-1, and the endpoint names another one"},
		{"Amazon, another than us-east-1 of the address", "s3.us-east-1.amazonaws.com", "", "eu-west-1", []string{"b.s3.dualstack.us-east-1.amazonaws.com", amazon},
			[]string{"b.s3.dualstack.us-east-1.amazonaws.com"}, "the bucket is in the region eu-west-1, and the endpoint names another one"},
		{"Amazon, of the plan", "", "eu-west-1", "eu-west-1", []string{amazon}, []string{amazon}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &store{region: tc.storeRegion, answer: status(200, list)}
			dial, _, roots := s.start(t, tc.names...)
			err := Store{Endpoint: tc.endpoint, Bucket: "b", Region: tc.region, Roots: roots, Login: &good}.Check(t.Context(), dial)
			if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
			var hosts []string
			for _, r := range s.requests {
				host, _, _ := strings.Cut(r, "/")
				hosts = append(hosts, host)
			}
			if strings.Join(hosts, " ") != strings.Join(tc.hosts, " ") {
				t.Errorf("requests to %q, want %q", hosts, tc.hosts)
			}
		})
	}
}

// A store that names one region after the other does not keep the check for ever.
func TestCheck_RegionOnce(t *testing.T) {
	n := 0
	s := &store{answer: func(w http.ResponseWriter, _ *http.Request) {
		n++
		w.Header().Set("X-Amz-Bucket-Region", strings.Repeat("a", n))
		w.WriteHeader(http.StatusMovedPermanently)
	}}
	dial, _, _ := s.start(t)
	if err := (Store{Endpoint: "http://store.example", Bucket: "b", Login: &good}).Check(t.Context(), dial); err == nil || n != 2 {
		t.Errorf("%d requests, %v", n, err)
	}
}

func TestCheck_Address(t *testing.T) {
	for _, tc := range []struct {
		s    Store
		want string
	}{
		{Store{Bucket: "b"}, "https://b.s3.dualstack.us-east-1.amazonaws.com/"},
		{Store{Bucket: "b", PathStyle: true}, "https://s3.dualstack.us-east-1.amazonaws.com/b/"},
		{Store{Bucket: "b.c"}, "https://s3.dualstack.us-east-1.amazonaws.com/b.c/"},
		{Store{Bucket: "b", Endpoint: "s3.cn-north-1.amazonaws.com.cn"}, "https://b.s3.dualstack.cn-north-1.amazonaws.com.cn/"},
		{Store{Bucket: "b", Endpoint: "https://s3.dualstack.eu-west-1.amazonaws.com:443"}, "https://b.s3.dualstack.eu-west-1.amazonaws.com/"},
		{Store{Bucket: "b", Endpoint: "bucket.vpce-1.s3.eu-west-1.vpce.amazonaws.com"}, "https://b.bucket.vpce-1.s3.eu-west-1.vpce.amazonaws.com/"},
		{Store{Bucket: "b", Endpoint: "s3-fips.us-east-2.amazonaws.com"}, "https://b.s3-fips.us-east-2.amazonaws.com/"},
		{Store{Bucket: "b", Endpoint: "storage.googleapis.com"}, "https://b.storage.googleapis.com/"},
		{Store{Bucket: "b", Endpoint: "http://h:80"}, "http://h/b/"},
		{Store{Bucket: "b", Endpoint: "https://h:9000/x"}, "https://h:9000/b/"},
		{Store{Bucket: "b", Endpoint: "https://[fd00::1]:443"}, "https://[fd00::1]/b/"},
	} {
		u, err := tc.s.address(tc.s.firstRegion())
		if err != nil || u.String() != tc.want {
			t.Errorf("%+v: got %v, %v, want %s", tc.s, u, err, tc.want)
		}
	}
	for endpoint, want := range map[string]string{"bucket.vpce-1.s3.eu-west-1.vpce.amazonaws.com": "eu-west-1", "s3-fips.us-east-2.amazonaws.com": "us-east-2",
		"s3-eu-west-1.amazonaws.com": "eu-west-1", "s3.eu-west-1.example.com": "us-east-1", "": "us-east-1"} {
		if got := (Store{Endpoint: endpoint}).firstRegion(); got != want {
			t.Errorf("%s: region %s, want %s", endpoint, got, want)
		}
	}
}

// Without a login the check only connects. It sends no request.
func TestCheck_OnlyTheConnection(t *testing.T) {
	s := &store{answer: func(http.ResponseWriter, *http.Request) { t.Error("a request without a login") }}
	dial, dialed, roots := s.start(t, "store.example")
	if err := (Store{Endpoint: "store.example", Bucket: "b", Roots: roots}).Check(t.Context(), dial); err != nil {
		t.Error(err)
	}
	if got := dialed(); len(got) != 1 || got[0] != "store.example:443" {
		t.Errorf("connections to %q", got)
	}
	err := Store{Endpoint: "store.example", Bucket: "b", Roots: x509.NewCertPool()}.Check(t.Context(), dial)
	if err == nil || !strings.Contains(err.Error(), "its certificate is not trusted") {
		t.Errorf("a CA that is not trusted: %v", err)
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); !ok {
		t.Errorf("the cause is lost: %v", err)
	}
	refuse := func(context.Context, string) (net.Conn, error) { return nil, errors.New("nobody is there") }
	for _, login := range []*Login{nil, &good} {
		err := Store{Endpoint: "http://store.example", Bucket: "b", Login: login}.Check(t.Context(), refuse)
		if err == nil || err.Error() != "the store store.example: no connection: nobody is there" || !errors.Is(err, ErrNoConnection) {
			t.Errorf("no connection: %v", err)
		}
	}
}

// The certificate counts with a login too, and the login does not go to a store without a good
// one.
func TestCheck_Certificate(t *testing.T) {
	s := &store{answer: status(200, list)}
	dial, _, roots := s.start(t, "other.example")
	err := Store{Endpoint: "store.example", Bucket: "b", Roots: roots, Login: &good}.Check(t.Context(), dial)
	if err == nil || !strings.Contains(err.Error(), "its certificate is not trusted") || len(s.requests) != 0 {
		t.Errorf("got %v and %d requests", err, len(s.requests))
	}
}

// A server that sends the request back does not bring the login into an error. A name of a host
// with the access key in it stays.
func TestCheck_Echo(t *testing.T) {
	near, far := net.Pipe()
	defer far.Close()
	go func() {
		if req, err := http.ReadRequest(bufio.NewReader(far)); err == nil {
			_, credential, _ := strings.Cut(req.Header.Get("Authorization"), "Credential=")
			_, _ = io.WriteString(far, "HTTP/1.1 "+credential+"\r\n\r\n")
		}
	}()
	store := Store{Endpoint: "http://akfindme.example", Bucket: "b", Login: &good}
	err := store.Check(t.Context(), func(context.Context, string) (net.Conn, error) { return near, nil })
	if err == nil || strings.Contains(err.Error(), good.AccessKey) || !strings.Contains(err.Error(), "not as an S3 store") {
		t.Errorf("got %v", err)
	}
	err = store.Check(t.Context(), func(context.Context, string) (net.Conn, error) { return nil, errors.New("no host AKFindMe.example") })
	if err == nil || !strings.Contains(err.Error(), "no host AKFindMe.example") {
		t.Errorf("got %v", err)
	}
}

// The end of the run ends the check too, with a store that never answers.
func TestCheck_Ends(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	near, far := net.Pipe()
	defer far.Close()
	go func() { _, _ = far.Read(make([]byte, 1)); cancel() }()
	err := Store{Endpoint: "http://store.example", Bucket: "b", Login: &good}.Check(ctx, func(context.Context, string) (net.Conn, error) { return near, nil })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}
