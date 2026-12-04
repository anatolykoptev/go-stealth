package uri

import (
	"net/url"
	"regexp"
)

// unparseable is logged in place of a URL that does not parse or has no host,
// so the raw value (which may still hold a key) is never written out.
const unparseable = "<unparseable>"

// ForLog returns scheme://host[:port] of raw, with path, query, fragment and
// userinfo removed. Logs use it so a credential carried in a URL never
// reaches a log line.
func ForLog(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return unparseable
	}
	return u.Scheme + "://" + u.Host
}

// urlToken matches a URL anywhere in free text, including the %q-quoted URL
// net/http embeds in *url.Error. It stops at whitespace, quotes, angle
// brackets and backslash only, so a key containing ")" or "]" is not cut short.
var urlToken = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s"'<>\\]+`)

// RedactText replaces every URL in s with its ForLog form.
func RedactText(s string) string {
	return urlToken.ReplaceAllStringFunc(s, ForLog)
}

// redactedError carries the redacted text of an error and keeps the original
// reachable through Unwrap, so errors.Is and errors.As still work.
type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }
func (e *redactedError) Unwrap() error { return e.err }

// RedactErr returns err with every URL in its text reduced to scheme://host.
// net/http's *url.Error (and anything wrapping it) prints the full request
// URL, so an error written to a log must pass through here. nil stays nil and
// an error whose text holds no URL is returned unchanged (same value), which
// makes the call idempotent. Only the logged text changes: callers keep the
// original error on the return path.
func RedactErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	red := RedactText(msg)
	if red == msg {
		return err
	}
	return &redactedError{msg: red, err: err}
}
