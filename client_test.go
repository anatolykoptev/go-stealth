package stealth

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBrowserClient_Do(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test", "hello")
		w.WriteHeader(200)
		if _, err := w.Write([]byte(`{"ok":true}`)); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer server.Close()

	client, err := NewClient(WithoutSSRFGuard())
	if err != nil {
		t.Fatal(err)
	}

	body, headers, status, err := client.Do("GET", server.URL, map[string]string{"user-agent": "test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if status != 200 {
		t.Fatalf("expected 200, got %d", status)
	}
	if string(body) != `{"ok":true}` {
		t.Fatalf("unexpected body: %s", body)
	}
	if headers["x-test"] != "hello" {
		t.Fatalf("expected x-test header, got: %v", headers)
	}
}

func TestBrowserClient_DoPost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if _, err := w.Write(b); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer server.Close()

	client, err := NewClient(WithoutSSRFGuard())
	if err != nil {
		t.Fatal(err)
	}

	body, _, status, err := client.Do("POST", server.URL, nil, strings.NewReader("hello"))
	if err != nil {
		t.Fatal(err)
	}
	if status != 200 {
		t.Fatalf("expected 200, got %d", status)
	}
	if string(body) != "hello" {
		t.Fatalf("unexpected body: %s", body)
	}
}

func TestBrowserClient_SetCookie(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "test_cookie", Value: "abc123"})
		w.WriteHeader(200)
	}))
	defer server.Close()

	client, err := NewClient(WithoutSSRFGuard())
	if err != nil {
		t.Fatal(err)
	}

	_, headers, _, err := client.Do("GET", server.URL, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(headers["set-cookie"], "test_cookie=abc123") {
		t.Fatalf("expected cookie header, got: %v", headers)
	}
}

func TestBrowserClient_DoCtx_Cancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel immediately

	client, err := NewClient(WithoutSSRFGuard())
	if err != nil {
		t.Fatal(err)
	}

	_, _, _, err = client.DoCtx(ctx, "GET", "http://127.0.0.1:1", nil, nil)
	if err == nil {
		t.Fatal("expected error for cancelled context, got nil")
	}
	if err != context.Canceled {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
}

func TestBrowserClient_DoCtx_Timeout(t *testing.T) {
	// Server that hangs until the test ends.
	unblock := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-unblock
		w.WriteHeader(200)
	}))
	defer server.Close()
	defer close(unblock)

	client, err := NewClient(WithoutSSRFGuard())
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	_, _, _, err = client.DoCtx(ctx, "GET", server.URL, nil, nil)
	if err == nil {
		t.Fatal("expected error for timed-out context, got nil")
	}
	if err != context.DeadlineExceeded {
		t.Fatalf("expected context.DeadlineExceeded, got: %v", err)
	}
}

func TestBrowserClient_DoWithHeaderOrderCtx_Cancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	client, err := NewClient(WithoutSSRFGuard())
	if err != nil {
		t.Fatal(err)
	}

	_, _, _, err = client.DoWithHeaderOrderCtx(ctx, "GET", "http://127.0.0.1:1", nil, nil, DefaultHeaderOrder)
	if err != context.Canceled {
		t.Fatalf("expected context.Canceled, got: %v", err)
	}
}

func TestBrowserClient_BuildHandlerConcurrentBuildsOnce(t *testing.T) {
	client, err := NewClient(WithoutSSRFGuard())
	if err != nil {
		t.Fatal(err)
	}

	var builds atomic.Int32
	client.Use(func(next Handler) Handler {
		builds.Add(1)
		time.Sleep(5 * time.Millisecond)
		return func(req *Request) (*Response, error) {
			return next(req)
		}
	})

	const workers = 32
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if client.buildHandler() == nil {
				t.Error("buildHandler returned nil")
			}
		}()
	}
	close(start)
	wg.Wait()

	// Mutation: remove the handlerMu lock in buildHandler (or build without
	// checking the cached value under the lock); this test must then count >1.
	if got := builds.Load(); got != 1 {
		t.Fatalf("expected exactly one middleware chain build, got %d", got)
	}
}

func TestBrowserClient_UseConcurrentWithBuildHandler(t *testing.T) {
	client, err := NewClient(WithoutSSRFGuard())
	if err != nil {
		t.Fatal(err)
	}

	noop := func(next Handler) Handler {
		return func(req *Request) (*Response, error) {
			return next(req)
		}
	}

	const workers, iterations = 16, 25
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range iterations {
				if w%2 == 0 {
					client.Use(noop)
				} else {
					_ = client.buildHandler()
				}
			}
		}()
	}
	close(start)
	wg.Wait()

	if client.buildHandler() == nil {
		t.Fatal("expected a non-nil final handler")
	}
}

// Mutation: reading bc.middlewares in DoWithHeaderOrder without handlerMu makes this fail under -race.
func TestBrowserClient_UseConcurrentWithDoWithHeaderOrder(t *testing.T) {
	backend := &statusSequenceBackend{statuses: []int{http.StatusOK}}
	client, err := NewClient(WithoutSSRFGuard(), WithBackend(newTestBackendFactory(backend)))
	if err != nil {
		t.Fatal(err)
	}

	noop := func(next Handler) Handler {
		return func(req *Request) (*Response, error) {
			return next(req)
		}
	}

	const workers, iterations = 16, 25
	start := make(chan struct{})
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			for range iterations {
				if w%2 == 0 {
					client.Use(noop)
				} else {
					_, _, code, err := client.DoWithHeaderOrder("GET", "http://example.invalid/", nil, nil, DefaultHeaderOrder)
					if err != nil {
						t.Error(err)
						return
					}
					if code != http.StatusOK {
						t.Errorf("want 200 from stub backend, got %d", code)
						return
					}
				}
			}
		}()
	}
	close(start)
	wg.Wait()
}
