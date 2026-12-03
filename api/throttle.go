package api

import (
	"net/http"
	"time"

	"github.com/go-chi/chi/v5/middleware"
)

// Request admission. Every route but the /ping health check takes one of maxInFlightRequests slots
// for as long as its handler runs. A request that finds them all taken waits in a backlog for up to
// requestBacklogTimeout instead of getting a 429 at once, so a short burst costs milliseconds of
// latency, not errors.
//
// Public routes that may wait on the chain take a slot of their own pool before a general one, so a
// slow chain queues them where they hold no general slot: process reads (processes, questions,
// results) and vote lookups (votes/verify and the CSP check, which reads hasVoted) each have one.
// The other public routes never read the chain; some admin routes do, from the general pool.
const (
	// maxInFlightRequests bounds the requests running handlers at once. Raising it does not add
	// capacity: cheap handlers saturate the CPU long before this many are in flight, and slow
	// ones would only hold more memory and goroutines.
	maxInFlightRequests = 100
	// requestBacklog bounds the requests waiting for a general slot; beyond it they get a 429.
	requestBacklog = 1000
	// requestBacklogTimeout is how long a request waits for a general slot before a 429.
	requestBacklogTimeout = 5 * time.Second

	// maxInFlightProcessReads bounds the process reads running at once. It stays above
	// maxConcurrentElectionReads, so cache hits still find a slot while every chain read slot is
	// busy.
	maxInFlightProcessReads = 40
	// maxInFlightVoteLookups bounds the vote verifications and CSP checks running at once. Their
	// own pool keeps SDK check() polling on a slow chain from filling the process-read slots; it
	// stays at or below verifyLookupSem's size, beyond which they would only wait in the handler.
	maxInFlightVoteLookups = 20
	// chainRequestBacklogPerSlot sizes each chain-bound backlog: with a chain answering in 1 s, a
	// slot drains about this many requests in chainRequestBacklogTimeout, so a deeper backlog would
	// only make the extra requests wait the whole timeout for a 429.
	chainRequestBacklogPerSlot = 10
	// chainRequestBacklogTimeout is how long a chain-bound request waits for a slot. Longer than
	// requestBacklogTimeout: a slow chain is expected to make these wait.
	chainRequestBacklogTimeout = 10 * time.Second
)

// newRequestThrottle returns the admission middleware every throttled route goes through. All the
// route groups must share the one instance it returns, since each instance has its own slots.
func newRequestThrottle() func(http.Handler) http.Handler {
	return throttle(maxInFlightRequests, requestBacklog, requestBacklogTimeout)
}

// newProcessReadThrottle returns the admission middleware of the public process reads: a slot of
// their own first, then one of general, the shared instance from newRequestThrottle.
func newProcessReadThrottle(general func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return chainThrottle(maxInFlightProcessReads, general)
}

// newVoteLookupThrottle returns the admission middleware of vote verification and the CSP check: a
// slot of their own first, then one of general, the shared instance from newRequestThrottle.
func newVoteLookupThrottle(general func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	return chainThrottle(maxInFlightVoteLookups, general)
}

// chainThrottle nests general inside a pool of limit slots, so requests queued for the pool hold
// no general slot.
func chainThrottle(limit int, general func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	own := throttle(limit, limit*chainRequestBacklogPerSlot, chainRequestBacklogTimeout)
	return func(next http.Handler) http.Handler { return own(general(next)) }
}

// throttle admits limit requests at once and queues backlog more for up to timeout. A rejected
// request is told to retry after that same timeout, so clients turned away together do not all
// come back at once.
func throttle(limit, backlog int, timeout time.Duration) func(http.Handler) http.Handler {
	return middleware.ThrottleWithOpts(middleware.ThrottleOpts{
		Limit:          limit,
		BacklogLimit:   backlog,
		BacklogTimeout: timeout,
		RetryAfterFn:   func(bool) time.Duration { return timeout },
	})
}
