// Package demo lets anyone see Bellwether work without a provider account or
// any money: a fake model provider, and scripted agents that behave well and
// badly against a running gateway. It is used by `bellwether demo`.
package demo

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net/http"
	"strings"
	"time"
)

// Provider is a fake OpenAI and Anthropic API. It answers instantly with
// plausible usage numbers and never calls anything.
//
// Token counts come from a hash of the request body, so the same request
// always returns the same numbers. That is what makes a repeated request look
// like a loop to the gateway, exactly as it would with a real provider.
type Provider struct {
	// Latency is how long a reply takes. Streams spread it over several chunks.
	Latency time.Duration
}

func (p Provider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, `{"error":{"type":"method_not_allowed"}}`)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	var req struct {
		Model  string `json:"model"`
		Stream bool   `json:"stream"`
	}
	_ = json.Unmarshal(body, &req)

	anthropic := strings.HasSuffix(r.URL.Path, "/messages")
	model := req.Model
	if model == "" {
		model = "gpt-4o-mini"
		if anthropic {
			model = "claude-sonnet-4-20250514"
		}
	}
	in, out := tokens(body)

	latency := p.Latency
	if latency <= 0 {
		latency = 150 * time.Millisecond
	}
	switch {
	case req.Stream && anthropic:
		streamAnthropic(w, model, in, out, latency)
	case req.Stream:
		streamOpenAI(w, model, in, out, latency)
	case anthropic:
		time.Sleep(latency)
		writeJSON(w, 200, fmt.Sprintf(
			`{"id":"msg_demo","type":"message","role":"assistant","model":%q,"content":[{"type":"text","text":"ok"}],"usage":{"input_tokens":%d,"output_tokens":%d}}`,
			model, in, out))
	default:
		time.Sleep(latency)
		writeJSON(w, 200, fmt.Sprintf(
			`{"id":"chatcmpl-demo","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":%d,"completion_tokens":%d}}`,
			model, in, out))
	}
}

// tokens derives stable, realistic token counts from a request body.
func tokens(body []byte) (in, out int) {
	h := fnv.New32a()
	h.Write(body)
	v := h.Sum32()
	return 100 + int(v%900), 50 + int((v/900)%400)
}

func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

func startSSE(w http.ResponseWriter) http.Flusher {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	f, _ := w.(http.Flusher)
	return f
}

func emit(w http.ResponseWriter, f http.Flusher, s string, pause time.Duration) {
	_, _ = io.WriteString(w, s)
	if f != nil {
		f.Flush()
	}
	time.Sleep(pause)
}

func streamOpenAI(w http.ResponseWriter, model string, in, out int, latency time.Duration) {
	f := startSSE(w)
	pause := latency / 4
	for i := 0; i < 3; i++ {
		emit(w, f, fmt.Sprintf("data: {\"model\":%q,\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\n", model), pause)
	}
	emit(w, f, fmt.Sprintf("data: {\"model\":%q,\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":%d}}\n\n", model, in, out), pause)
	emit(w, f, "data: [DONE]\n\n", 0)
}

func streamAnthropic(w http.ResponseWriter, model string, in, out int, latency time.Duration) {
	f := startSSE(w)
	pause := latency / 4
	emit(w, f, fmt.Sprintf("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"model\":%q,\"usage\":{\"input_tokens\":%d,\"output_tokens\":1}}}\n\n", model, in), pause)
	for i := 0; i < 2; i++ {
		emit(w, f, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"ok\"}}\n\n", pause)
	}
	emit(w, f, fmt.Sprintf("event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":%d}}\n\n", out), pause)
	emit(w, f, "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n", 0)
}
