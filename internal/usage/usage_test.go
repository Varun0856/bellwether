package usage

import (
	"strings"
	"testing"
)

func TestOpenAIJSON(t *testing.T) {
	p := NewParser(OpenAI)
	p.Feed([]byte(`{"model":"gpt-4o-2024-08-06","usage":{"prompt_tokens":100,"completion_tokens":20,"prompt_tokens_details":{"cached_tokens":40}}}`))
	u := p.Result()
	// OpenAI counts cached tokens inside prompt_tokens; they must be split out.
	if u.Model != "gpt-4o-2024-08-06" || u.Input != 60 || u.Output != 20 || u.CacheRead != 40 || !u.Known {
		t.Fatalf("unexpected usage: %+v", u)
	}
}

func TestAnthropicJSON(t *testing.T) {
	p := NewParser(Anthropic)
	p.Feed([]byte(`{"model":"claude-sonnet-4","usage":{"input_tokens":10,"output_tokens":5,"cache_read_input_tokens":7,"cache_creation_input_tokens":3}}`))
	u := p.Result()
	if u.Input != 10 || u.Output != 5 || u.CacheRead != 7 || u.CacheWrite != 3 {
		t.Fatalf("unexpected usage: %+v", u)
	}
}

func TestAnthropicStream(t *testing.T) {
	stream := "event: message_start\n" +
		`data: {"type":"message_start","message":{"model":"claude-sonnet-4","usage":{"input_tokens":25,"output_tokens":1}}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","delta":{"text":"hi"}}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","usage":{"output_tokens":42}}` + "\n\n"

	p := NewParser(Anthropic)
	f := NewSSEFeeder(0, p.Feed)
	// Feed in awkward 7-byte chunks to prove events split across reads work.
	for i := 0; i < len(stream); i += 7 {
		end := i + 7
		if end > len(stream) {
			end = len(stream)
		}
		f.Write([]byte(stream[i:end]))
	}
	u := p.Result()
	if u.Model != "claude-sonnet-4" || u.Input != 25 || u.Output != 42 {
		t.Fatalf("unexpected usage: %+v", u)
	}
}

func TestOpenAIStreamWithUsageChunk(t *testing.T) {
	stream := `data: {"model":"gpt-4o","choices":[{"delta":{"content":"a"}}]}` + "\r\n\r\n" +
		`data: {"model":"gpt-4o","choices":[],"usage":{"prompt_tokens":9,"completion_tokens":3}}` + "\r\n\r\n" +
		"data: [DONE]\r\n\r\n"
	p := NewParser(OpenAI)
	NewSSEFeeder(0, p.Feed).Write([]byte(stream))
	u := p.Result()
	if u.Input != 9 || u.Output != 3 || u.Model != "gpt-4o" {
		t.Fatalf("unexpected usage: %+v", u)
	}
}

func TestResponsesAPIStream(t *testing.T) {
	p := NewParser(OpenAI)
	p.Feed([]byte(`{"type":"response.completed","response":{"model":"gpt-4.1","usage":{"input_tokens":12,"output_tokens":8,"input_tokens_details":{"cached_tokens":2}}}}`))
	u := p.Result()
	if u.Model != "gpt-4.1" || u.Input != 10 || u.Output != 8 || u.CacheRead != 2 {
		t.Fatalf("unexpected usage: %+v", u)
	}
}

func TestGarbageIsIgnored(t *testing.T) {
	for _, in := range []string{"", "not json", "[1,2]", `{"usage":`, `{"usage":"x"}`, `{"usage":{"prompt_tokens":"many"}}`} {
		p := NewParser(OpenAI)
		p.Feed([]byte(in))
		if p.Result().Known {
			t.Errorf("input %q should not yield usage", in)
		}
	}
}

func TestNegativeCountsClamped(t *testing.T) {
	p := NewParser(Anthropic)
	p.Feed([]byte(`{"usage":{"input_tokens":-5,"output_tokens":-1}}`))
	if u := p.Result(); u.Input != 0 || u.Output != 0 {
		t.Fatalf("negative counts must clamp to zero: %+v", u)
	}
}

func TestSSEOverlongLineSkipped(t *testing.T) {
	var got []string
	f := NewSSEFeeder(32, func(b []byte) { got = append(got, string(b)) })
	f.Write([]byte("data: " + strings.Repeat("x", 100) + "\n"))
	f.Write([]byte("data: ok\n"))
	if len(got) != 1 || got[0] != "ok" {
		t.Fatalf("overlong line should be skipped, later lines kept: %v", got)
	}
}

func TestErrorType(t *testing.T) {
	cases := map[string]string{
		`{"error":{"type":"invalid_request_error","code":"invalid_api_key","message":"secret sk-123"}}`: "invalid_api_key",
		`{"type":"error","error":{"type":"rate_limit_error","message":"slow down"}}`:                    "rate_limit_error",
		`{"error":{"type":"x","code":429}}`:                                                             "x",
		`nope`:                                                                                          "",
	}
	for in, want := range cases {
		if got := ErrorType([]byte(in)); got != want {
			t.Errorf("ErrorType(%s) = %q, want %q", in, got, want)
		}
	}
}
