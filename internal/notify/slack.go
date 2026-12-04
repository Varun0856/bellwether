// Package notify tells people about incidents. It runs off the request path:
// Notify only queues a message and a background goroutine delivers it, so a
// slow or broken Slack can never delay or fail an agent's call.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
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

// queued is one message waiting for delivery.
type queued struct {
	text string
	kind string // for logs: the incident reason, or "postmortem"
}

// Slack delivers messages to a Slack incoming webhook.
type Slack struct {
	webhook string // a secret: never log it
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

// NewSlack creates a notifier. buffer is how many messages may wait in the queue.
func NewSlack(webhookURL string, buffer int, logger *slog.Logger) *Slack {
	if logger == nil {
		logger = slog.Default()
	}
	if buffer < 1 {
		buffer = 1
	}
	return &Slack{
		webhook: webhookURL,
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
func (s *Slack) Start() {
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
func (s *Slack) Notify(inc guard.Incident) bool {
	return s.enqueue(queued{text: Format(inc), kind: string(inc.Reason)})
}

// NotifyPostmortem queues the written postmortem for an incident.
func (s *Slack) NotifyPostmortem(inc guard.Incident, text string) bool {
	return s.enqueue(queued{text: FormatPostmortem(inc, text), kind: "postmortem"})
}

func (s *Slack) enqueue(m queued) bool {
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
func (s *Slack) Close(ctx context.Context) {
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

// Sent, Failed and Dropped report delivery counts.
func (s *Slack) Sent() int64    { return s.sent.Load() }
func (s *Slack) Failed() int64  { return s.failed.Load() }
func (s *Slack) Dropped() int64 { return s.dropped.Load() }

func (s *Slack) deliver(m queued) {
	body, err := json.Marshal(map[string]string{"text": m.text})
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
			s.log.Warn("slack message not delivered", "kind", m.kind, "error", err.Error())
			return
		}
		time.Sleep(s.backoff * time.Duration(1<<(attempt-1)))
	}
}

// post sends one request. retry says whether trying again could help.
func (s *Slack) post(body []byte) (retry bool, err error) {
	req, err := http.NewRequest(http.MethodPost, s.webhook, bytes.NewReader(body))
	if err != nil {
		return false, errors.New("invalid webhook URL")
	}
	req.Header.Set("Content-Type", "application/json")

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
		return true, fmt.Errorf("slack returned status %d", resp.StatusCode)
	default:
		return false, fmt.Errorf("slack returned status %d", resp.StatusCode)
	}
}

func title(r guard.Reason) string {
	switch r {
	case guard.ReasonBudget:
		return "Daily budget reached"
	case guard.ReasonLoop:
		return "Run paused: possible loop"
	}
	return "Incident"
}

// Format builds the instant alert for an incident.
func Format(inc guard.Incident) string {
	action := ""
	switch inc.Reason {
	case guard.ReasonBudget:
		action = "Calls from this project are blocked until 00:00 UTC. If this was expected, raise its limit in BELLWETHER_PROJECT_BUDGETS_USD."
	case guard.ReasonLoop:
		action = "Calls on this run are blocked until the cooldown ends. Check what the agent is repeating."
	}
	return fmt.Sprintf(":rotating_light: *Bellwether: %s*\nProject: `%s`\nRun: `%s`\n%s\n%s\nTime: %s",
		title(inc.Reason), escape(inc.Project), escape(inc.Key), escape(inc.Detail), action,
		inc.Time.UTC().Format("2006-01-02 15:04:05 UTC"))
}

// FormatPostmortem builds the follow-up message carrying the written postmortem.
func FormatPostmortem(inc guard.Incident, text string) string {
	text = strings.TrimSpace(text)
	if r := []rune(text); len(r) > maxPostmortemChars {
		text = string(r[:maxPostmortemChars]) + "..."
	}
	return fmt.Sprintf(":memo: *Bellwether postmortem: %s*\nProject: `%s`\n\n%s",
		title(inc.Reason), escape(inc.Project), escape(text))
}

// escape makes text safe inside a Slack message: Slack treats & < > as markup,
// and a backtick would end our inline code span early.
func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "`", "'").Replace(s)
}
