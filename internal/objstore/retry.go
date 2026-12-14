package objstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gardenlinux/glbx/internal/log"
)

// Registry requests are retried here, in the one place every OCI call passes
// through, and only for answers that say "try again later": throttling (429,
// 503), gateway and timeout hiccups (408, 502, 504), sporadic 500s, and
// transport failures such as a reset connection or a truncated response. An
// answer that states a fact — 404 (a miss), 400 (invalid content), 401 after a
// fresh token, 403 (no permission), 405/413/415/416/501 (unsupported) — is
// returned at once, so a cache miss stays fast and a misconfiguration fails
// fast.
//
// Every request the store sends is safe to repeat: HEAD and GET only read, a
// PUT carries content-addressed bytes (a blob by digest, a manifest under a tag
// whose content is fixed), and a repeated upload POST only leaves an unused
// session the registry expires.

// retryClass groups failures that share a retry budget.
type retryClass int

const (
	noRetry retryClass = iota
	// classThrottle: the registry asks us to slow down (429, 503). Retried
	// slowly, honouring Retry-After, for up to throttleBudget, and every request
	// of this client waits out the same cooldown.
	classThrottle
	// classTransient: a gateway or transport hiccup (408, 502, 504, reset or
	// truncated connections, timeouts). Retried a few times with short backoff.
	classTransient
	// classServerError: HTTP 500, which may be a real server bug, so it gets
	// fewer attempts than a gateway error.
	classServerError
	// classRefused: connection refused, which is a restarting registry or a
	// wrong address; a few attempts tell the two apart.
	classRefused
)

// retryPolicy holds the backoff parameters. defaultRetryPolicy is used outside
// tests.
type retryPolicy struct {
	throttleBase   time.Duration // first wait after a throttle without Retry-After
	throttleMax    time.Duration // cap of the doubling throttle wait
	throttleBudget time.Duration // total time an operation may spend throttled
	retryAfterMax  time.Duration // cap on a server-supplied Retry-After

	transientBase time.Duration // first wait after a transient failure
	transientMax  time.Duration // cap of the doubling transient wait

	transientAttempts   int // attempts for classTransient
	serverErrorAttempts int // attempts for classServerError
	refusedAttempts     int // attempts for classRefused
	uploadRestarts      int // times a lost upload session is reopened
}

var defaultRetryPolicy = retryPolicy{
	throttleBase:   5 * time.Second,
	throttleMax:    time.Minute,
	throttleBudget: 10 * time.Minute,
	retryAfterMax:  5 * time.Minute,

	transientBase: time.Second,
	transientMax:  30 * time.Second,

	transientAttempts:   5,
	serverErrorAttempts: 3,
	refusedAttempts:     3,
	uploadRestarts:      2,
}

// maxAttempts is the attempt limit of a count-bounded class. classThrottle is
// bounded by time (throttleBudget) instead.
func (p retryPolicy) maxAttempts(c retryClass) int {
	switch c {
	case classTransient:
		return p.transientAttempts
	case classServerError:
		return p.serverErrorAttempts
	case classRefused:
		return p.refusedAttempts
	}
	return 1
}

// classifyStatus maps a response status to its retry class.
func classifyStatus(code int) retryClass {
	switch code {
	case http.StatusTooManyRequests, http.StatusServiceUnavailable:
		return classThrottle
	case http.StatusRequestTimeout, http.StatusBadGateway, http.StatusGatewayTimeout:
		return classTransient
	case http.StatusInternalServerError:
		return classServerError
	}
	return noRetry
}

// classifyErr maps a transport or body-read error to its retry class. inBody
// marks an error while reading a response body that the caller can resume from
// where it stopped: there the client's overall timeout is retryable too, since
// resuming does not repeat the bytes already read. For a whole request that
// timeout is not retried, as a repeat would only wait the full timeout again.
func classifyErr(err error, inBody bool) retryClass {
	if err == nil {
		return noRetry
	}
	if errors.Is(err, context.Canceled) {
		return noRetry
	}
	msg := err.Error()
	if strings.Contains(msg, "Client.Timeout exceeded") {
		if inBody {
			return classTransient
		}
		return noRetry
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return classRefused
	}
	if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNABORTED) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) {
		return classTransient
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		if dnsErr.IsTimeout || dnsErr.IsTemporary {
			return classTransient
		}
		return noRetry // the name does not exist
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return classTransient
	}
	// HTTP/2 connection and stream failures surface as unexported net/http
	// types, so they can only be recognised by their text.
	for _, s := range []string{
		"http2: server sent GOAWAY",
		"http2: client connection lost",
		"stream error",
		"connection reset by peer",
		"server closed idle connection",
	} {
		if strings.Contains(msg, s) {
			return classTransient
		}
	}
	return noRetry
}

// parseRetryAfter reads a Retry-After header, given either as seconds or as an
// HTTP date. ok is false when the header is absent or unparsable.
func parseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs < 0 {
			return 0, false
		}
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		d := t.Sub(now)
		if d < 0 {
			d = 0
		}
		return d, true
	}
	return 0, false
}

// backoff returns the wait before retry number n (1-based) of class c.
// Throttle waits never drop below the doubling schedule (jitter only adds), so
// a throttled client stays slow; transient waits use "equal jitter" (half fixed,
// half random) to spread out clients that failed together.
func (r *ociRegistry) backoff(c retryClass, n int, resp *http.Response) time.Duration {
	p := r.policy
	if c == classThrottle {
		if resp != nil {
			if d, ok := parseRetryAfter(resp.Header.Get("Retry-After"), r.now()); ok {
				d = min(d, p.retryAfterMax)
				return d + time.Duration(r.jitter()*float64(d)/10)
			}
		}
		d := doubling(p.throttleBase, p.throttleMax, n)
		return d + time.Duration(r.jitter()*float64(d)/4)
	}
	d := doubling(p.transientBase, p.transientMax, n)
	return d/2 + time.Duration(r.jitter()*float64(d)/2)
}

// doubling is base·2^(n-1), capped at limit.
func doubling(base, limit time.Duration, n int) time.Duration {
	d := base
	for i := 1; i < n && d < limit; i++ {
		d *= 2
	}
	return min(d, limit)
}

// waitCooldown blocks until the client-wide throttle cooldown has passed, so a
// 429 seen by one request also holds back every other request of this client
// instead of letting them keep the registry throttling all of them.
func (r *ociRegistry) waitCooldown() {
	for {
		r.mu.Lock()
		until := r.cooldownUntil
		r.mu.Unlock()
		d := until.Sub(r.now())
		if d <= 0 {
			return
		}
		r.sleep(d)
	}
}

// extendCooldown pushes the client-wide cooldown out to at least now+d.
func (r *ociRegistry) extendCooldown(d time.Duration) {
	until := r.now().Add(d)
	r.mu.Lock()
	if until.After(r.cooldownUntil) {
		r.cooldownUntil = until
	}
	r.mu.Unlock()
}

// retryState tracks one operation's attempts across classes.
type retryState struct {
	r         *ociRegistry
	op        string
	start     time.Time
	attempts  int                // requests sent so far
	failures  map[retryClass]int // failed attempts per count-bounded class
	throttled time.Duration      // time spent waiting on throttling
}

func (r *ociRegistry) newRetryState(op string) *retryState {
	return &retryState{r: r, op: op, start: r.now(), failures: map[retryClass]int{}}
}

// next decides whether to retry after a failure of class c (with the response
// that carried it, if any) and, if so, sleeps the backoff. what describes the
// failure for the log.
func (s *retryState) next(c retryClass, resp *http.Response, what string) bool {
	if c == noRetry {
		return false
	}
	p := s.r.policy
	if c == classThrottle {
		s.failures[c]++
		d := s.r.backoff(c, s.failures[c], resp)
		if s.throttled+d > p.throttleBudget {
			return false
		}
		s.throttled += d
		s.r.extendCooldown(d)
		s.r.logRetry(s.op, what, d, s.attempts)
		s.r.waitCooldown()
		return true
	}
	s.failures[c]++
	if s.failures[c] >= p.maxAttempts(c) {
		return false
	}
	d := s.r.backoff(c, s.failures[c], resp)
	s.r.logRetry(s.op, what, d, s.attempts)
	s.r.sleep(d)
	return true
}

// summary is the " (after N attempts over D)" suffix of a final error, empty
// when the first attempt was the only one.
func (s *retryState) summary() string {
	if s.attempts <= 1 {
		return ""
	}
	return fmt.Sprintf(" (after %d attempts over %s)", s.attempts, s.r.now().Sub(s.start).Round(time.Second))
}

// RegistryError is a failed registry operation: the operation, the HTTP status
// (0 for a transport failure) with the OCI error code and message the
// registry sent, if any, and how hard it was retried.
type RegistryError struct {
	Op       string
	Status   int
	Code     string // OCI error code, e.g. TOOMANYREQUESTS, DENIED
	Message  string // OCI error message
	Err      error  // transport failure, when Status is 0
	Attempts int
	Elapsed  time.Duration
}

func (e *RegistryError) Error() string {
	var b strings.Builder
	b.WriteString(e.Op)
	b.WriteString(": ")
	if e.Status == 0 {
		b.WriteString(e.Err.Error())
	} else {
		fmt.Fprintf(&b, "HTTP %d", e.Status)
		if e.Code != "" {
			fmt.Fprintf(&b, " %s", e.Code)
		}
		if e.Message != "" {
			fmt.Fprintf(&b, " (%s)", e.Message)
		}
	}
	if e.Attempts > 1 {
		fmt.Fprintf(&b, " (after %d attempts over %s)", e.Attempts, e.Elapsed.Round(time.Second))
	}
	return b.String()
}

func (e *RegistryError) Unwrap() error { return e.Err }

// statusError builds the error for an unexpected response and closes its body.
// The OCI error document ({"errors":[{"code":…,"message":…}]}) is read from at
// most 4 KiB of the body.
func (r *ociRegistry) statusError(op string, resp *reply) error {
	e := &RegistryError{Op: op, Status: resp.StatusCode, Attempts: resp.attempts, Elapsed: resp.elapsed}
	if resp.Body != nil {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()
		var doc struct {
			Errors []struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"errors"`
		}
		if json.Unmarshal(data, &doc) == nil && len(doc.Errors) > 0 {
			e.Code = doc.Errors[0].Code
			e.Message = doc.Errors[0].Message
		}
	}
	return e
}

// registryLogger receives retry warnings; nil drops them. It is process-wide
// because the store has no context to carry a logger.
var registryLogger atomic.Pointer[log.Logger]

// SetLogger routes registry retry warnings to l (nil silences them).
func SetLogger(l *log.Logger) { registryLogger.Store(l) }

func (r *ociRegistry) logRetry(op, what string, wait time.Duration, attempt int) {
	if l := registryLogger.Load(); l != nil {
		l.Warn("registry: %s: %s; retrying in %s (attempt %d)", op, what, wait.Round(100*time.Millisecond), attempt+1)
	}
}

// drain discards (a bounded amount of) a response body before closing it, so
// the connection can be reused for the retry.
func drain(resp *http.Response) {
	if resp != nil && resp.Body != nil {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
	}
}

// defaultSleep and defaultNow are the clock new clients use; the package tests
// swap in a fake clock so retries do not slow them down.
var (
	defaultSleep = time.Sleep
	defaultNow   = time.Now
)

// realJitter is the default jitter source: uniform in [0, 1).
func realJitter() float64 { return rand.Float64() }
