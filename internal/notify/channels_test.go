package notify

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type capture struct {
	mu   sync.Mutex
	body []byte
	hdr  http.Header
}

func (c *capture) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.body, c.hdr = b, r.Header.Clone()
		c.mu.Unlock()
	})
}

func TestTeamsSendsAnAdaptiveCardWithOneBlockPerLine(t *testing.T) {
	var c capture
	srv := httptest.NewServer(c.handler())
	defer srv.Close()

	h := NewTeams(srv.URL, 10, nil)
	h.Start()
	h.Notify(testIncident)
	closeAndWait(h)

	var p struct {
		Type        string `json:"type"`
		Attachments []struct {
			ContentType string `json:"contentType"`
			Content     struct {
				Type string           `json:"type"`
				Body []map[string]any `json:"body"`
			} `json:"content"`
		} `json:"attachments"`
	}
	if err := json.Unmarshal(c.body, &p); err != nil {
		t.Fatal(err)
	}
	if p.Type != "message" || len(p.Attachments) != 1 ||
		p.Attachments[0].ContentType != "application/vnd.microsoft.card.adaptive" ||
		p.Attachments[0].Content.Type != "AdaptiveCard" {
		t.Fatalf("wrong envelope: %s", c.body)
	}
	body := p.Attachments[0].Content.Body
	if len(body) < 5 {
		t.Fatalf("want one text block per line, got %d: %s", len(body), c.body)
	}
	all := string(c.body)
	for _, want := range []string{"Daily budget reached", "varun0856", "$5.02"} {
		if !strings.Contains(all, want) {
			t.Errorf("card missing %q", want)
		}
	}
	if strings.Contains(all, ":rotating_light:") || strings.Contains(all, "`") {
		t.Error("Slack markup leaked into the Teams card")
	}
}

func TestWebhookBodyIsStableJSON(t *testing.T) {
	var c capture
	srv := httptest.NewServer(c.handler())
	defer srv.Close()

	h := NewWebhook(srv.URL, "", 10, nil)
	h.Start()
	h.Notify(testIncident)
	h.NotifyPostmortem(testIncident, "The agent repeated one search.")
	closeAndWait(h)

	var got map[string]any
	if err := json.Unmarshal(c.body, &got); err != nil { // last message is the postmortem
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"event": "postmortem", "reason": "budget_exceeded", "project": "varun0856",
		"run": "varun0856/run1", "time": "2026-12-03T12:00:00Z", "postmortem": "The agent repeated one search.",
	} {
		if got[k] != want {
			t.Errorf("%s = %v, want %q", k, got[k], want)
		}
	}
	if c.hdr.Get("X-Bellwether-Signature") != "" {
		t.Error("an unsigned webhook must not send a signature")
	}
}

func TestWebhookSignatureCanBeVerified(t *testing.T) {
	var c capture
	srv := httptest.NewServer(c.handler())
	defer srv.Close()

	h := NewWebhook(srv.URL, "a-long-shared-secret", 10, nil)
	h.Start()
	h.Notify(testIncident)
	closeAndWait(h)

	ts := c.hdr.Get("X-Bellwether-Timestamp")
	mac := hmac.New(sha256.New, []byte("a-long-shared-secret"))
	mac.Write([]byte(ts + "."))
	mac.Write(c.body)
	if want := "sha256=" + hex.EncodeToString(mac.Sum(nil)); c.hdr.Get("X-Bellwether-Signature") != want {
		t.Fatalf("signature %q does not match %q", c.hdr.Get("X-Bellwether-Signature"), want)
	}
	if d := time.Since(time.Unix(mustInt(t, ts), 0)); d < 0 || d > time.Minute {
		t.Errorf("timestamp is %s old", d)
	}
}

func mustInt(t *testing.T, s string) int64 {
	t.Helper()
	var n int64
	for _, r := range s {
		if r < '0' || r > '9' {
			t.Fatalf("not a unix time: %q", s)
		}
		n = n*10 + int64(r-'0')
	}
	return n
}

func TestSetReachesEveryChannelAndOneFailureDoesNotBlockTheOthers(t *testing.T) {
	var c capture
	good := httptest.NewServer(c.handler())
	defer good.Close()
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(400) }))
	defer bad.Close()

	broken, ok := NewTeams(bad.URL, 10, nil), NewWebhook(good.URL, "", 10, nil)
	broken.backoff, ok.backoff = time.Millisecond, time.Millisecond
	set := Set{broken, ok}
	for _, h := range set {
		h.Start()
	}
	if !set.Notify(testIncident) {
		t.Fatal("no channel accepted the alert")
	}
	closeAndWait2(set)

	if ok.Sent() != 1 || broken.Failed() != 1 {
		t.Fatalf("webhook sent=%d, teams failed=%d", ok.Sent(), broken.Failed())
	}
}

func closeAndWait2(set Set) {
	for _, h := range set {
		closeAndWait(h)
	}
}
