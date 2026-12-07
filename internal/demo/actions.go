package demo

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// Action is one thing the dashboard's "Try it" buttons can make happen
// immediately, instead of waiting for the scripted agents.
type Action struct {
	Name  string `json:"name"`
	Label string `json:"label"`
	Help  string `json:"help"`
}

// Actions lists the buttons, in the order they are shown.
var Actions = []Action{
	{"ok", "Send healthy calls", "Three normal calls. Spend and call counts go up, nothing is blocked."},
	{"loop", "Make an agent loop", "One run repeats the same call. Bellwether blocks it and raises a loop incident."},
	{"budget", "Blow a budget", "Calls an expensive model until the project's daily budget is gone."},
	{"badkey", "Guess wrong keys", "Sends wrong keys until the address is rate limited. Your real traffic is unaffected."},
}

// Controls serves the demo buttons. It is only ever mounted by `bellwether
// demo`, never in a normal run, and it needs the demo read key, so a web page
// on another site cannot press the buttons.
type Controls struct {
	GatewayURL string
	n          atomic.Int64
	agent      *agent
}

// NewControls builds the handler for a demo gateway at gatewayURL.
func NewControls(gatewayURL string) *Controls {
	return &Controls{
		GatewayURL: gatewayURL,
		agent:      &agent{c: Config{GatewayURL: gatewayURL, Pace: 1}, client: &http.Client{Timeout: 30 * time.Second}},
	}
}

func (c *Controls) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Bellwether-Key")), []byte(AllReadKey())) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/demo/")
	switch {
	case path == "actions" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"actions": Actions})
	case strings.HasPrefix(path, "action/") && r.Method == http.MethodPost:
		msg, err := c.Do(r.Context(), strings.TrimPrefix(path, "action/"))
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not found"}`))
	}
}

// Do performs one action and describes what happened, in plain words.
func (c *Controls) Do(ctx context.Context, name string) (string, error) {
	a, id := c.agent, c.n.Add(1)
	switch name {
	case "ok":
		for i := 0; i < 3; i++ {
			a.call(ctx, ProjectSupport, fmt.Sprintf("click-%d", id), openAIPath, chatBody("gpt-4o-mini", false, fmt.Sprintf("hello %d-%d", id, i)))
		}
		return "Sent 3 healthy calls to " + ProjectSupport + ".", nil

	case "loop":
		body := chatBody("gpt-4o-mini", false, "find the quarterly report")
		run := fmt.Sprintf("click-loop-%d", id)
		for i := 1; i <= 12; i++ {
			if a.call(ctx, ProjectResearch, run, openAIPath, body) == http.StatusTooManyRequests {
				return fmt.Sprintf("The same call was sent %d times. Call %d was blocked: look for a loop incident on %s.", i, i, ProjectResearch), nil
			}
		}
		return "", fmt.Errorf("12 identical calls were never blocked: the loop breaker is not working")

	case "budget":
		for i := 1; i <= 40; i++ {
			text := fmt.Sprintf("analyse dataset %d-%d", id, i)
			if a.call(ctx, ProjectBudget, "click-budget", anthropicPath, chatBody("claude-opus-4-20250514", false, text)) == http.StatusTooManyRequests {
				if i == 1 {
					return ProjectBudget + " is already over its $" + BudgetUSD + " daily budget, so the very first call was refused. Budgets reset at 00:00 UTC, or restart the demo to try again.", nil
				}
				return fmt.Sprintf("Spent the $%s daily budget of %s in %d calls; call %d was refused.", BudgetUSD, ProjectBudget, i-1, i), nil
			}
		}
		return "The budget was not reached in 40 calls. It may already be reset, or the budget setting is not applied.", nil

	case "badkey":
		for i := 1; i <= 60; i++ {
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, c.GatewayURL+openAIPath, strings.NewReader(chatBody("gpt-4o-mini", false, "x")))
			req.Header.Set("X-Bellwether-Key", fmt.Sprintf("bw_live_%040d", i))
			resp, err := a.client.Do(req)
			if err != nil {
				return "", err
			}
			resp.Body.Close()
			if resp.StatusCode == http.StatusTooManyRequests {
				if i == 1 {
					return "This address is already rate limited from earlier wrong keys (429). Right keys still work; the limit lifts after a minute.", nil
				}
				return fmt.Sprintf("%d wrong keys were refused (401), then the address was rate limited (429). Right keys still work.", i-1), nil
			}
		}
		return "", fmt.Errorf("60 wrong keys were never rate limited: the login limiter is not working")
	}
	return "", fmt.Errorf("unknown action %q", name)
}
