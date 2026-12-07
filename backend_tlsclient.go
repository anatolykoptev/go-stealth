package stealth

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"

	fhttp "github.com/bogdanfinn/fhttp"
	"github.com/bogdanfinn/fhttp/http2"
	tls_client "github.com/bogdanfinn/tls-client"
	"github.com/bogdanfinn/tls-client/profiles"
)

// tlsHTTPClientFactory has the signature of tls_client.NewHttpClient.
type tlsHTTPClientFactory func(logger tls_client.Logger, options ...tls_client.HttpClientOption) (tls_client.HttpClient, error)

// tlsClientRef is the indirection atomic.Pointer needs for the interface-held
// tls client. A client is immutable after construction; a proxy change swaps
// the reference rather than mutating the client under in-flight requests.
type tlsClientRef struct {
	client tls_client.HttpClient
}

// tlsClientDoer wraps bogdanfinn/tls-client as an HTTPDoer.
type tlsClientDoer struct {
	client atomic.Pointer[tlsClientRef]

	// proxyMu guards proxy and serialises SetProxy. proxy is the last value
	// whose client was published ("" = direct), so an unchanged SetProxy can be
	// skipped.
	proxyMu sync.Mutex
	proxy   string

	// cfg, jar and newClient are the immutable inputs needed to build a
	// replacement client on a proxy change. jar is always the same object, so
	// cookies survive the swap.
	cfg       BackendConfig
	jar       fhttp.CookieJar
	newClient tlsHTTPClientFactory

	// maxBody bounds the decoded response body (0 = unbounded); see
	// BackendConfig.MaxBodyBytes.
	maxBody int64
}

func (t *tlsClientDoer) currentClient() tls_client.HttpClient {
	return t.client.Load().client
}

// tlsClientOptions builds the client options shared by the initial client and
// every replacement built for a proxy change. jar is constructed once by
// newTLSClientBackend and passed unchanged to every client.
func tlsClientOptions(cfg BackendConfig, proxyURL string, jar fhttp.CookieJar) ([]tls_client.HttpClientOption, error) {
	profile, err := mapTLSProfile(cfg.Profile)
	if err != nil {
		return nil, err
	}
	if cfg.FetchMode {
		profile = withFetchPriority(profile)
	}
	// Chrome shuffles its TLS extension order on every connection (since 106),
	// so a real Chrome never repeats one JA3 across connections. tls-client's
	// Chrome profiles ship a fixed order (the profile's RandomExtensionOrder
	// flag is not honoured), and its client-level shuffle option is biased
	// (see extension_order.go), so the profile carries our own shuffle.
	if randomizesExtensionOrder(cfg.Profile) {
		profile = withUniformExtensionOrder(profile)
	}

	opts := []tls_client.HttpClientOption{
		tls_client.WithTimeoutSeconds(cfg.TimeoutSeconds),
		tls_client.WithClientProfile(profile),
		tls_client.WithCookieJar(jar),
	}
	if cfg.InsecureSkipVerify {
		opts = append(opts, tls_client.WithInsecureSkipVerify())
	}
	if cfg.DialControl != nil {
		// Connect-time SSRF guard on the resolved address. tls-client dials
		// the DIRECT target through this net.Dialer (connect.go directDialer),
		// so Control fires per redirect hop on the direct path — rebind-proof.
		// On a PROXIED client the dialer targets the proxy, so this sees only
		// the proxy address; RedirectGuard + the pre-request guard cover that.
		opts = append(opts, tls_client.WithDialer(net.Dialer{Control: adaptControl(cfg.DialControl)}))
	}
	switch {
	case !cfg.FollowRedirects:
		opts = append(opts, tls_client.WithNotFollowRedirects())
	case cfg.RedirectGuard != nil:
		// Per-hop SSRF guard. tls-client's hook is fhttp-typed; the adapter
		// keeps bogdanfinn/fhttp out of go-stealth's public option signatures.
		opts = append(opts, tls_client.WithCustomRedirectFunc(adaptRedirect(cfg.RedirectGuard)))
	}
	if proxyURL != "" {
		opts = append(opts, tls_client.WithProxyUrl(proxyURL))
	}

	// Chrome 133's pinned tls-client profile advertises h3 in ALPN and ALPS
	// (profiles.Chrome_133, internal_browser_profiles.go:655-659/637-639), but
	// real Chrome 133 on a cold connection — no prior Alt-Svc — advertises only
	// h2 + http/1.1; h3 is discovered via Alt-Svc on later visits. The other
	// Chrome profiles (131/144/146) already omit h3. WithDisableHttp3 strips h3
	// from both the ALPN and ALPS extensions in the ClientHello
	// (utls u_parrots.go:3278-3303), matching the cold-connection reference
	// (testdata/reference_chrome_133.json ja4 t13d1516h2_…). It also disables
	// h3 transport racing, which go-stealth does not use. Skipped when the
	// caller explicitly opted into HTTP/3 (WithHTTP3): a warm connection
	// legitimately advertises h3.
	if cfg.Profile == ProfileChrome133 && !cfg.HTTP3 {
		opts = append(opts, tls_client.WithDisableHttp3())
	}
	return opts, nil
}

// newTLSClientBackend creates an HTTPDoer backed by bogdanfinn/tls-client.
func newTLSClientBackend(cfg BackendConfig) (HTTPDoer, error) {
	// Caller-owned jar (shared across clients, RFC 6265 ordering and scoping
	// decided by the jar). Otherwise tls-client's own jar. Either way it is
	// built once here so proxy rotation can share it across client swaps.
	var jar fhttp.CookieJar
	if cfg.CookieJar != nil {
		jar = adaptCookieJar(cfg.CookieJar)
	} else {
		jar = tls_client.NewCookieJar()
	}
	opts, err := tlsClientOptions(cfg, cfg.ProxyURL, jar)
	if err != nil {
		return nil, err
	}

	newClient := cfg.newHTTPClient
	if newClient == nil {
		newClient = tls_client.NewHttpClient
	}
	client, err := newClient(nil, opts...)
	if err != nil {
		return nil, fmt.Errorf("tls-client init: %w", err)
	}
	d := &tlsClientDoer{
		proxy:     cfg.ProxyURL,
		cfg:       cfg,
		jar:       jar,
		newClient: newClient,
		maxBody:   cfg.MaxBodyBytes,
	}
	d.client.Store(&tlsClientRef{client: client})
	return d, nil
}

// adaptRedirect bridges the stdlib-typed RedirectGuard into the fhttp-typed
// hook tls-client's WithCustomRedirectFunc expects, so bogdanfinn/fhttp never
// leaks into go-stealth's public API (boundaries H1).
//
// fhttp's redirect loop (fhttp/client.go) builds its own via chain from the
// actual prior *fhttp.Request values (each with URL/Method/Header set,
// appended via `reqs = append(reqs, req)` before the NEXT hop's
// checkRedirect call) — the same shape and ordering as stdlib
// net/http.Client's via. adaptHTTPRequest converts each hop faithfully
// (fhttp.Request.URL is already a stdlib *net/url.URL; fhttp.Header and
// http.Header share the identical underlying map[string][]string, so the
// conversion is a zero-copy type conversion) rather than handing the guard a
// length-only slice of empty requests — WithRedirectGuard is a PUBLIC option,
// and a caller-supplied guard that reads via[i].URL or via[i].Header (not
// just len(via)) must not nil/zero-panic.
func adaptRedirect(guard func(req *http.Request, via []*http.Request) error) func(req *fhttp.Request, via []*fhttp.Request) error {
	return func(fr *fhttp.Request, fvia []*fhttp.Request) error {
		via := make([]*http.Request, len(fvia))
		for i, v := range fvia {
			via[i] = adaptHTTPRequest(v)
		}
		return guard(adaptHTTPRequest(fr), via)
	}
}

// adaptHTTPRequest converts a fhttp.Request's guard-relevant fields (Method,
// URL, Header) into a stdlib *http.Request. A nil input yields a non-nil,
// zero-value *http.Request so a guard can never dereference a nil hop entry.
func adaptHTTPRequest(fr *fhttp.Request) *http.Request {
	if fr == nil {
		return &http.Request{}
	}
	return &http.Request{
		Method: fr.Method,
		URL:    fr.URL,
		Header: http.Header(fr.Header),
	}
}

func (t *tlsClientDoer) Do(req *Request) (*Response, error) {
	httpReq, err := fhttp.NewRequest(req.Method, req.URL, req.Body)
	if err != nil {
		return nil, fmt.Errorf("build request: %w", err)
	}

	for k, v := range req.Headers {
		httpReq.Header.Set(k, v)
	}
	if len(req.HeaderOrder) > 0 {
		httpReq.Header[fhttp.HeaderOrderKey] = req.HeaderOrder
	}

	client := t.currentClient()
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("tls request: %w", err)
	}
	defer resp.Body.Close()

	// Closing an unread body (deferred above) drops the connection instead of
	// draining it, so an oversized body stops costing bytes at the limit.
	rawData, readErr := readAllLimit(resp.Body, wireLimit(t.maxBody, resp.Header.Get("Content-Encoding")))
	if errors.Is(readErr, ErrBodyTooLarge) || (readErr != nil && len(rawData) == 0) {
		return &Response{StatusCode: resp.StatusCode}, fmt.Errorf("read body: %w", readErr)
	}
	// Partial read (e.g. brotli decode error mid-stream) — use what we got.

	respHeaders := make(map[string]string, len(resp.Header))
	for k, v := range resp.Header {
		if strings.ToLower(k) == "set-cookie" {
			respHeaders["set-cookie"] = strings.Join(v, "\n")
		} else if len(v) > 0 {
			respHeaders[strings.ToLower(k)] = v[0]
		}
	}

	data, err := decodeBody(rawData, respHeaders["content-encoding"], t.maxBody)
	if err != nil {
		return &Response{StatusCode: resp.StatusCode}, fmt.Errorf("decompress body: %w", err)
	}

	return &Response{Body: data, Headers: respHeaders, StatusCode: resp.StatusCode}, nil
}

// Close releases the tls-client's idle connections and transports, including
// the UDP sockets of HTTP/3 transports that CloseIdleConnections keeps open.
// A connection currently serving a request is left to finish, and an HTTP/2
// connection used by an in-flight request can stay open until its idle
// timeout (about 90 s). The client remains usable: a Do after Close opens new
// connections that nothing closes, and Close must not run concurrently with
// Do or SetProxy (a client published after Close is never closed). It always returns nil (tls-client's Close has no error result).
func (t *tlsClientDoer) Close() error {
	t.currentClient().Close()
	return nil
}

// CloseIdleConnections closes the tls-client's idle connections only; unlike
// Close it leaves requests in flight alone and is safe beside Do.
func (t *tlsClientDoer) CloseIdleConnections() {
	t.currentClient().CloseIdleConnections()
}

// SetProxy switches the proxy by building and publishing a whole replacement
// client. It is a no-op when proxyURL equals the value already applied, so a
// client whose proxy does not change keeps its connections. In-flight requests
// finish on the client they started with; new requests use the replacement.
// The old client's idle connections are released after the swap (Close would
// drop its cached transport under those requests and fail concurrent HTTP/1
// dials with errProtocolChanged); its HTTP/3 sockets are not released. A
// failed build keeps the previous client and proxy.
func (t *tlsClientDoer) SetProxy(proxyURL string) error {
	t.proxyMu.Lock()
	defer t.proxyMu.Unlock()
	if proxyURL == t.proxy {
		return nil
	}
	opts, err := tlsClientOptions(t.cfg, proxyURL, t.jar)
	if err != nil {
		return err
	}
	next, err := t.newClient(nil, opts...)
	if err != nil {
		return fmt.Errorf("tls-client init: %w", err)
	}
	previous := t.client.Load()
	t.client.Store(&tlsClientRef{client: next})
	t.proxy = proxyURL
	previous.client.CloseIdleConnections()
	return nil
}

func (t *tlsClientDoer) GetCookieValue(rawURL, name string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	for _, c := range t.currentClient().GetCookies(u) {
		if c.Name == name {
			return c.Value
		}
	}
	return ""
}

// profileMap maps go-stealth TLSProfile values to bogdanfinn profiles.
var profileMap = map[TLSProfile]profiles.ClientProfile{
	ProfileChrome131: profiles.Chrome_131,
	ProfileChrome133: profiles.Chrome_133,
	ProfileChrome144: profiles.Chrome_144,
	ProfileChrome146: profiles.Chrome_146,
	ProfileChrome150: profiles.Chrome_150,
	ProfileChrome152: profiles.Chrome_152,
	// chrome_156 has no profile of its own in tls-client v1.18.0; Chrome_152 is
	// the newest it ships. Measured: its JA4, ja4_r, peetprint and HTTP/2
	// fingerprint equal those of installed Google Chrome 156.0.8078.80.
	ProfileChrome156: profiles.Chrome_152,
	// edge_156 is Chrome 156's wire without the trust_anchors extension
	// (0xca34), which Microsoft Edge 156 does not send. Measured on Edge
	// 156.0.4314.58 (testdata/wire/microsoft_edge_156_*).
	ProfileEdge156:     withoutTrustAnchors(profiles.Chrome_152),
	ProfileFirefox133:  profiles.Firefox_133,
	ProfileFirefox148:  profiles.Firefox_148,
	ProfileBrave146:    profiles.Brave_146,
	ProfileSafari16:    profiles.Safari_16_0,
	ProfileSafariIOS18: profiles.Safari_IOS_18_0,
	ProfileSafariIOS17: profiles.Safari_IOS_17_0,
	ProfileSafariIOS26: profiles.Safari_IOS_26_0,
}

// fetchPriorityWire is the HTTP/2 weight byte Chrome puts on the HEADERS frame
// of fetch() and XMLHttpRequest requests. The effective weight is wire+1, so
// 219 is the 220 that echo services print; navigations use 255 (256). It is
// exclusive on stream 0, like navigations.
const fetchPriorityWire = 219

// withFetchPriority returns p with the fetch/XHR HEADERS priority and every
// other setting (ClientHello, SETTINGS, WINDOW_UPDATE, pseudo-header order,
// HTTP/3 parameters) carried over untouched. tls-client holds the header
// priority on the profile and exposes no per-request override, which is why
// fetch mode is a client-level choice.
func withFetchPriority(p profiles.ClientProfile) profiles.ClientProfile {
	return cloneProfile(p, p.GetClientHelloId(),
		&http2.PriorityParam{StreamDep: 0, Exclusive: true, Weight: fetchPriorityWire})
}

// isChromiumTLSProfile reports whether p is a Chromium-family TLS profile.
func isChromiumTLSProfile(p TLSProfile) bool {
	return strings.HasPrefix(string(p), "chrome_") || strings.HasPrefix(string(p), "brave_") || strings.HasPrefix(string(p), "edge_")
}

// extensionOrderRandomised lists the profiles whose browser shuffles its TLS
// extension order per connection. The legacy Chrome profiles (131, 133, 144)
// are deliberately absent: chrome_131 is presented on purpose by existing
// consumers and its wire is frozen (see TestWire_Chrome131Frozen); 133 and 144
// are left as shipped.
var extensionOrderRandomised = map[TLSProfile]bool{
	ProfileChrome146: true,
	ProfileChrome150: true,
	ProfileChrome152: true,
	ProfileChrome156: true,
	ProfileEdge156:   true,
	ProfileBrave146:  true,
}

func randomizesExtensionOrder(p TLSProfile) bool { return extensionOrderRandomised[p] }

// ErrFetchModeUnsupported is returned by NewClient when WithFetchMode is used
// with a profile outside the Chrome family.
var ErrFetchModeUnsupported = errors.New("stealth: fetch mode needs a Chrome-family profile")

// ErrUnknownTLSProfile is returned when a TLSProfile has no backend mapping.
// An unmapped profile must never quietly become a different browser, so
// client construction fails instead of substituting one.
var ErrUnknownTLSProfile = errors.New("stealth: unknown TLS profile")

// mapTLSProfile converts a TLSProfile to a bogdanfinn ClientProfile. It
// returns ErrUnknownTLSProfile for a value with no mapping (including "").
func mapTLSProfile(p TLSProfile) (profiles.ClientProfile, error) {
	if mapped, ok := profileMap[p]; ok {
		return mapped, nil
	}
	return profiles.ClientProfile{}, fmt.Errorf("%w: %q", ErrUnknownTLSProfile, string(p))
}

// cookieJarAdapter exposes a stdlib http.CookieJar as the fhttp.CookieJar that
// tls-client's WithCookieJar expects, so bogdanfinn/fhttp stays out of
// go-stealth's public API (WithCookieJar takes net/http types). Every
// decision about scoping (Domain, Path, Secure), expiry/deletion and ordering
// is the wrapped jar's; the adapter only copies cookie fields, in order.
type cookieJarAdapter struct {
	jar http.CookieJar
}

// adaptCookieJar wraps jar for tls-client.
func adaptCookieJar(jar http.CookieJar) fhttp.CookieJar {
	return &cookieJarAdapter{jar: jar}
}

func (a *cookieJarAdapter) SetCookies(u *url.URL, cookies []*fhttp.Cookie) {
	std := make([]*http.Cookie, 0, len(cookies))
	for _, c := range cookies {
		if c == nil {
			continue
		}
		std = append(std, &http.Cookie{
			Name:       c.Name,
			Value:      c.Value,
			Quoted:     c.Quoted,
			Path:       c.Path,
			Domain:     c.Domain,
			Expires:    c.Expires,
			RawExpires: c.RawExpires,
			MaxAge:     c.MaxAge,
			Secure:     c.Secure,
			HttpOnly:   c.HttpOnly,
			SameSite:   http.SameSite(c.SameSite),
			Raw:        c.Raw,
			Unparsed:   c.Unparsed,
		})
	}
	a.jar.SetCookies(u, std)
}

func (a *cookieJarAdapter) Cookies(u *url.URL) []*fhttp.Cookie {
	std := a.jar.Cookies(u)
	out := make([]*fhttp.Cookie, 0, len(std))
	for _, c := range std {
		out = append(out, &fhttp.Cookie{
			Name:       c.Name,
			Value:      c.Value,
			Quoted:     c.Quoted,
			Path:       c.Path,
			Domain:     c.Domain,
			Expires:    c.Expires,
			RawExpires: c.RawExpires,
			MaxAge:     c.MaxAge,
			Secure:     c.Secure,
			HttpOnly:   c.HttpOnly,
			SameSite:   fhttp.SameSite(c.SameSite),
			Raw:        c.Raw,
			Unparsed:   c.Unparsed,
		})
	}
	return out
}
