// Package notify tells people about incidents through Slack, Microsoft Teams
// or a generic signed webhook. It runs off the request path: Notify only
// queues a message and a background goroutine delivers it, so a slow or
// broken channel can never delay or fail an agent's call.
package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Varun0856/bellwether/internal/guard"
)

const (
	maxAttempts = 3
	// maxPostmortemChars keeps a runaway model reply from flooding a channel.
	maxPostmortemChars = 3000
)

// queued is one message waiting for delivery. It keeps the incident rather
// than finished text, because each channel words and shapes it differently.
type queued struct {
	kind       string // for logs: the incident reason, or "postmortem"
	inc        guard.Incident
	postmortem string // set only for a postmortem message
}

// Hook delivers messages to one webhook: Slack, Teams or a generic receiver.
type Hook struct {
	name    string // "slack", "teams" or "webhook": for logs and metrics
	webhook string // a secret: never log it
	secret  string // signs generic webhook bodies; empty means unsigned
	encode  func(queued) ([]byte, error)
	client  *http.Client
	log     *slog.Logger
	backoff time.Duration // base delay between retries

	ch   chan queued
	wg   sync.WaitGroup
	once sync.Once
	mu   sync.RWMutex // guards done against send-on-closed-channel
	done bool

	sent    atomic.Int64
	failed  atomic.Int64
	dropped atomic.Int64
}

// Slack is the original name of Hook, kept so existing code and tests read the same.
type Slack = Hook

// NewSlack creates a Slack notifier. buffer is how many messages may wait in the queue.
func NewSlack(webhookURL string, buffer int, logger *slog.Logger) *Hook {
	return newHook("slack", webhookURL, "", encodeSlack, buffer, logger)
}

// NewTeams creates a Microsoft Teams notifier for a "Workflows" webhook.
func NewTeams(webhookURL string, buffer int, logger *slog.Logger) *Hook {
	return newHook("teams", webhookURL, "", encodeTeams, buffer, logger)
}

// NewWebhook creates a generic JSON webhook notifier. With a non-empty secret
// every request is signed so the receiver can check it came from Bellwether.
func NewWebhook(webhookURL, secret string, buffer int, logger *slog.Logger) *Hook {
	return newHook("webhook", webhookURL, secret, encodeGeneric, buffer, logger)
}

func newHook(name, webhookURL, secret string, enc func(queued) ([]byte, error), buffer int, logger *slog.Logger) *Hook {
	if logger == nil {
		logger = slog.Default()
	}
	if buffer < 1 {
		buffer = 1
	}
	return &Hook{
		name:    name,
		webhook: webhookURL,
		secret:  secret,
		encode:  enc,
		client: &http.Client{
			Timeout: 10 * time.Second,
			// A webhook should answer directly. Never follow a redirect to
			// some other host with our message.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		log:     logger,
		backoff: time.Second,
		ch:      make(chan queued, buffer),
	}
}

// Start launches the delivery goroutine.
func (s *Hook) Start() {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for m := range s.ch {
			s.deliver(m)
		}
	}()
}

// Notify queues an incident alert without ever blocking. It reports whether
// the alert was accepted.
func (s *Hook) Notify(inc guard.Incident) bool {
	return s.enqueue(queued{inc: inc, kind: string(inc.Reason)})
}

// NotifyPostmortem queues the written postmortem for an incident.
func (s *Hook) NotifyPostmortem(inc guard.Incident, text string) bool {
	return s.enqueue(queued{inc: inc, postmortem: text, kind: "postmortem"})
}

func (s *Hook) enqueue(m queued) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.done {
		s.dropped.Add(1)
		return false
	}
	select {
	case s.ch <- m:
		return true
	default:
		s.dropped.Add(1)
		return false
	}
}

// Close stops accepting messages and delivers what is queued, until ctx ends.
func (s *Hook) Close(ctx context.Context) {
	s.once.Do(func() {
		s.mu.Lock()
		s.done = true
		close(s.ch)
		s.mu.Unlock()
	})
	finished := make(chan struct{})
	go func() { s.wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-ctx.Done():
	}
}

// Name says which channel this is: "slack", "teams" or "webhook".
func (s *Hook) Name() string { return s.name }

// Sent, Failed and Dropped report delivery counts.
func (s *Hook) Sent() int64    { return s.sent.Load() }
func (s *Hook) Failed() int64  { return s.failed.Load() }
func (s *Hook) Dropped() int64 { return s.dropped.Load() }

func (s *Hook) deliver(m queued) {
	body, err := s.encode(m)
	if err != nil {
		s.failed.Add(1)
		return
	}
	for attempt := 1; ; attempt++ {
		retry, err := s.post(body)
		if err == nil {
			s.sent.Add(1)
			return
		}
		if !retry || attempt == maxAttempts {
			s.failed.Add(1)
			s.log.Warn(s.name+" message not delivered", "kind", m.kind, "error", err.Error())
			return
		}
		time.Sleep(s.backoff * time.Duration(1<<(attempt-1)))
	}
}

// post sends one request. retry says whether trying again could help.
func (s *Hook) post(body []byte) (retry bool, err error) {
	req, err := http.NewRequest(http.MethodPost, s.webhook, bytes.NewReader(body))
	if err != nil {
		return false, errors.New("invalid webhook URL")
	}
	req.Header.Set("Content-Type", "application/json")
	if s.secret != "" {
		// Sign "timestamp.body" so a captured request cannot be replayed later.
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		mac := hmac.New(sha256.New, []byte(s.secret))
		mac.Write([]byte(ts + "."))
		mac.Write(body)
		req.Header.Set("X-Bellwether-Timestamp", ts)
		req.Header.Set("X-Bellwether-Signature", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}

	resp, err := s.client.Do(req)
	if err != nil {
		// net/http errors include the full URL, which contains the secret.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return true, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		return false, nil
	case resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500:
		return true, fmt.Errorf("%s returned status %d", s.name, resp.StatusCode)
	default:
		return false, fmt.Errorf("%s returned status %d", s.name, resp.StatusCode)
	}
}

func title(r guard.Reason) string {
	switch r {
	case guard.ReasonBudget:
		return "Daily budget reached"
	case guard.ReasonLoop:
		return "Run paused: possible loop"
	case guard.ReasonBudgetWarning:
		return "Budget warning"
	case guard.ReasonUnpriced:
		return "Model not in the price table"
	}
	return "Incident"
}

// action is the one-line advice that goes with an incident.
func action(r guard.Reason) string {
	switch r {
	case guard.ReasonBudget:
		return "Calls from this project are blocked until 00:00 UTC. If this was expected, raise its limit in BELLWETHER_PROJECT_BUDGETS_USD."
	case guard.ReasonLoop:
		return "Calls on this run are blocked until the cooldown ends. Check what the agent is repeating."
	case guard.ReasonBudgetWarning:
		return "Calls are still allowed. Calls will be blocked when the budget is reached."
	case guard.ReasonUnpriced:
		return "Calls are not affected."
	}
	return ""
}

func stamp(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") }

// Format builds the instant alert for an incident, in Slack markup.
func Format(inc guard.Incident) string {
	return fmt.Sprintf(":rotating_light: *Bellwether: %s*\nProject: `%s`\nRun: `%s`\n%s\n%s\nTime: %s",
		title(inc.Reason), escape(inc.Project), escape(inc.Key), escape(inc.Detail), action(inc.Reason), stamp(inc.Time))
}

// clip keeps a runaway model reply from flooding a channel.
func clip(text string) string {
	text = strings.TrimSpace(text)
	if r := []rune(text); len(r) > maxPostmortemChars {
		text = string(r[:maxPostmortemChars]) + "..."
	}
	return text
}

// FormatPostmortem builds the follow-up message carrying the written postmortem.
func FormatPostmortem(inc guard.Incident, text string) string {
	return fmt.Sprintf(":memo: *Bellwether postmortem: %s*\nProject: `%s`\n\n%s",
		title(inc.Reason), escape(inc.Project), escape(clip(text)))
}

func encodeSlack(m queued) ([]byte, error) {
	text := Format(m.inc)
	if m.kind == "postmortem" {
		text = FormatPostmortem(m.inc, m.postmortem)
	}
	return json.Marshal(map[string]string{"text": text})
}

// lines is the plain-text form used by Teams and the generic webhook.
func lines(m queued) []string {
	inc := m.inc
	if m.kind == "postmortem" {
		return []string{"Bellwether postmortem: " + title(inc.Reason), "Project: " + inc.Project, clip(m.postmortem)}
	}
	out := []string{"Bellwether: " + title(inc.Reason), "Project: " + inc.Project, "Run: " + inc.Key, inc.Detail}
	if a := action(inc.Reason); a != "" {
		out = append(out, a)
	}
	return append(out, "Time: "+stamp(inc.Time))
}

// encodeTeams builds the Adaptive Card a Teams "Workflows" webhook expects.
// Each line is its own text block, because Teams ignores bare line breaks.
func encodeTeams(m queued) ([]byte, error) {
	var body []map[string]any
	for i, l := range lines(m) {
		b := map[string]any{"type": "TextBlock", "text": l, "wrap": true}
		if i == 0 {
			b["weight"], b["size"] = "Bolder", "Medium"
		}
		body = append(body, b)
	}
	return json.Marshal(map[string]any{
		"type": "message",
		"attachments": []map[string]any{{
			"contentType": "application/vnd.microsoft.card.adaptive",
			"content": map[string]any{
				"$schema": "http://adaptivecards.io/schemas/adaptive-card.json",
				"type":    "AdaptiveCard",
				"version": "1.4",
				"body":    body,
			},
		}},
	})
}

// encodeGeneric is the stable machine-readable shape for Zapier, n8n, PagerDuty
// bridges and the like. Fields are only ever added, never renamed.
func encodeGeneric(m queued) ([]byte, error) {
	ev := map[string]any{
		"event":   "incident",
		"reason":  string(m.inc.Reason),
		"project": m.inc.Project,
		"run":     m.inc.Key,
		"detail":  m.inc.Detail,
		"time":    m.inc.Time.UTC().Format(time.RFC3339),
		"message": strings.Join(lines(queued{kind: string(m.inc.Reason), inc: m.inc}), "\n"),
	}
	if m.kind == "postmortem" {
		ev["event"] = "postmortem"
		ev["postmortem"] = clip(m.postmortem)
		ev["message"] = strings.Join(lines(m), "\n")
	}
	return json.Marshal(ev)
}

// escape makes text safe inside a Slack message: Slack treats & < > as markup,
// and a backtick would end our inline code span early.
func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "`", "'").Replace(s)
}

// Set sends every message to each configured channel.
type Set []*Hook

// Notify queues the alert on every channel and reports whether any accepted it.
func (set Set) Notify(inc guard.Incident) bool {
	ok := false
	for _, h := range set {
		ok = h.Notify(inc) || ok
	}
	return ok
}

// NotifyPostmortem queues the postmortem on every channel.
func (set Set) NotifyPostmortem(inc guard.Incident, text string) bool {
	ok := false
	for _, h := range set {
		ok = h.NotifyPostmortem(inc, text) || ok
	}
	return ok
}

// Close stops every channel, delivering what is queued until ctx ends.
func (set Set) Close(ctx context.Context) {
	var wg sync.WaitGroup
	for _, h := range set {
		wg.Add(1)
		go func() { defer wg.Done(); h.Close(ctx) }()
	}
	wg.Wait()
}
