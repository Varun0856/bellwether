package demo

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/Varun0856/bellwether/internal/auth"
)

// The three demo projects, each with a different story.
const (
	// ProjectSupport behaves well: steady, varied traffic.
	ProjectSupport = "demo-support-agent"
	// ProjectResearch gets stuck repeating one call, which trips the loop breaker.
	ProjectResearch = "demo-research-agent"
	// ProjectBudget spends on an expensive model until its tiny budget is gone.
	ProjectBudget = "demo-budget-test"
)

// Projects lists the demo projects in a fixed order.
var Projects = []string{ProjectSupport, ProjectResearch, ProjectBudget}

// BudgetUSD is the demo budget for ProjectBudget, small enough to trip in a
// couple of calls with the expensive model.
const BudgetUSD = "0.05"

// GatewayKey and ReadKey return the fixed demo keys. They are public on
// purpose, so the demo needs no setup, and they are only for the demo: never
// expose a demo gateway to a network.
func GatewayKey(project string) string { return demoKey(auth.Prefix, project) }
func ReadKey(project string) string    { return demoKey(auth.ReadPrefix, project) }

func demoKey(prefix, project string) string {
	sum := sha256.Sum256([]byte("bellwether-demo-" + prefix + project))
	return prefix + hex.EncodeToString(sum[:20])
}

// KeysEnv and ReadKeysEnv format the demo keys for BELLWETHER_KEYS and
// BELLWETHER_READ_KEYS.
func KeysEnv() string { return keysEnv(GatewayKey) }
func ReadKeysEnv() string {
	return keysEnv(ReadKey) + "," + auth.AllProjects + ":" + auth.Hash(AllReadKey())
}

// AllReadKey is the demo read key that sees every demo project, which is the
// one the dashboard needs to show all three agents at once.
func AllReadKey() string { return ReadKey(auth.AllProjects) }

func keysEnv(key func(string) string) string {
	parts := make([]string, len(Projects))
	for i, p := range Projects {
		parts[i] = p + ":" + auth.Hash(key(p))
	}
	return strings.Join(parts, ",")
}

// Config says where the scripted agents send their calls.
type Config struct {
	GatewayURL string    // such as http://127.0.0.1:8080
	Out        io.Writer // one line per call
	// Pace scales every pause: 1 is the normal speed, and tests use a tiny value.
	Pace float64
}

// Run starts the three scripted agents and returns when ctx ends.
func Run(ctx context.Context, c Config) {
	if c.Pace <= 0 {
		c.Pace = 1
	}
	a := &agent{c: c, client: &http.Client{Timeout: 30 * time.Second}}
	done := make(chan struct{}, 3)
	for _, f := range []func(context.Context){a.support, a.research, a.budget} {
		go func() { f(ctx); done <- struct{}{} }()
	}
	for i := 0; i < 3; i++ {
		<-done
	}
}

type agent struct {
	c      Config
	client *http.Client
}

// sleep waits d (scaled by Pace) and reports false if ctx ended first.
func (a *agent) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(time.Duration(float64(d) * a.c.Pace))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// call sends one request through the gateway and prints what happened.
func (a *agent) call(ctx context.Context, project, run, path, body string) int {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.c.GatewayURL+path, strings.NewReader(body))
	if err != nil {
		return 0
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Bellwether-Key", GatewayKey(project))
	if run != "" {
		req.Header.Set("X-Bellwether-Run-Id", run)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)

	note := ""
	if resp.StatusCode == http.StatusTooManyRequests {
		note = "  <- blocked by Bellwether"
	}
	if a.c.Out != nil {
		fmt.Fprintf(a.c.Out, "%-20s %-14s %d%s\n", project, run, resp.StatusCode, note)
	}
	return resp.StatusCode
}

const (
	openAIPath    = "/openai/v1/chat/completions"
	anthropicPath = "/anthropic/v1/messages"
)

func chatBody(model string, stream bool, text string) string {
	return fmt.Sprintf(`{"model":%q,"stream":%t,"messages":[{"role":"user","content":%q}]}`, model, stream, text)
}

// support is a healthy agent: short conversations, every request different.
func (a *agent) support(ctx context.Context) {
	for n := 1; ; n++ {
		run := fmt.Sprintf("chat-%d", n)
		for i := 0; i < 3+rand.IntN(4); i++ {
			text := fmt.Sprintf("question %d-%d-%d", n, i, rand.IntN(1_000_000))
			switch rand.IntN(3) {
			case 0:
				a.call(ctx, ProjectSupport, run, anthropicPath, chatBody("claude-sonnet-4-20250514", rand.IntN(2) == 0, text))
			default:
				a.call(ctx, ProjectSupport, run, openAIPath, chatBody("gpt-4o-mini", rand.IntN(3) == 0, text))
			}
			if !a.sleep(ctx, time.Duration(600+rand.IntN(800))*time.Millisecond) {
				return
			}
		}
		if !a.sleep(ctx, 2*time.Second) {
			return
		}
	}
}

// research gets stuck: every so often it asks the very same thing over and
// over, which is exactly what a looping agent does.
func (a *agent) research(ctx context.Context) {
	if !a.sleep(ctx, 15*time.Second) {
		return
	}
	for n := 1; ; n++ {
		run := fmt.Sprintf("stuck-%d", n)
		body := chatBody("gpt-4o-mini", false, "find the quarterly report")
		for i := 0; i < 12; i++ {
			a.call(ctx, ProjectResearch, run, openAIPath, body)
			if !a.sleep(ctx, 300*time.Millisecond) {
				return
			}
		}
		if !a.sleep(ctx, 90*time.Second) {
			return
		}
	}
}

// budget keeps calling an expensive model until its tiny daily budget is
// used up, then every further call is refused.
func (a *agent) budget(ctx context.Context) {
	if !a.sleep(ctx, 30*time.Second) {
		return
	}
	for i := 0; i < 8; i++ {
		text := fmt.Sprintf("analyse dataset %d-%d", i, rand.IntN(1_000_000))
		a.call(ctx, ProjectBudget, "analysis-1", anthropicPath, chatBody("claude-opus-4-20250514", false, text))
		if !a.sleep(ctx, time.Second) {
			return
		}
	}
}
