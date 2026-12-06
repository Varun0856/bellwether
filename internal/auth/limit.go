package auth

import (
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// FailureLimiter slows down callers that keep presenting wrong keys. After
// Max failures from one address within Window, further failures from it are
// answered 429 with a Retry-After instead of 401, and nothing about a wrong key
// is logged or counted any more, so a scan cannot flood the logs.
//
// It never blocks a correct key: the key is checked first, and only a failed
// check is counted. A neighbour behind the same proxy or NAT cannot be locked
// out by someone else's mistakes.
type FailureLimiter struct {
	max    int
	window time.Duration
	now    func() time.Time

	mu      sync.Mutex
	buckets map[string]*bucket

	limited atomic.Int64
}

type bucket struct {
	start time.Time
	n     int
}

// maxBuckets bounds memory. When full, new addresses are simply not tracked:
// failing open is safer than growing without limit.
const maxBuckets = 20_000

// NewFailureLimiter returns a limiter, or nil when max is 0 (disabled).
func NewFailureLimiter(max int, window time.Duration) *FailureLimiter {
	if max <= 0 {
		return nil
	}
	return &FailureLimiter{max: max, window: window, now: time.Now, buckets: map[string]*bucket{}}
}

// Limited counts failures answered with 429.
func (l *FailureLimiter) Limited() int64 {
	if l == nil {
		return 0
	}
	return l.limited.Load()
}

// Fail records one failed attempt from ip. It returns how long the caller
// should wait and true when ip is over the limit. A nil limiter never limits.
func (l *FailureLimiter) Fail(ip string) (time.Duration, bool) {
	if l == nil {
		return 0, false
	}
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()

	b := l.buckets[ip]
	if b == nil || now.Sub(b.start) >= l.window {
		if b == nil && len(l.buckets) >= maxBuckets {
			l.sweep(now)
			if len(l.buckets) >= maxBuckets {
				return 0, false
			}
		}
		b = &bucket{start: now}
		l.buckets[ip] = b
	}
	b.n++
	if b.n > l.max {
		l.limited.Add(1)
		return b.start.Add(l.window).Sub(now), true
	}
	return 0, false
}

// sweep drops buckets whose window has ended. The caller holds l.mu.
func (l *FailureLimiter) sweep(now time.Time) {
	for ip, b := range l.buckets {
		if now.Sub(b.start) >= l.window {
			delete(l.buckets, ip)
		}
	}
}

// ClientIP says which address a request came from, for rate limiting only.
// With no header configured it is the connection's address. Behind a reverse
// proxy every connection comes from the proxy, so set header to the one your
// proxy fills in (X-Forwarded-For, X-Real-IP, CF-Connecting-IP). With
// X-Forwarded-For the last entry is used: that is the one your own proxy
// appended, while earlier ones can be forged by the caller. Only configure a
// header that your proxy overwrites or appends to.
func ClientIP(r *http.Request, header string) string {
	remote, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		remote = r.RemoteAddr
	}
	if header == "" {
		return remote
	}
	v := strings.TrimSpace(r.Header.Get(header))
	if v == "" {
		return remote
	}
	if i := strings.LastIndexByte(v, ','); i >= 0 {
		v = strings.TrimSpace(v[i+1:])
	}
	if net.ParseIP(v) == nil {
		return remote
	}
	return v
}
