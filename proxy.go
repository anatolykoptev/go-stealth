package stealth

import (
	"net"
	"net/url"
	"strings"
)

// invalidProxy is the fixed placeholder MaskProxy returns for any input it
// cannot prove safe: a parse error, an opaque or path-only form, an empty
// scheme or host, or an authority whose host does not match the text after
// the last '@'.
const invalidProxy = "<invalid proxy>"

// MaskProxy returns a proxy URL safe for logging:
// "socks5://user:pass@host:1080" -> "socks5://host:1080".
// The result is scheme://host[:port] rebuilt from the parse, with userinfo,
// path, query and fragment dropped. MaskProxy never returns its input: for
// anything it cannot prove safe it returns invalidProxy, because Go's
// url.Parse splits on '#', '?' and '/' before it parses the authority, and
// an opaque or path-only form has no Host at all, so a credential can sit in
// the fragment, path or opaque part while u.User is nil. The empty string
// stays empty.
//
// Note: go-social's internal/proxy.Redact has the same logic; a later change
// should make one call the other instead of maintaining two copies.
func MaskProxy(proxyURL string) string {
	if proxyURL == "" {
		return ""
	}
	u, err := url.Parse(proxyURL)
	if err != nil || u.Opaque != "" || u.Host == "" || u.Scheme == "" {
		return invalidProxy
	}
	if u.Host != hostAfterLastAt(proxyURL) {
		return invalidProxy
	}
	hp, ok := maskHostPort(u)
	if !ok {
		return invalidProxy
	}
	return u.Scheme + "://" + hp
}

// maskHostPort rebuilds host[:port] from u.Hostname() and u.Port(). Go
// enforces strict colons in the authority only for http and https, so for
// socks* a Webshare-style "socks5://IP:PORT:USER:PASS" with a digits-only
// password parses with Host "IP:PORT:USER:PASS". That is refused here: a
// hostname containing ':' must be a bracketed IPv6 literal. No separate port
// check is needed: u.Port() is "" unless the authority ends in ":<digits>",
// so a non-numeric tail stays in Hostname() and hits the ':' rule.
//
// A bracketed IPv6 host with a zone id ("[fe80::1%25eth0]") never reaches
// this point: url.Parse unescapes "%25" to '%' in u.Host, so the
// hostAfterLastAt guard in MaskProxy fails and the input returns
// invalidProxy. That is by design: fail-closed, and all that is lost is log
// detail.
func maskHostPort(u *url.URL) (string, bool) {
	host, port := u.Hostname(), u.Port()
	if host == "" {
		return "", false
	}
	if strings.Contains(host, ":") {
		addr, _, _ := strings.Cut(host, "%")
		if !strings.HasPrefix(u.Host, "[") || net.ParseIP(addr) == nil {
			return "", false
		}
	}
	if port == "" {
		if strings.Contains(host, ":") {
			return "[" + host + "]", true
		}
		return host, true
	}
	return net.JoinHostPort(host, port), true
}

// hostAfterLastAt returns the text after "://", after the last '@' in it,
// cut at the first '/', '?' or '#'. For a well-formed proxy URL that is
// exactly its host[:port].
func hostAfterLastAt(raw string) string {
	_, rest, ok := strings.Cut(raw, "://")
	if !ok {
		return ""
	}
	if i := strings.LastIndexByte(rest, '@'); i >= 0 {
		rest = rest[i+1:]
	}
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		rest = rest[:i]
	}
	return rest
}

// ValidateProxy tests proxy connectivity by fetching the given URL.
// Returns nil if the proxy is reachable, error otherwise.
func ValidateProxy(client *BrowserClient, testURL string) error {
	headers := map[string]string{
		"user-agent": RandomUserAgent(),
		"accept":     "*/*",
	}
	_, _, status, err := client.Do("GET", testURL, headers, nil)
	if err != nil {
		return err
	}
	if status >= 500 {
		return &HttpStatusError{StatusCode: status}
	}
	return nil
}
