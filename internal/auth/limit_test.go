package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func limiterAt(max int, clock *time.Time) *FailureLimiter {
	l := NewFailureLimiter(max, time.Minute)
	l.now = func() time.Time { return *clock }
	return l
}

func TestLimiterAllowsUpToMaxThenLimitsUntilTheWindowEnds(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	l := limiterAt(3, &now)
	for i := 1; i <= 3; i++ {
		if _, limited := l.Fail("1.2.3.4"); limited {
			t.Fatalf("failure %d must not be limited", i)
		}
	}
	now = now.Add(20 * time.Second)
	wait, limited := l.Fail("1.2.3.4")
	if !limited || wait != 40*time.Second {
		t.Fatalf("4th failure: limited=%v wait=%v, want limited for the 40s left", limited, wait)
	}
	if _, limited := l.Fail("5.6.7.8"); limited {
		t.Fatal("another address must not be affected")
	}
	now = now.Add(41 * time.Second) // window over
	if _, limited := l.Fail("1.2.3.4"); limited {
		t.Fatal("the window must reset")
	}
	if l.Limited() != 1 {
		t.Fatalf("limited = %d", l.Limited())
	}
}

func TestNilLimiterNeverLimits(t *testing.T) {
	var l *FailureLimiter
	if _, limited := l.Fail("x"); limited || l.Limited() != 0 {
		t.Fatal("a nil limiter is off")
	}
	if NewFailureLimiter(0, time.Minute) != nil {
		t.Fatal("max 0 must disable the limiter")
	}
}

func TestLimiterTableIsBounded(t *testing.T) {
	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	l := limiterAt(1, &now)
	for i := 0; i < maxBuckets+500; i++ {
		l.Fail(string(rune('a'+i%26)) + string(rune(i)) + "x" + time.Duration(i).String())
	}
	l.mu.Lock()
	n := len(l.buckets)
	l.mu.Unlock()
	if n > maxBuckets {
		t.Fatalf("%d buckets: memory must stay bounded", n)
	}
	now = now.Add(2 * time.Minute) // everything expired
	l.Fail("fresh")
	l.mu.Lock()
	n = len(l.buckets)
	l.mu.Unlock()
	if n > maxBuckets {
		t.Fatalf("%d buckets after expiry", n)
	}
}

func TestClientIP(t *testing.T) {
	mk := func(remote string, hdr ...string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = remote
		for i := 0; i+1 < len(hdr); i += 2 {
			r.Header.Set(hdr[i], hdr[i+1])
		}
		return r
	}
	cases := []struct {
		name   string
		r      *http.Request
		header string
		want   string
	}{
		{"connection address by default", mk("9.9.9.9:5555", "X-Forwarded-For", "1.1.1.1"), "", "9.9.9.9"},
		{"x-forwarded-for uses the last entry", mk("127.0.0.1:1", "X-Forwarded-For", "6.6.6.6, 1.2.3.4"), "X-Forwarded-For", "1.2.3.4"},
		{"single value header", mk("127.0.0.1:1", "CF-Connecting-IP", "2.2.2.2"), "CF-Connecting-IP", "2.2.2.2"},
		{"missing header falls back", mk("127.0.0.1:1"), "X-Forwarded-For", "127.0.0.1"},
		{"garbage falls back", mk("127.0.0.1:1", "X-Forwarded-For", "not-an-ip"), "X-Forwarded-For", "127.0.0.1"},
		{"ipv6", mk("[::1]:80"), "", "::1"},
	}
	for _, c := range cases {
		if got := ClientIP(c.r, c.header); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}
