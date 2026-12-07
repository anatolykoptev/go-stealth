package stealth

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tls_client "github.com/bogdanfinn/tls-client"
)

type countingTLSClientFactory struct {
	builds atomic.Int32
}

func (f *countingTLSClientFactory) new(logger tls_client.Logger, options ...tls_client.HttpClientOption) (tls_client.HttpClient, error) {
	f.builds.Add(1)
	return tls_client.NewHttpClient(logger, options...)
}

func TestTLSClientDoer_SetProxySwapsClientsConcurrently(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(5 * time.Millisecond)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(target.Close)

	p1, _ := startConnectProxy(t)
	p2, _ := startConnectProxy(t)
	factory := &countingTLSClientFactory{}
	doer, err := newTLSClientBackend(BackendConfig{
		Profile:        ProfileChrome131,
		ProxyURL:       p1,
		TimeoutSeconds: 5,
		newHTTPClient:  factory.new,
	})
	if err != nil {
		t.Fatalf("newTLSClientBackend: %v", err)
	}
	t.Cleanup(func() {
		if closer, ok := doer.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
	})

	const workers, iterations, rotations = 8, 25, 50
	start := make(chan struct{})
	var requestsWG sync.WaitGroup
	var failed atomic.Int64
	var answered atomic.Int64
	var firstErr atomic.Value
	for range workers {
		requestsWG.Add(1)
		go func() {
			defer requestsWG.Done()
			<-start
			for range iterations {
				resp, err := doer.Do(&Request{Method: http.MethodGet, URL: target.URL})
				if err != nil || resp.StatusCode != http.StatusOK || string(resp.Body) != "ok" {
					failed.Add(1)
					firstErr.CompareAndSwap(nil, fmt.Sprintf("status=%d body=%q err=%v", respStatus(resp), respBody(resp), err))
					continue
				}
				answered.Add(1)
			}
		}()
	}

	var rotateWG sync.WaitGroup
	rotateWG.Add(1)
	go func() {
		defer rotateWG.Done()
		<-start
		proxies := []string{p2, p1}
		for i := range rotations {
			if err := doer.SetProxy(proxies[i%2]); err != nil {
				firstErr.CompareAndSwap(nil, fmt.Sprintf("SetProxy #%d: %v", i, err))
				failed.Add(1)
			}
			time.Sleep(time.Millisecond)
		}
	}()

	close(start)
	requestsWG.Wait()
	rotateWG.Wait()

	if failed.Load() != 0 {
		t.Fatalf("%d of %d requests/rotations failed; first: %v", failed.Load(), workers*iterations+rotations, firstErr.Load())
	}
	if got, want := answered.Load(), int64(workers*iterations); got != want {
		t.Fatalf("answered requests = %d, want %d", got, want)
	}
	// Mutation: if SetProxy mutates the shared tls-client instead of building
	// and publishing a replacement, builds stays 1 (and -race may also report
	// the upstream data race), so this test fails.
	if got, want := factory.builds.Load(), int32(1+rotations); got != want {
		t.Fatalf("tls-client builds = %d, want %d (initial client plus one per proxy change)", got, want)
	}
}

func respStatus(resp *Response) int {
	if resp == nil {
		return 0
	}
	return resp.StatusCode
}

func respBody(resp *Response) string {
	if resp == nil {
		return ""
	}
	return string(resp.Body)
}

func TestTLSClientDoer_SetProxyKeepsCookies(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "before-rotation", Path: "/"})
	}))
	t.Cleanup(server.Close)

	doer, err := newTLSClientBackend(BackendConfig{Profile: ProfileChrome131, TimeoutSeconds: 5})
	if err != nil {
		t.Fatalf("newTLSClientBackend: %v", err)
	}
	t.Cleanup(func() {
		if closer, ok := doer.(interface{ Close() error }); ok {
			_ = closer.Close()
		}
	})

	resp, err := doer.Do(&Request{Method: http.MethodGet, URL: server.URL})
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("cookie-setting request: status=%d err=%v", respStatus(resp), err)
	}
	if got := doer.GetCookieValue(server.URL, "session"); got != "before-rotation" {
		t.Fatalf("precondition: cookie before SetProxy = %q", got)
	}
	if err := doer.SetProxy("http://127.0.0.1:9"); err != nil {
		t.Fatalf("SetProxy: %v", err)
	}
	if got := doer.GetCookieValue(server.URL, "session"); got != "before-rotation" {
		t.Fatalf("cookie after SetProxy = %q, want %q", got, "before-rotation")
	}
}
