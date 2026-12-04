package stealth

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
)

type urlAttrCapture struct {
	mu   sync.Mutex
	urls []string
}

func (c *urlAttrCapture) Enabled(context.Context, slog.Level) bool { return true }
func (c *urlAttrCapture) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	r.Attrs(func(a slog.Attr) bool {
		if a.Key == "url" {
			c.urls = append(c.urls, a.Value.String())
		}
		return true
	})
	return nil
}
func (c *urlAttrCapture) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *urlAttrCapture) WithGroup(string) slog.Handler      { return c }

// TestLoggingMiddleware_LogOmitsKeyInURL: both the success and the failure
// logs must carry only scheme://host, never a path or query holding a key.
func TestLoggingMiddleware_LogOmitsKeyInURL(t *testing.T) {
	const keyURL = "https://api.example.test/SECRETKEY123/page?api_key=SECRETKEY123"
	prev := slog.Default()
	h := &urlAttrCapture{}
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(prev) })

	ok := LoggingMiddleware(func(*Request) (*Response, error) { return &Response{StatusCode: 200}, nil })
	if _, err := ok(&Request{Method: "GET", URL: keyURL}); err != nil {
		t.Fatal(err)
	}
	fail := LoggingMiddleware(func(*Request) (*Response, error) { return nil, errors.New("boom") })
	_, _ = fail(&Request{Method: "GET", URL: keyURL})

	if len(h.urls) != 2 {
		t.Fatalf("expected two url attrs, got %d: %v", len(h.urls), h.urls)
	}
	for _, got := range h.urls {
		if got != "https://api.example.test" {
			t.Errorf("logged url = %q, want %q", got, "https://api.example.test")
		}
		if strings.Contains(got, "SECRETKEY123") {
			t.Errorf("logged url leaks key: %q", got)
		}
	}
}
