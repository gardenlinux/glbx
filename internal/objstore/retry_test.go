package objstore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// fakeClock is a clock whose Sleep advances time instantly, recording each
// wait, so retry schedules can be asserted without slowing the tests down.
type fakeClock struct {
	mu    sync.Mutex
	t     time.Time
	slept []time.Duration
}

func newFakeClock() *fakeClock { return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Sleep(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	c.slept = append(c.slept, d)
}

func (c *fakeClock) waits() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Duration(nil), c.slept...)
}

// TestMain gives every client in this package's tests a fake clock, so tests
// that exercise failing registries do not wait out real backoff.
func TestMain(m *testing.M) {
	c := newFakeClock()
	defaultSleep = c.Sleep
	defaultNow = c.Now
	os.Exit(m.Run())
}

// clientFor points a client at srv with its own fake clock and no jitter.
func clientFor(t *testing.T, srv *httptest.Server) (*ociRegistry, *fakeClock) {
	t.Helper()
	reg, err := parseRegistry(srv.URL+"/glbx-test", false)
	if err != nil {
		t.Fatal(err)
	}
	c := newFakeClock()
	reg.sleep, reg.now, reg.jitter = c.Sleep, c.Now, func() float64 { return 0 }
	return reg, c
}

// scripted is a handler answering successive requests from a script; past its
// end it repeats the last entry. It counts the requests it served.
type scripted struct {
	mu    sync.Mutex
	steps []func(w http.ResponseWriter, r *http.Request)
	n     int
}

func (s *scripted) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	i := min(s.n, len(s.steps)-1)
	s.n++
	s.mu.Unlock()
	s.steps[i](w, r)
}

func (s *scripted) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.n
}

func status(code int, header ...string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		for i := 0; i+1 < len(header); i += 2 {
			w.Header().Set(header[i], header[i+1])
		}
		w.WriteHeader(code)
	}
}

func serve(t *testing.T, h http.Handler) *httptest.Server {
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

var testHash = MustHash("abababababababababababababababababababababababababababababababab")

func TestRetry_429HonoursRetryAfter(t *testing.T) {
	s := &scripted{steps: []func(http.ResponseWriter, *http.Request){
		status(429, "Retry-After", "7"),
		status(429, "Retry-After", "12"),
		status(200),
	}}
	reg, clock := clientFor(t, serve(t, s))
	ok, err := reg.tagExists("map-x")
	if err != nil || !ok {
		t.Fatalf("tagExists = (%v, %v), want (true, nil)", ok, err)
	}
	if got := s.count(); got != 3 {
		t.Errorf("requests = %d, want 3", got)
	}
	if w := clock.waits(); len(w) != 2 || w[0] != 7*time.Second || w[1] != 12*time.Second {
		t.Errorf("waits = %v, want [7s 12s]", w)
	}
}

func TestRetry_429RetryAfterDate(t *testing.T) {
	var reg *ociRegistry
	s := &scripted{steps: []func(http.ResponseWriter, *http.Request){
		func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", reg.now().Add(20*time.Second).Format(http.TimeFormat))
			w.WriteHeader(429)
		},
		status(200),
	}}
	reg, clock := clientFor(t, serve(t, s))
	if _, err := reg.tagExists("map-x"); err != nil {
		t.Fatal(err)
	}
	if w := clock.waits(); len(w) != 1 || w[0] != 20*time.Second {
		t.Errorf("waits = %v, want [20s]", w)
	}
}

// Without Retry-After a throttled client backs off slowly: starting at the
// throttle base, doubling, capped, and giving up only once its time budget is
// spent, with an error that names the status and the attempts.
func TestRetry_429BackoffAndBudget(t *testing.T) {
	s := &scripted{steps: []func(http.ResponseWriter, *http.Request){
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(429)
			io.WriteString(w, `{"errors":[{"code":"TOOMANYREQUESTS","message":"retry later"}]}`)
		},
	}}
	reg, clock := clientFor(t, serve(t, s))
	_, err := reg.tagExists("map-x")
	var re *RegistryError
	if !errors.As(err, &re) || re.Status != 429 {
		t.Fatalf("err = %v, want a RegistryError with status 429", err)
	}
	// HEAD carries no body; the code comes from GET-style answers. The status
	// and the attempt summary must be there.
	if !strings.Contains(err.Error(), "HTTP 429") || !strings.Contains(err.Error(), "attempts over") {
		t.Errorf("err = %q, want the status and an attempt summary", err)
	}
	w := clock.waits()
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, time.Minute}
	for i, d := range want {
		if i >= len(w) || w[i] != d {
			t.Fatalf("waits = %v, want them to start %v", w, want)
		}
	}
	var total time.Duration
	for _, d := range w {
		total += d
	}
	p := defaultRetryPolicy
	if total > p.throttleBudget || total < p.throttleBudget-p.throttleMax {
		t.Errorf("total throttled wait = %v, want just under the %v budget", total, p.throttleBudget)
	}
	if re.Attempts != len(w)+1 || s.count() != re.Attempts {
		t.Errorf("attempts = %d, requests = %d, waits = %d", re.Attempts, s.count(), len(w))
	}
}

func TestRetry_OCIErrorCodeInFinalError(t *testing.T) {
	s := &scripted{steps: []func(http.ResponseWriter, *http.Request){
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(403)
			io.WriteString(w, `{"errors":[{"code":"DENIED","message":"permission_denied: write_package"}]}`)
		},
	}}
	reg, _ := clientFor(t, serve(t, s))
	err := reg.putManifest("map-x", oneLayerManifest(testHash, 1))
	if err == nil || !strings.Contains(err.Error(), "PUT manifest map-x: HTTP 403 DENIED (permission_denied: write_package)") {
		t.Errorf("err = %v, want the status, OCI code and message", err)
	}
	if s.count() != 1 {
		t.Errorf("requests = %d, want 1 (403 is not retried)", s.count())
	}
}

// Statuses that state a fact are answered at once: no retry, no wait.
func TestRetry_FinalStatusesAreNotRetried(t *testing.T) {
	for _, code := range []int{400, 403, 404, 405, 413, 415, 416, 501} {
		s := &scripted{steps: []func(http.ResponseWriter, *http.Request){status(code)}}
		reg, clock := clientFor(t, serve(t, s))
		reg.getManifest("map-x")
		if s.count() != 1 || len(clock.waits()) != 0 {
			t.Errorf("HTTP %d: requests = %d, waits = %v, want 1 request and no wait", code, s.count(), clock.waits())
		}
	}
}

// A 404 is a cache miss: answered once, immediately, as a miss.
func TestRetry_MissIsFast(t *testing.T) {
	s := &scripted{steps: []func(http.ResponseWriter, *http.Request){status(404)}}
	reg, clock := clientFor(t, serve(t, s))
	ok, err := reg.tagExists("map-x")
	if ok || err != nil {
		t.Fatalf("tagExists = (%v, %v), want (false, nil)", ok, err)
	}
	if _, err := reg.getManifest("map-x"); !isNotExist(err) {
		t.Errorf("getManifest err = %v, want a miss", err)
	}
	if s.count() != 2 || len(clock.waits()) != 0 {
		t.Errorf("requests = %d, waits = %v, want 2 requests and no wait", s.count(), clock.waits())
	}
}

func TestRetry_AttemptLimitsPerClass(t *testing.T) {
	p := defaultRetryPolicy
	for _, tc := range []struct {
		code     int
		attempts int
	}{
		{502, p.transientAttempts},
		{504, p.transientAttempts},
		{408, p.transientAttempts},
		{500, p.serverErrorAttempts},
	} {
		s := &scripted{steps: []func(http.ResponseWriter, *http.Request){status(tc.code)}}
		reg, clock := clientFor(t, serve(t, s))
		_, err := reg.tagExists("map-x")
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("HTTP %d", tc.code)) {
			t.Errorf("HTTP %d: err = %v", tc.code, err)
		}
		if s.count() != tc.attempts {
			t.Errorf("HTTP %d: requests = %d, want %d", tc.code, s.count(), tc.attempts)
		}
		// Equal jitter with jitter 0: half of base·2^(n-1).
		w := clock.waits()
		if len(w) == 0 || w[0] != p.transientBase/2 {
			t.Errorf("HTTP %d: waits = %v, want the first to be %v", tc.code, w, p.transientBase/2)
		}
	}
}

func TestRetry_TransientThenSuccess(t *testing.T) {
	s := &scripted{steps: []func(http.ResponseWriter, *http.Request){status(502), status(503), status(504), status(200)}}
	reg, _ := clientFor(t, serve(t, s))
	if ok, err := reg.tagExists("map-x"); err != nil || !ok {
		t.Fatalf("tagExists = (%v, %v)", ok, err)
	}
	if s.count() != 4 {
		t.Errorf("requests = %d, want 4", s.count())
	}
}

// hangUp closes the connection without answering; with reset it sends a TCP
// RST instead of a clean close.
func hangUp(reset bool) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			panic(err)
		}
		if tc, ok := conn.(*net.TCPConn); ok && reset {
			tc.SetLinger(0)
		}
		conn.Close()
	}
}

func TestRetry_ConnectionDropsAreRetried(t *testing.T) {
	for _, reset := range []bool{false, true} {
		s := &scripted{steps: []func(http.ResponseWriter, *http.Request){hangUp(reset), hangUp(reset), status(200)}}
		reg, _ := clientFor(t, serve(t, s))
		if ok, err := reg.tagExists("map-x"); err != nil || !ok {
			t.Errorf("reset=%v: tagExists = (%v, %v), want (true, nil)", reset, ok, err)
		}
		if s.count() != 3 {
			t.Errorf("reset=%v: requests = %d, want 3", reset, s.count())
		}
	}
}

func TestRetry_ConnectionRefusedIsBounded(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close() // nothing listens there any more
	reg, err := parseRegistry("http://"+addr+"/glbx-test", false)
	if err != nil {
		t.Fatal(err)
	}
	c := newFakeClock()
	reg.sleep, reg.now, reg.jitter = c.Sleep, c.Now, func() float64 { return 0 }
	_, err = reg.tagExists("map-x")
	var re *RegistryError
	if !errors.As(err, &re) || !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("err = %v, want a RegistryError wrapping ECONNREFUSED", err)
	}
	if re.Attempts != defaultRetryPolicy.refusedAttempts {
		t.Errorf("attempts = %d, want %d", re.Attempts, defaultRetryPolicy.refusedAttempts)
	}
}

func TestRetry_ClassifyErr(t *testing.T) {
	timeoutErr := &net.OpError{Op: "dial", Err: os.ErrDeadlineExceeded}
	for _, tc := range []struct {
		name   string
		err    error
		inBody bool
		want   retryClass
	}{
		{"canceled", context.Canceled, false, noRetry},
		{"refused", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, false, classRefused},
		{"reset", &net.OpError{Op: "read", Err: syscall.ECONNRESET}, false, classTransient},
		{"unexpected EOF", io.ErrUnexpectedEOF, true, classTransient},
		{"timeout", timeoutErr, false, classTransient},
		{"dns not found", &net.DNSError{Err: "no such host", Name: "x", IsNotFound: true}, false, noRetry},
		{"dns temporary", &net.DNSError{Err: "server misbehaving", Name: "x", IsTemporary: true}, false, classTransient},
		{"goaway", errors.New("http2: server sent GOAWAY and closed the connection"), false, classTransient},
		{"client timeout request", errors.New("net/http: request canceled (Client.Timeout exceeded while awaiting headers)"), false, noRetry},
		{"client timeout body", errors.New("context deadline exceeded (Client.Timeout exceeded while reading body)"), true, classTransient},
		{"tls", errors.New("tls: failed to verify certificate: x509: certificate signed by unknown authority"), false, noRetry},
	} {
		if got := classifyErr(tc.err, tc.inBody); got != tc.want {
			t.Errorf("%s: class = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A request that is not throttled itself still waits out a cooldown another
// request triggered, so one 429 holds back the whole client.
func TestRetry_CooldownIsShared(t *testing.T) {
	var seen atomic.Int64
	var reg *ociRegistry
	srv := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(reg.now().UnixNano())
		w.WriteHeader(200)
	}))
	reg, clock := clientFor(t, srv)
	start := clock.Now()
	reg.extendCooldown(30 * time.Second) // as a throttled sibling request would
	if _, err := reg.tagExists("map-x"); err != nil {
		t.Fatal(err)
	}
	if at := time.Unix(0, seen.Load()); at.Before(start.Add(30 * time.Second)) {
		t.Errorf("request sent at +%v, want it held back until the 30s cooldown passed", at.Sub(start))
	}
}

// The token endpoint is retried like any request, and a token is redeemed once
// per 401: a second 401 is returned, not looped on.
func TestRetry_AuthTokenEndpointAndSecond401(t *testing.T) {
	var tokenCalls, resourceCalls atomic.Int32
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if tokenCalls.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		io.WriteString(w, `{"token":"t"}`)
	})
	mux.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		resourceCalls.Add(1)
		w.Header().Set("WWW-Authenticate", `Bearer realm="`+srvURL+`/token",service="x"`)
		w.WriteHeader(401)
	})
	srv := serve(t, mux)
	srvURL = srv.URL
	reg, _ := clientFor(t, srv)
	_, err := reg.tagExists("map-x")
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Errorf("err = %v, want the second 401", err)
	}
	if tokenCalls.Load() != 2 || resourceCalls.Load() != 2 {
		t.Errorf("token calls = %d, resource calls = %d, want 2 and 2", tokenCalls.Load(), resourceCalls.Load())
	}
}

// An upload whose session is gone by the time of the PUT (404) is reopened
// with a new POST instead of failing.
func TestRetry_LostUploadSessionIsReopened(t *testing.T) {
	fake := newFakeOCIRegistry()
	var puts atomic.Int32
	mux := http.NewServeMux()
	mux.Handle("/v2/", fake)
	mux.HandleFunc("/upload/", func(w http.ResponseWriter, r *http.Request) {
		if puts.Add(1) == 1 {
			w.WriteHeader(404)
			io.WriteString(w, `{"errors":[{"code":"BLOB_UPLOAD_UNKNOWN"}]}`)
			return
		}
		fake.uploadHandler(w, r)
	})
	reg, _ := clientFor(t, serve(t, mux))
	data := []byte("payload")
	h := hashBytes(data)
	if err := reg.putBlob(h, data); err != nil {
		t.Fatalf("putBlob: %v", err)
	}
	if puts.Load() != 2 || fake.nextID != 2 {
		t.Errorf("PUTs = %d, sessions = %d, want 2 and 2", puts.Load(), fake.nextID)
	}
	if !bytes.Equal(fake.blobs[digestRef(h)], data) {
		t.Errorf("blob not stored")
	}
}

func hashBytes(b []byte) Hash { return HashBytes(b) }

// truncated answers 200 with the full Content-Length but sends only the first
// n bytes before hanging up, as a connection lost mid-download does.
func truncated(data []byte, n int) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) {
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			panic(err)
		}
		fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nContent-Length: %d\r\n\r\n", len(data))
		buf.Write(data[:n])
		buf.Flush()
		conn.Close()
	}
}

// A blob download that breaks mid-stream resumes from the byte it reached:
// with a Range request where the server supports it, and by skipping forward
// where it ignores the Range and resends everything.
func TestRetry_BlobDownloadResumes(t *testing.T) {
	data := bytes.Repeat([]byte("0123456789abcdef"), 4096) // 64 KiB
	for _, honourRange := range []bool{true, false} {
		var ranges []string
		var mu sync.Mutex
		full := func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			ranges = append(ranges, r.Header.Get("Range"))
			mu.Unlock()
			if honourRange {
				http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
				return
			}
			w.Write(data)
		}
		s := &scripted{steps: []func(http.ResponseWriter, *http.Request){truncated(data, 10000), truncated(data, 30000), full}}
		reg, _ := clientFor(t, serve(t, s))
		rc, err := reg.getBlob(testHash)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("honourRange=%v: read %d bytes, err %v; want the intact %d bytes", honourRange, len(got), err, len(data))
		}
		if s.count() != 3 {
			t.Errorf("honourRange=%v: requests = %d, want 3", honourRange, s.count())
		}
		if len(ranges) != 1 || !strings.HasPrefix(ranges[0], "bytes=") || ranges[0] == "bytes=0-" {
			t.Errorf("honourRange=%v: Range headers = %q, want one resume from a non-zero offset", honourRange, ranges)
		}
	}
}

// A download that keeps breaking gives up after the transient budget with an
// error saying where it stopped.
func TestRetry_BlobDownloadGivesUp(t *testing.T) {
	data := bytes.Repeat([]byte("x"), 50000)
	s := &scripted{steps: []func(http.ResponseWriter, *http.Request){truncated(data, 100)}}
	reg, _ := clientFor(t, serve(t, s))
	rc, err := reg.getBlob(testHash)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.ReadAll(rc)
	rc.Close()
	if err == nil || !strings.Contains(err.Error(), "reading at byte") {
		t.Errorf("err = %v, want a read failure naming the offset", err)
	}
	if s.count() != defaultRetryPolicy.transientAttempts {
		t.Errorf("requests = %d, want %d", s.count(), defaultRetryPolicy.transientAttempts)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		in   string
		want time.Duration
		ok   bool
	}{
		{"", 0, false},
		{"30", 30 * time.Second, true},
		{"-1", 0, false},
		{now.Add(90 * time.Second).Format(http.TimeFormat), 90 * time.Second, true},
		{now.Add(-time.Hour).Format(http.TimeFormat), 0, true},
		{"soon", 0, false},
	} {
		got, ok := parseRetryAfter(tc.in, now)
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseRetryAfter(%q) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
