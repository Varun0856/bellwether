package usage

import (
	"bytes"
	"encoding/json"
	"strings"
)

type Provider string

const (
	OpenAI    Provider = "openai"
	Anthropic Provider = "anthropic"
)

type Usage struct {
	Model      string
	Input      int64
	Output     int64
	CacheRead  int64
	CacheWrite int64
	Known      bool
}

var usageKey = []byte(`"usage"`)

type cachedDetails struct {
	CachedTokens *int64 `json:"cached_tokens"`
}

type tokenFields struct {
	PromptTokens     *int64         `json:"prompt_tokens"`
	CompletionTokens *int64         `json:"completion_tokens"`
	InputTokens      *int64         `json:"input_tokens"`
	OutputTokens     *int64         `json:"output_tokens"`
	CacheCreation    *int64         `json:"cache_creation_input_tokens"`
	CacheRead        *int64         `json:"cache_read_input_tokens"`
	PromptDetails    *cachedDetails `json:"prompt_tokens_details"`
	InputDetails     *cachedDetails `json:"input_tokens_details"`
}

type inner struct {
	Model string       `json:"model"`
	Usage *tokenFields `json:"usage"`
}

type envelope struct {
	Model    string       `json:"model"`
	Usage    *tokenFields `json:"usage"`
	Message  *inner       `json:"message"`  // Anthropic message_start
	Response *inner       `json:"response"` // OpenAI Responses API events
}

type Parser struct {
	provider Provider
	u        Usage
}

func NewParser(p Provider) *Parser { return &Parser{provider: p} }

func (p *Parser) Result() Usage { return p.u }

func (p *Parser) Feed(obj []byte) {
	obj = bytes.TrimSpace(obj)
	if len(obj) == 0 || obj[0] != '{' {
		return
	}
	// Cheap pre-check: most stream chunks carry no usage. Skip decoding them
	// once the model is known.
	if p.u.Model != "" && !bytes.Contains(obj, usageKey) {
		return
	}
	var env envelope
	if err := json.Unmarshal(obj, &env); err != nil {
		return
	}
	if p.u.Model == "" {
		switch {
		case env.Model != "":
			p.u.Model = env.Model
		case env.Message != nil && env.Message.Model != "":
			p.u.Model = env.Message.Model
		case env.Response != nil && env.Response.Model != "":
			p.u.Model = env.Response.Model
		}
	}
	p.merge(env.Usage)
	if env.Message != nil {
		p.merge(env.Message.Usage)
	}
	if env.Response != nil {
		p.merge(env.Response.Usage)
	}
}

func (p *Parser) merge(tf *tokenFields) {
	if tf == nil {
		return
	}
	in := firstNonNil(tf.PromptTokens, tf.InputTokens)
	out := firstNonNil(tf.CompletionTokens, tf.OutputTokens)

	var cached *int64
	switch {
	case tf.CacheRead != nil:
		cached = tf.CacheRead
	case tf.PromptDetails != nil && tf.PromptDetails.CachedTokens != nil:
		cached = tf.PromptDetails.CachedTokens
	case tf.InputDetails != nil && tf.InputDetails.CachedTokens != nil:
		cached = tf.InputDetails.CachedTokens
	}

	if in != nil {
		v := nonNegative(*in)
		if p.provider == OpenAI && cached != nil {
			v = nonNegative(v - nonNegative(*cached))
		}
		p.u.Input = v
		p.u.Known = true
	}
	if out != nil {
		p.u.Output = nonNegative(*out)
		p.u.Known = true
	}
	if cached != nil {
		p.u.CacheRead = nonNegative(*cached)
		p.u.Known = true
	}
	if tf.CacheCreation != nil {
		p.u.CacheWrite = nonNegative(*tf.CacheCreation)
		p.u.Known = true
	}
}

// ErrorType extracts a short machine-readable error label from an upstream
// error body, for example "invalid_api_key" or "rate_limit_error". It never
// returns the human-readable message, which may echo user content.
func ErrorType(body []byte) string {
	var e struct {
		Error *struct {
			Type string          `json:"type"`
			Code json.RawMessage `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) != nil || e.Error == nil {
		return ""
	}
	var code string
	if len(e.Error.Code) > 0 {
		_ = json.Unmarshal(e.Error.Code, &code) // stays "" for null or numbers
	}
	if code == "" {
		code = e.Error.Type
	}
	return sanitizeLabel(code)
}

func sanitizeLabel(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= 64 {
			break
		}
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '_', r == '.', r == '-':
			b.WriteRune(r)
		}
	}
	return b.String()
}

func firstNonNil(a, b *int64) *int64 {
	if a != nil {
		return a
	}
	return b
}

func nonNegative(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}
