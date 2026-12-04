package api

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
)

// serve runs one request for target through h and returns its status code.
func serve(h http.Handler, target string) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, http.NoBody))
	return rec.Code
}

// TestRequestThrottleQueuesBursts asserts a burst above maxInFlightRequests waits for a slot
// instead of getting a 429.
func TestRequestThrottleQueuesBursts(t *testing.T) {
	c := qt.New(t)
	var inFlight, peak atomic.Int64
	h := newRequestThrottle()(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := inFlight.Add(1)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		inFlight.Add(-1)
		w.WriteHeader(http.StatusOK)
	}))

	const requests = 2 * maxInFlightRequests
	codes := make([]int, requests)
	var wg sync.WaitGroup
	for i := range requests {
		wg.Go(func() { codes[i] = serve(h, "/") })
	}
	wg.Wait()
	for i, code := range codes {
		c.Assert(code, qt.Equals, http.StatusOK, qt.Commentf("request %d", i))
	}
	c.Assert(peak.Load() <= maxInFlightRequests, qt.IsTrue, qt.Commentf("peak %d in flight", peak.Load()))
}

// TestChainThrottlesIsolateRoutes wires the throttles as initRouter does. Each chain-bound pool is
// saturated by a slow chain with maxInFlightRequests more requests queued, so a pool nested inside
// the general throttle instead of around it takes every general slot and fails the test.
func TestChainThrottlesIsolateRoutes(t *testing.T) {
	c := qt.New(t)
	general := newRequestThrottle()
	release := make(chan struct{})
	const (
		lookupRequests = maxInFlightVoteLookups + maxInFlightRequests
		readRequests   = maxInFlightProcessReads + maxInFlightRequests
	)
	var arrived atomic.Int64
	entered := make(chan struct{}, lookupRequests+readRequests)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Has("block") {
			entered <- struct{}{}
			<-release
		}
		w.WriteHeader(http.StatusOK)
	})
	lookups := newVoteLookupThrottle(general)(handler)
	reads := newProcessReadThrottle(general)(handler)
	other := general(handler)

	codes := make([]int, lookupRequests+readRequests)
	var wg sync.WaitGroup
	// saturate sends n blocking requests through h and waits until the pool's slots are all held
	// and every request has reached the throttles.
	saturate := func(h http.Handler, from, n, slots int) {
		arrived.Store(0)
		for i := range n {
			wg.Go(func() {
				arrived.Add(1)
				codes[from+i] = serve(h, "/?block")
			})
		}
		for range slots {
			<-entered
		}
		for arrived.Load() < int64(n) {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(50 * time.Millisecond)
	}
	servedPromptly := func(h http.Handler) {
		start := time.Now()
		c.Assert(serve(h, "/"), qt.Equals, http.StatusOK)
		c.Assert(time.Since(start) < time.Second, qt.IsTrue, qt.Commentf("took %s", time.Since(start)))
	}

	// vote lookups stuck on the chain leave the process reads their slots
	saturate(lookups, 0, lookupRequests, maxInFlightVoteLookups)
	servedPromptly(reads)
	// with both pools stuck, the routes that do not read the chain are still served
	saturate(reads, lookupRequests, readRequests, maxInFlightProcessReads)
	servedPromptly(other)

	// once the chain answers, every queued chain-bound request is served too
	close(release)
	wg.Wait()
	for i, code := range codes {
		c.Assert(code, qt.Equals, http.StatusOK, qt.Commentf("request %d", i))
	}
}
