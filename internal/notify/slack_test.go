package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Varun0856/bellwether/internal/guard"
)

var testIncident = guard.Incident{
	Reason:  guard.ReasonBudget,
	Project: "varun0856",
	Key:     "varun0856/run1",
	Detail:  "spent $5.02 of the $5.00 daily budget",
	Time:    time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC),
}

func started(t *testing.T, url string, buf *bytes.Buffer) *Slack {
	t.Helper()
	var logger *slog.Logger
	if buf != nil {
		logger = slog.New(slog.NewTextHandler(buf, nil))
	}
	s := NewSlack(url, 10, logger)
	s.backoff = time.Millisecond // keep retry tests fast
	s.Start()
	return s
}

func closeAndWait(s *Slack) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	s.Close(ctx)
}

func TestDeliversFormattedMessage(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]string
		json.NewDecoder(r.Body).Decode(&p)
		got = p["text"]
	}))
	defer srv.Close()

	s := started(t, srv.URL, nil)
	s.Notify(testIncident)
	closeAndWait(s)

	for _, want := range []string{"Daily budget reached", "varun0856", "$5.02", "00:00 UTC"} {
		if !strings.Contains(got, want) {
			t.Errorf("message missing %q:\n%s", want, got)
		}
	}
	if s.Sent() != 1 {
		t.Fatalf("sent = %d", s.Sent())
	}
}

func TestPostmortemIsDeliveredAsFollowUp(t *testing.T) {
	var texts []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p map[string]string
		json.NewDecoder(r.Body).Decode(&p)
		texts = append(texts, p["text"])
	}))
	defer srv.Close()

	s := started(t, srv.URL, nil)
	s.Notify(testIncident)
	s.NotifyPostmortem(testIncident, "*What happened* it spent a lot. <!channel> & more")
	closeAndWait(s)

	if len(texts) != 2 || !strings.Contains(texts[0], "Daily budget reached") {
		t.Fatalf("alert must come first: %v", texts)
	}
	pm := texts[1]
	for _, want := range []string{"postmortem", "varun0856", "*What happened* it spent a lot."} {
		if !strings.Contains(pm, want) {
			t.Errorf("postmortem message missing %q:\n%s", want, pm)
		}
	}
	if strings.Contains(pm, "<!channel>") || strings.Contains(pm, "& more") {
		t.Errorf("model text must be escaped so it cannot ping a channel:\n%s", pm)
	}
}

func TestPostmortemIsTruncated(t *testing.T) {
	msg := FormatPostmortem(testIncident, strings.Repeat("a", 10000))
	if len(msg) > maxPostmortemChars+300 || !strings.HasSuffix(msg, "...") {
		t.Fatalf("unexpected length %d", len(msg))
	}
}

func TestRetriesServerErrorsThenSucceeds(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()

	s := started(t, srv.URL, nil)
	s.Notify(testIncident)
	closeAndWait(s)

	if calls.Load() != 3 || s.Sent() != 1 || s.Failed() != 0 {
		t.Fatalf("calls=%d sent=%d failed=%d", calls.Load(), s.Sent(), s.Failed())
	}
}

func TestDoesNotRetryClientErrors(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(404) // for example a revoked webhook
	}))
	defer srv.Close()

	s := started(t, srv.URL, nil)
	s.Notify(testIncident)
	closeAndWait(s)

	if calls.Load() != 1 || s.Failed() != 1 {
		t.Fatalf("calls=%d failed=%d", calls.Load(), s.Failed())
	}
}

func TestGivesUpAfterMaxAttempts(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(503)
	}))
	defer srv.Close()

	s := started(t, srv.URL, nil)
	s.Notify(testIncident)
	closeAndWait(s)

	if calls.Load() != maxAttempts || s.Failed() != 1 {
		t.Fatalf("calls=%d failed=%d", calls.Load(), s.Failed())
	}
}

func TestNotifyNeverBlocksWhenFull(t *testing.T) {
	s := NewSlack("http://127.0.0.1:1", 1, nil) // not started: the queue fills up
	done := make(chan struct{})
	go func() {
		for i := 0; i < 50; i++ {
			s.Notify(testIncident)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Notify blocked on a full queue")
	}
	if s.Dropped() != 49 {
		t.Fatalf("dropped = %d, want 49", s.Dropped())
	}
}

func TestCloseDrainsQueue(t *testing.T) {
	var calls atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer srv.Close()

	s := started(t, srv.URL, nil)
	for i := 0; i < 5; i++ {
		s.Notify(testIncident)
	}
	closeAndWait(s)
	if calls.Load() != 5 {
		t.Fatalf("delivered %d of 5", calls.Load())
	}
	if s.Notify(testIncident) || s.NotifyPostmortem(testIncident, "x") {
		t.Fatal("sending after Close must be rejected, not panic")
	}
}

func TestWebhookSecretNeverLogged(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	secretURL := srv.URL + "/services/T000/B000/SUPERSECRETTOKEN"
	srv.Close() // connection refused: the error would normally contain the URL

	var buf bytes.Buffer
	s := started(t, secretURL, &buf)
	s.Notify(testIncident)
	closeAndWait(s)

	if s.Failed() != 1 {
		t.Fatalf("failed = %d, want 1", s.Failed())
	}
	if strings.Contains(buf.String(), "SUPERSECRETTOKEN") {
		t.Fatalf("webhook secret leaked into logs:\n%s", buf.String())
	}
	if buf.Len() == 0 {
		t.Fatal("expected a warning to be logged")
	}
}

func TestFormatEscapesMarkup(t *testing.T) {
	inc := testIncident
	inc.Project = "<!channel> a&b `x`"
	msg := Format(inc)
	for _, bad := range []string{"<!channel>", "a&b", "`x`"} {
		if strings.Contains(msg, bad) {
			t.Errorf("message must escape %q:\n%s", bad, msg)
		}
	}
	if !strings.Contains(msg, "&lt;!channel&gt; a&amp;b 'x'") {
		t.Errorf("unexpected escaping:\n%s", msg)
	}
}

func TestLoopMessage(t *testing.T) {
	msg := Format(guard.Incident{Reason: guard.ReasonLoop, Project: "p", Key: "p/r", Detail: "10 identical calls", Time: time.Now()})
	if !strings.Contains(msg, "possible loop") || !strings.Contains(msg, "cooldown") {
		t.Fatalf("unexpected loop message:\n%s", msg)
	}
}
