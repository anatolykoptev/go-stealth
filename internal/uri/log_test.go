package uri

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// Expected values are literal: a key in the path or query, or userinfo, must
// never reach a log line.
func TestForLog(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"key in path", "https://marginalia.example/api/v1/SECRETKEY123/search?q=go", "https://marginalia.example"},
		{"key in query", "https://api.example.com/search?api_key=SECRETKEY123&q=go", "https://api.example.com"},
		{"userinfo", "https://user:SECRETKEY123@api.example.com:8443/x", "https://api.example.com:8443"},
		{"plain host", "http://example.org", "http://example.org"},
		{"bad URL", "http://[::1", "<unparseable>"},
		{"no host", "/relative/SECRETKEY123", "<unparseable>"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ForLog(tc.raw); got != tc.want {
				t.Fatalf("ForLog(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestRedactErr(t *testing.T) {
	const key = "KEY-SENTINEL-123"
	ue := &url.Error{Op: "Get", URL: "https://api.example.test/v1/" + key + "/search?api_key=" + key, Err: errors.New("dial tcp 10.0.0.1:443: connect: connection refused")}

	t.Run("url.Error", func(t *testing.T) {
		got := RedactErr(ue).Error()
		if strings.Contains(got, key) || strings.Contains(got, "/search") {
			t.Fatalf("leaks: %q", got)
		}
		if want := `Get "https://api.example.test": dial tcp 10.0.0.1:443: connect: connection refused`; got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})
	t.Run("wrapped keeps chain", func(t *testing.T) {
		got := RedactErr(fmt.Errorf("fetch: %w", ue))
		if strings.Contains(got.Error(), key) {
			t.Fatalf("leaks: %q", got)
		}
		var back *url.Error
		if !errors.As(got, &back) || back != ue {
			t.Fatal("errors.As must still reach the original *url.Error")
		}
	})
	t.Run("key with paren and bracket", func(t *testing.T) {
		got := RedactErr(errors.New("failed https://h.example/a)b]" + key + " now")).Error()
		if strings.Contains(got, key) {
			t.Fatalf("leaks: %q", got)
		}
	})
	t.Run("nil and no-url unchanged, idempotent", func(t *testing.T) {
		if RedactErr(nil) != nil {
			t.Fatal("nil")
		}
		plain := errors.New("boom")
		if RedactErr(plain) != plain {
			t.Fatal("no-URL error must be returned unchanged")
		}
		once := RedactErr(ue)
		if RedactErr(once) != once {
			t.Fatal("second pass must return the same value")
		}
	})
}
