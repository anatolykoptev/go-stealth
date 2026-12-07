package stealth

import (
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// stdClientRef is the indirection atomic.Pointer needs for the stdlib client.
// A client is immutable after construction; a proxy change swaps the reference
// rather than mutating its transport under in-flight requests.
type stdClientRef struct {
	client *http.Client
}

// stdDoer wraps net/http as an HTTPDoer. No TLS fingerprinting —
// useful for testing and CGO-free environments.
type stdDoer struct {
	client atomic.Pointer[stdClientRef]
	jar    http.CookieJar

	// proxyMu guards proxy and serialises SetProxy. proxy is the last value
	// whose client was published ("" = direct), so an unchanged SetProxy can be
	// skipped.
	proxyMu sync.Mutex
	proxy   string

	// cfg is the immutable input needed to build a replacement client on a
	// proxy change.
	cfg BackendConfig

	// maxBody bounds the decoded response body (0 = unbounded); see
	// BackendConfig.MaxBodyBytes.
	maxBody int64
}

func (s *stdDoer) currentClient() *http.Client {
	return s.client.Load().client
}

// newStdHTTPClient builds a client with cfg and proxyURL. The stdlib transport
// is not safe to reconfigure concurrently, so every proxy value gets its own
// client and transport.
func newStdHTTPClient(cfg BackendConfig, proxyURL string, jar http.CookieJar) (*http.Client, error) {
	// IdleConnTimeout bounds connections that return to a superseded client's
	// pool after SetProxy swapped it out (in-flight requests finish on the
	// client they started with); nothing else closes them. 90s is
	// http.DefaultTransport's value.
	transport := &http.Transport{IdleConnTimeout: 90 * time.Second} //nolint:mnd // net/http default
	if cfg.InsecureSkipVerify {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	if cfg.DialControl != nil {
		// Connect-time SSRF guard on the resolved address (rebind-proof).
		transport.DialContext = (&net.Dialer{
			Control:   adaptControl(cfg.DialControl),
			Timeout:   30 * time.Second, //nolint:mnd // net/http default dial timeout
			KeepAlive: 30 * time.Second, //nolint:mnd // net/http default keepalive
		}).DialContext
	}
	if proxyURL != "" {
		u, err := url.Parse(proxyURL)
		if err != nil {
			return nil, fmt.Errorf("invalid proxy URL: %w", err)
		}
		transport.Proxy = http.ProxyURL(u)
	}

	client := &http.Client{
		Jar:       jar,
		Transport: transport,
		Timeout:   time.Duration(cfg.TimeoutSeconds) * time.Second,
	}
	switch {
	case !cfg.FollowRedirects:
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		}
	case cfg.RedirectGuard != nil:
		// Per-hop SSRF guard. The closure re-owns the redirect hop cap that
		// overriding CheckRedirect drops from net/http.
		client.CheckRedirect = cfg.RedirectGuard
	}
	return client, nil
}

// newStdBackend creates an HTTPDoer backed by standard net/http.
func newStdBackend(cfg BackendConfig) (HTTPDoer, error) {
	jar := cfg.CookieJar
	if jar == nil {
		jar, _ = cookiejar.New(nil)
	}
	client, err := newStdHTTPClient(cfg, cfg.ProxyURL, jar)
	if err != nil {
		return nil, err
	}
	d := &stdDoer{jar: jar, proxy: cfg.ProxyURL, cfg: cfg, maxBody: cfg.MaxBodyBytes}
	d.client.Store(&stdClientRef{client: client})
	return d, nil
}

func (s *stdDoer) Do(req *Request) (*Response, error) {
	httpReq, err := http.NewRequest(req.Method, req.URL, req.Body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}

	for k, v := range req.Headers {
		httpReq.Header.Set(k, v)
	}
	// HeaderOrder is ignored — net/http doesn't support header ordering.

	client := s.currentClient()
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("http request: %w", err)
	}
	defer resp.Body.Close()

	// Closing an unread body (deferred above) drops the connection instead of
	// draining it, so an oversized body stops costing bytes at the limit.
	rawData, err := readAllLimit(resp.Body, wireLimit(s.maxBody, resp.Header.Get("Content-Encoding")))
	if err != nil {
		return &Response{StatusCode: resp.StatusCode}, fmt.Errorf("read body: %w", err)
	}

	respHeaders := make(map[string]string, len(resp.Header))
	for k, v := range resp.Header {
		lk := strings.ToLower(k)
		if lk == "set-cookie" {
			respHeaders["set-cookie"] = strings.Join(v, "\n")
		} else if len(v) > 0 {
			respHeaders[lk] = v[0]
		}
	}

	data, err := decodeBody(rawData, respHeaders["content-encoding"], s.maxBody)
	if err != nil {
		return &Response{StatusCode: resp.StatusCode}, fmt.Errorf("decompress body: %w", err)
	}

	return &Response{Body: data, Headers: respHeaders, StatusCode: resp.StatusCode}, nil
}

// Close releases the transport's idle connections. newStdBackend's transport
// has no idle timeout, so without this a discarded client keeps them open
// indefinitely. A connection serving a request is left to finish; a Do after
// Close opens new connections that nothing closes; Close must not run
// concurrently with Do or SetProxy (a client published after Close is never closed).
func (s *stdDoer) Close() error {
	s.currentClient().CloseIdleConnections()
	return nil
}

// CloseIdleConnections closes the transport's idle connections only.
func (s *stdDoer) CloseIdleConnections() {
	s.currentClient().CloseIdleConnections()
}

// SetProxy switches the proxy by building and publishing a whole replacement
// client, the same mechanism the tls-client backend uses. In-flight requests
// finish on the client they started with; new requests use the replacement.
// A failed build keeps the previous client and proxy.
func (s *stdDoer) SetProxy(proxyURL string) error {
	s.proxyMu.Lock()
	defer s.proxyMu.Unlock()
	if proxyURL == s.proxy {
		return nil
	}
	next, err := newStdHTTPClient(s.cfg, proxyURL, s.jar)
	if err != nil {
		return err
	}
	previous := s.client.Load()
	s.client.Store(&stdClientRef{client: next})
	s.proxy = proxyURL
	previous.client.CloseIdleConnections()
	return nil
}

func (s *stdDoer) GetCookieValue(rawURL, name string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	for _, c := range s.jar.Cookies(u) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}
