package gateway

import (
	"net/http"
	"strconv"
	"sync"
	"time"
)

// preAuthGate is the pre-authentication admission budget (ADR-0008).
//
// Two independent limits, both keyed by source IP:
//
//  1. concurrency — how many requests may sit in the authentication phase at
//     once (/register, /admin/login and every Bearer check). A flood of slow
//     bcrypt comparisons or token lookups must not starve the request pool.
//  2. failures — how many *failed* authentications may accumulate in a
//     rolling 60s window. Only an invalid token, a wrong admin password or a
//     failed registration is recorded. A successful request never touches the
//     failure window, so ordinary traffic (including the test suite's many
//     legitimate requests from one loopback IP) is never throttled.
//
// Zero disables the corresponding limit. The gate holds no request state
// beyond the counters; a crashed process loses nothing important.
type preAuthGate struct {
	mu sync.Mutex

	maxPerIP       int
	maxFailsPerMin int

	inflight map[string]int
	fails    map[string][]int64 // timestamps inside the rolling window
	rejected int64

	now func() int64 // injectable clock for tests
}

const preAuthFailWindow = int64(60)

func newPreAuthGate(maxPerIP, maxFailsPerMin int) *preAuthGate {
	return &preAuthGate{
		maxPerIP:       maxPerIP,
		maxFailsPerMin: maxFailsPerMin,
		inflight:       map[string]int{},
		fails:          map[string][]int64{},
		now:            func() int64 { return time.Now().Unix() },
	}
}

// begin admits one pre-auth request. On rejection it returns ok=false and a
// Retry-After hint in seconds. The caller must call release when the
// authentication phase ends (it is always safe to call exactly once).
func (g *preAuthGate) begin(ip string) (release func(), retryAfter int, ok bool) {
	if g == nil {
		return func() {}, 0, true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	g.pruneLocked(ip, now)
	if g.maxFailsPerMin > 0 && len(g.fails[ip]) >= g.maxFailsPerMin {
		g.rejected++
		retry := preAuthFailWindow
		if len(g.fails[ip]) > 0 {
			retry = preAuthFailWindow - (now - g.fails[ip][0])
		}
		if retry < 1 {
			retry = 1
		}
		return nil, int(retry), false
	}
	if g.maxPerIP > 0 && g.inflight[ip] >= g.maxPerIP {
		g.rejected++
		return nil, 5, false
	}
	g.inflight[ip]++
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.inflight[ip] > 0 {
				g.inflight[ip]--
			}
			if g.inflight[ip] == 0 {
				delete(g.inflight, ip)
			}
		})
	}, 0, true
}

// recordFail notes one invalid credential for ip.
func (g *preAuthGate) recordFail(ip string) {
	if g == nil || g.maxFailsPerMin <= 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	g.pruneLocked(ip, now)
	g.fails[ip] = append(g.fails[ip], now)
}

// blocked reports whether ip is already over the failure budget. Exposed for
// tests and for callers that want to check before doing expensive work.
func (g *preAuthGate) blocked(ip string) bool {
	if g == nil || g.maxFailsPerMin <= 0 {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.pruneLocked(ip, g.now())
	return len(g.fails[ip]) >= g.maxFailsPerMin
}

func (g *preAuthGate) pruneLocked(ip string, now int64) {
	ts := g.fails[ip]
	cut := 0
	for cut < len(ts) && now-ts[cut] >= preAuthFailWindow {
		cut++
	}
	if cut == 0 {
		return
	}
	ts = ts[cut:]
	if len(ts) == 0 {
		delete(g.fails, ip)
		return
	}
	g.fails[ip] = ts
}

// RejectedTotal is the number of requests refused by the gate (health view).
func (g *preAuthGate) RejectedTotal() int64 {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.rejected
}

// preAuthAdmit applies the gate to one request. When the request must not
// proceed it writes the 429 response (with Retry-After) and returns ok=false.
func (s *Server) preAuthAdmit(w http.ResponseWriter, r *http.Request) (ip string, release func(), ok bool) {
	ip = s.clientIP(r)
	release, retry, ok := s.preAuth.begin(ip)
	if ok {
		return ip, release, true
	}
	if retry < 1 {
		retry = 5
	}
	w.Header().Set("Retry-After", strconv.Itoa(retry))
	s.writeReceipt(w, http.StatusTooManyRequests, "pre_auth_rate_limited",
		"too many authentication attempts; retry later",
		map[string]any{"retry_after_secs": retry})
	return ip, nil, false
}
