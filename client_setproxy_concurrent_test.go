package stealth

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// connectGate parks CONNECT requests of a proxy mid-dial: while a release
// channel is stored, every tunnel waits for it (after signalling arrival)
// before it is counted and answered, so a client dial is provably in flight.
type connectGate struct {
	arrived chan struct{}
	release atomic.Pointer[chan struct{}]
}

// startConnectProxy runs a minimal HTTP CONNECT proxy and counts tunnels.
func startConnectProxy(t *testing.T) (url string, tunnels *atomic.Int64) {
	url, tunnels, _ = startGatedConnectProxy(t)
	return url, tunnels
}

// startGatedConnectProxy is startConnectProxy plus a gate that can hold
// tunnels mid-dial.
func startGatedConnectProxy(t *testing.T) (url string, tunnels *atomic.Int64, gate *connectGate) {
	t.Helper()
	tunnels = &atomic.Int64{}
	gate = &connectGate{arrived: make(chan struct{}, 64)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "connect only", http.StatusMethodNotAllowed)
			return
		}
		up, err := net.DialTimeout("tcp", r.Host, 5*time.Second)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		hj, ok := w.(http.Hijacker)
		if !ok {
			_ = up.Close()
			return
		}
		down, _, err := hj.Hijack()
		if err != nil {
			_ = up.Close()
			return
		}
		if rel := gate.release.Load(); rel != nil {
			select {
			case gate.arrived <- struct{}{}:
			default:
			}
			<-*rel
		}
		tunnels.Add(1)
		_, _ = down.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
		go func() { _, _ = io.Copy(up, down); _ = up.Close() }()
		go func() { _, _ = io.Copy(down, up); _ = down.Close() }()
	}))
	t.Cleanup(srv.Close)
	return srv.URL, tunnels, gate
}

// Rotating the proxy while requests are in flight must not fail them, and a
// request issued after SetProxy returns must go through the new proxy.
// SetProxy used to Close() the tls-client, dropping its cached transport under
// concurrent dials (errProtocolChanged on h1): 30-38% of requests failed.
//
// The test is a barrier, not a timing race. One coordinator runs the rounds;
// in each, the old-client requests are parked either mid-dial (the old proxy
// holds their CONNECT; even rounds, the original bug class) or mid-response
// (the target handler holds them; odd rounds). The swap happens while they
// are parked, a probe issued after SetProxy returned must dial through the
// new proxy, and only then are they released and required to return 200.
// Nothing here relies on sleeps.
func TestLive_SetProxyRotation_DoesNotFailInFlightRequests(t *testing.T) {
	for _, h2 := range []bool{false, true} {
		name := "h1"
		if h2 {
			name = "h2"
		}
		t.Run(name, func(t *testing.T) {
			const (
				inFlight = 4
				rounds   = 6
				guard    = 20 * time.Second // deadlock guard only, never a sync point
			)
			arrived := make(chan struct{}, inFlight)
			var release atomic.Pointer[chan struct{}]
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/hold" {
					arrived <- struct{}{}
					select {
					case <-*release.Load():
					case <-r.Context().Done():
						return
					}
				}
				_, _ = w.Write([]byte("ok"))
			}))
			srv.EnableHTTP2 = h2
			srv.StartTLS()
			t.Cleanup(srv.Close)

			p1, n1, g1 := startGatedConnectProxy(t)
			p2, n2, g2 := startGatedConnectProxy(t)
			bc, err := NewClient(WithoutSSRFGuard(), WithInsecureSkipVerify(), WithProxy(p1))
			if err != nil {
				t.Fatalf("NewClient: %v", err)
			}
			t.Cleanup(func() { _ = bc.Close() })

			type result struct {
				code int
				err  error
			}
			old, oldN, oldGate := p1, n1, g1
			next, nextN, nextGate := p2, n2, g2
			// Warm-up: the old client of every round has already served a
			// request, so tls-client's per-address transport is cached and a
			// further dial runs on that transport's own dialer. (The very
			// first dial of a client holds a tls-client lock that
			// CloseIdleConnections, called by SetProxy, would wait on.)
			if _, _, code, err := bc.Do("GET", srv.URL+"/probe", nil, nil); err != nil || code != 200 {
				t.Fatalf("warm-up: code=%d err=%v", code, err)
			}
			var total int
			for round := 0; round < rounds; round++ {
				dialRound := round%2 == 0
				rel := make(chan struct{}) // parks old-client requests
				if dialRound {
					// Park them mid-dial on the old proxy. Drop idle conns first
					// so the old client has to dial (h2 would otherwise
					// multiplex onto the previous round's connection).
					bc.CloseIdleConnections()
					oldGate.release.Store(&rel)
					open := make(chan struct{})
					close(open)
					release.Store(&open) // target handler does not park
				} else {
					release.Store(&rel) // park them mid-response in the handler
				}

				results := make(chan result, inFlight)
				for i := 0; i < inFlight; i++ {
					go func() {
						_, _, code, err := bc.Do("GET", srv.URL+"/hold", nil, nil)
						results <- result{code, err}
					}()
				}
				// Barrier: an old-client request is provably in flight (a CONNECT
				// held at the old proxy, or every request inside the handler).
				if dialRound {
					select {
					case <-oldGate.arrived:
					case <-time.After(guard):
						t.Fatalf("round %d: no dial reached the old proxy", round)
					}
				} else {
					for i := 0; i < inFlight; i++ {
						select {
						case <-arrived:
						case <-time.After(guard):
							t.Fatalf("round %d: only %d of %d requests reached the server", round, i, inFlight)
						}
					}
				}

				nextBefore, oldBefore := nextN.Load(), oldN.Load()
				// The swap happens while they are parked.
				if err := bc.SetProxy(next); err != nil {
					t.Fatalf("round %d: SetProxy: %v", round, err)
				}
				// A request started after SetProxy returned must use the new
				// proxy: it dials a fresh tunnel through it.
				if _, _, code, err := bc.Do("GET", srv.URL+"/probe", nil, nil); err != nil || code != 200 {
					t.Fatalf("round %d: post-swap request: code=%d err=%v", round, code, err)
				}
				if got := nextN.Load() - nextBefore; got < 1 {
					t.Fatalf("round %d: post-swap request did not go through the new proxy (new proxy tunnels +%d)", round, got)
				}
				if got := oldN.Load() - oldBefore; got != 0 {
					t.Fatalf("round %d: post-swap request leaked to the old proxy (+%d tunnels)", round, got)
				}

				// Release the parked requests: they must finish on the old client.
				close(rel)
				if dialRound {
					oldGate.release.Store(nil)
				}
				for i := 0; i < inFlight; i++ {
					select {
					case res := <-results:
						total++
						if res.err != nil || res.code != 200 {
							t.Fatalf("round %d: in-flight request failed across SetProxy: code=%d err=%v", round, res.code, res.err)
						}
					case <-time.After(guard):
						t.Fatalf("round %d: in-flight request did not finish", round)
					}
				}
				if dialRound { // every request now passed the handler: drain its arrivals
					for i := 0; i < inFlight; i++ {
						<-arrived
					}
				}

				old, oldN, oldGate, next, nextN, nextGate = next, nextN, nextGate, old, oldN, oldGate
			}

			if n1.Load() == 0 || n2.Load() == 0 {
				t.Fatalf("traffic did not cross both proxies (proxy1=%d proxy2=%d tunnels): rotation not exercised", n1.Load(), n2.Load())
			}
			if want := rounds * inFlight; total != want {
				t.Fatalf("collected %d in-flight results, want %d", total, want)
			}
		})
	}
}
