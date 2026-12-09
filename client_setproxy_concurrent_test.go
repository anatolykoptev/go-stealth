package stealth

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// gateRound is one round of a connectGate barrier: an arrival channel paired
// with its release channel. A CONNECT worker that loaded this round can only
// ever signal this round's arrival channel, even if the round has since been
// completed and superseded by the next one.
type gateRound struct {
	arrived chan struct{}
	release chan struct{}
	once    sync.Once
}

// open closes the round's release channel exactly once; further calls are
// no-ops, so it is safe to register in t.Cleanup and still call inline.
func (r *gateRound) open() {
	r.once.Do(func() { close(r.release) })
}

// park signals arrival on the round's own channel (non-blocking) and then
// waits for the round to open.
func (r *gateRound) park() {
	select {
	case r.arrived <- struct{}{}:
	default:
	}
	<-r.release
}

// connectGate parks CONNECT requests of a proxy mid-dial: while a round is
// begun, every tunnel waits for that round (after signalling arrival)
// before it is counted and answered, so a client dial is provably in flight.
type connectGate struct {
	round atomic.Pointer[gateRound]
}

// begin stores and returns a fresh round with an arrival channel buffered
// for buf workers.
func (g *connectGate) begin(buf int) *gateRound {
	r := &gateRound{arrived: make(chan struct{}, buf), release: make(chan struct{})}
	g.round.Store(r)
	return r
}

// end clears the current round; late CONNECTs are no longer parked.
func (g *connectGate) end() {
	g.round.Store(nil)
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
	gate = &connectGate{}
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
		if gr := gate.round.Load(); gr != nil {
			gr.park()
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
				// rr is this round's barrier round. Its release is opened
				// inline below on success, or by the cleanup on failure, so a
				// failing round never strands the parked workers. The cleanup
				// registers after srv.Close and bc.Close, so (LIFO) the
				// release runs before client and server teardown.
				var rr *gateRound
				if dialRound {
					// Park them mid-dial on the old proxy. Drop idle conns first
					// so the old client has to dial (h2 would otherwise
					// multiplex onto the previous round's connection).
					bc.CloseIdleConnections()
					rr = oldGate.begin(inFlight)
					open := make(chan struct{})
					close(open)
					release.Store(&open) // target handler does not park
				} else {
					rr = &gateRound{release: rel}
					release.Store(&rel) // park them mid-response in the handler
				}
				t.Cleanup(rr.open)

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
					case <-rr.arrived:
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
				rr.open()
				if dialRound {
					oldGate.end()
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

// TestConnectGate_LateArrivalBelongsToItsOwnRound: a CONNECT worker parks on
// the round pointer it loaded, so an arrival that is late for its own round
// can never be consumed by (or contaminate) the next round.
//
// Mutation: make begin reuse the previous round's arrived channel — the
// len(b.arrived) assertion fails because both rounds share one channel.
func TestConnectGate_LateArrivalBelongsToItsOwnRound(t *testing.T) {
	gate := &connectGate{}
	a := gate.begin(1)
	a.open()
	b := gate.begin(1)
	gate.end()

	done := make(chan struct{})
	go func() {
		a.park() // loaded earlier, released already: must return at once
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("late park on an opened round did not return")
	}
	if got := len(b.arrived); got != 0 {
		t.Fatalf("late arrival leaked into the next round: len(b.arrived) = %d, want 0", got)
	}
	if got := len(a.arrived); got != 1 {
		t.Fatalf("late arrival missing from its own round: len(a.arrived) = %d, want 1", got)
	}
}

// TestConnectGate_OpenIsIdempotentAndReleasesParkedWorkers: open releases a
// worker parked in park, and calling open again neither panics nor blocks —
// this is what makes the t.Cleanup(r.open) failure path safe.
//
// Mutation: make open a no-op — the parked worker never returns and the test
// fails on the 5 s guard timeout.
func TestConnectGate_OpenIsIdempotentAndReleasesParkedWorkers(t *testing.T) {
	gate := &connectGate{}
	r := gate.begin(1)

	done := make(chan struct{})
	go func() {
		r.park()
		close(done)
	}()
	select {
	case <-r.arrived:
	case <-time.After(5 * time.Second):
		t.Fatal("worker never arrived in park")
	}
	r.open()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("open did not release the parked worker")
	}
	r.open() // must not panic
}
