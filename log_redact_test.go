package stealth

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

const keySentinel = "KEY-SENTINEL-123"

// syncBuf lets the slog handler and the test read one buffer safely.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// captureLogs routes the default slog logger to a buffer at debug level and
// returns it. Assertions run on the WHOLE log text, never on one attribute.
func captureLogs(t *testing.T) *syncBuf {
	t.Helper()
	buf := &syncBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return buf
}

func assertNoKey(t *testing.T, buf *syncBuf) {
	t.Helper()
	got := buf.String()
	if got == "" {
		t.Fatal("no log output captured: the test is not exercising the logging site")
	}
	if strings.Contains(got, keySentinel) {
		t.Fatalf("log output leaks the key:\n%s", got)
	}
}

// keyURLError is what net/http returns on a transport failure: *url.Error
// holding the full request URL, wrapping a retryable *net.OpError.
func keyURLError() error {
	return &url.Error{
		Op:  "Get",
		URL: "https://api.example.test/v1/" + keySentinel + "/search?api_key=" + keySentinel,
		Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
	}
}

func TestLoggingMiddleware_ErrorOmitsKeyInURL(t *testing.T) {
	buf := captureLogs(t)
	fail := LoggingMiddleware(func(*Request) (*Response, error) { return nil, keyURLError() })
	_, _ = fail(&Request{Method: "GET", URL: "https://api.example.test/x"})
	assertNoKey(t, buf)
}

func TestRetryDo_LogOmitsKeyInError(t *testing.T) {
	buf := captureLogs(t)
	rc := RetryConfig{MaxRetries: 1, InitialWait: time.Millisecond, MaxWait: time.Millisecond, Multiplier: 1}
	_, err := RetryDo(context.Background(), rc, func() (int, error) { return 0, keyURLError() })
	if err == nil {
		t.Fatal("expected the retry budget to be exhausted")
	}
	assertNoKey(t, buf)
}

// urlErrBackend fails every request with a URL-bearing transport error and
// every SetProxy with a URL-bearing parse error.
type urlErrBackend struct{ setProxyErr error }

func (b *urlErrBackend) Do(*Request) (*Response, error) { return nil, keyURLError() }
func (b *urlErrBackend) SetProxy(string) error          { return b.setProxyErr }
func (b *urlErrBackend) GetCookieValue(_, _ string) string {
	return ""
}

func newURLErrClient(t *testing.T, b *urlErrBackend, proxies ...string) *BrowserClient {
	t.Helper()
	bc, err := NewClient(WithoutSSRFGuard(),
		WithBackend(func(BackendConfig) (HTTPDoer, error) { return b, nil }),
		WithProxyPool(&mockPool{proxies: proxies}),
		WithRetryOnBlock(2),
	)
	if err != nil {
		t.Fatal(err)
	}
	return bc
}

func TestClientDo_ProxyRetryLogOmitsKeyInError(t *testing.T) {
	buf := captureLogs(t)
	bc := newURLErrClient(t, &urlErrBackend{}, "proxy1", "proxy2", "proxy3")
	_, _, _, _ = bc.Do("GET", "https://api.example.test/x", nil, nil)
	assertNoKey(t, buf)
}

func TestClientDo_SetProxyFailureLogOmitsKey(t *testing.T) {
	buf := captureLogs(t)
	badProxy := "http://user:pw@proxy.example.test/" + keySentinel + "%zz"
	perr := parseErr(t, badProxy)
	bc := newURLErrClient(t, &urlErrBackend{setProxyErr: perr}, badProxy)
	_, _, _, _ = bc.Do("GET", "https://api.example.test/x", nil, nil)
	assertNoKey(t, buf)
}

func TestClientDo_SSRFParseErrorOmitsKey(t *testing.T) {
	bc, err := NewClient(WithBackend(func(BackendConfig) (HTTPDoer, error) { return &urlErrBackend{}, nil }))
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = bc.Do("GET", "https://api.example.test/"+keySentinel+"%zz", nil, nil)
	if err == nil {
		t.Fatal("expected an error for an unparseable URL")
	}
	if strings.Contains(err.Error(), keySentinel) {
		t.Fatalf("returned error leaks the key: %v", err)
	}
}

// closedKeyServerURL returns the URL of a server that has been shut down, with
// the key as a path segment, so every request to it fails at dial time.
func closedKeyServerURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.NotFoundHandler())
	u := srv.URL
	srv.Close()
	return u + "/" + keySentinel
}

func TestSiteIntel_AnalyzeFailureLogOmitsKey(t *testing.T) {
	buf := captureLogs(t)
	si := NewSiteIntel(NewOxBrowserClient(closedKeyServerURL(t)))
	if _, err := si.Get("https://target.example.test/page"); err == nil {
		t.Fatal("expected analyze to fail against a closed server")
	}
	assertNoKey(t, buf)
}

func TestSmartFetchMiddleware_OxFailureLogOmitsKey(t *testing.T) {
	buf := captureLogs(t)
	base := func(*Request) (*Response, error) {
		return &Response{
			Body:       []byte(`<script src="/cdn-cgi/challenge-platform/x.js"></script>`),
			StatusCode: 503,
			Headers:    map[string]string{"server": "cloudflare"},
		}, nil
	}
	handler := SmartFetchMiddleware(NewOxBrowserClient(closedKeyServerURL(t)))(base)
	_, _ = handler(&Request{Method: "GET", URL: "https://example.com"})
	if !strings.Contains(buf.String(), "ox-browser failed") {
		t.Fatalf("the ox-browser failure warning was not logged:\n%s", buf.String())
	}
	assertNoKey(t, buf)
}

func TestOxAuthTransport_RejectedBaseURLLogOmitsKey(t *testing.T) {
	t.Setenv("INTERNAL_SERVICE_SECRET", "fake-secret")
	buf := captureLogs(t)
	// svcauth rejects a non-http(s) scheme and echoes the whole URL in its error.
	NewOxBrowserClient("ftp://ox.example.test/" + keySentinel)
	if !strings.Contains(buf.String(), "cannot scope internal-secret transport") {
		t.Fatalf("the svcauth warning was not logged:\n%s", buf.String())
	}
	assertNoKey(t, buf)
}

// parseErr returns the *url.Error url.Parse produces for raw, which must not parse.
func parseErr(t *testing.T, raw string) error {
	t.Helper()
	u, err := url.Parse(raw)
	if err == nil {
		t.Fatalf("fixture must be an unparseable URL, parsed as %v", u)
	}
	return err
}
