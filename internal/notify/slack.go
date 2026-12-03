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

const maxAttempts = 3

// Slack delivers incidents to a Slack incoming webhook.
type Slack struct {
	webhook string // a secret: never log it
	client  *http.Client
	log     *slog.Logger
	backoff time.Duration // base delay between retries

	ch   chan guard.Incident
	wg   sync.WaitGroup
	once sync.Once
	mu   sync.RWMutex // guards closed against send-on-closed-channel
	done bool

	sent    atomic.Int64
	failed  atomic.Int64
	dropped atomic.Int64
}

// NewSlack creates a notifier. buffer is how many alerts may wait in the queue.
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
		ch:      make(chan guard.Incident, buffer),
	}
}

// Start launches the delivery goroutine.
func (s *Slack) Start() {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		for inc := range s.ch {
			s.deliver(inc)
		}
	}()
}

// Notify queues an incident without ever blocking. It reports whether the
// incident was accepted.
func (s *Slack) Notify(inc guard.Incident) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.done {
		s.dropped.Add(1)
		return false
	}
	select {
	case s.ch <- inc:
		return true
	default:
		s.dropped.Add(1)
		return false
	}
}

// Close stops accepting incidents and delivers what is queued, until ctx ends.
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

func (s *Slack) deliver(inc guard.Incident) {
	body, err := json.Marshal(map[string]string{"text": Format(inc)})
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
			s.log.Warn("slack alert not delivered", "reason", string(inc.Reason), "error", err.Error())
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

// Format builds the Slack message for an incident.
func Format(inc guard.Incident) string {
	title, action := "Incident", ""
	switch inc.Reason {
	case guard.ReasonBudget:
		title = "Daily budget reached"
		action = "Calls from this project are blocked until 00:00 UTC. If this was expected, raise its limit in BELLWETHER_PROJECT_BUDGETS_USD."
	case guard.ReasonLoop:
		title = "Run paused: possible loop"
		action = "Calls on this run are blocked until the cooldown ends. Check what the agent is repeating."
	}
	return fmt.Sprintf(":rotating_light: *Bellwether: %s*\nProject: `%s`\nRun: `%s`\n%s\n%s\nTime: %s",
		title, escape(inc.Project), escape(inc.Key), escape(inc.Detail), action,
		inc.Time.UTC().Format("2006-01-02 15:04:05 UTC"))
}

// escape makes text safe inside a Slack message: Slack treats & < > as markup,
// and a backtick would end our inline code span early.
func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "`", "'").Replace(s)
}
