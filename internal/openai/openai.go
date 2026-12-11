// Package openai has the parts of the chat completions wire format the gateway
// needs to read. Everything it does not need is passed through untouched.
package openai

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
)

// Request is a chat completion request. Fields the gateway does not interpret
// stay in raw and are forwarded as they came.
type Request struct {
	Model       string
	Stream      bool
	Temperature *float64
	MaxTokens   int // 0 if the caller set no limit
	Messages    []Message

	raw map[string]json.RawMessage
}

// Message is one chat message. Content is a string or a list of parts.
type Message struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// Usage is the token count a provider reports.
type Usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}

// Parse reads a request body.
func Parse(body []byte) (*Request, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, errors.New("request body is not a JSON object")
	}
	r := &Request{raw: raw}
	if err := field(raw, "model", &r.Model); err != nil || r.Model == "" {
		return nil, errors.New("model is required")
	}
	if err := field(raw, "messages", &r.Messages); err != nil || len(r.Messages) == 0 {
		return nil, errors.New("messages must be a non-empty list")
	}
	if err := field(raw, "stream", &r.Stream); err != nil {
		return nil, errors.New("stream must be a boolean")
	}
	if err := field(raw, "temperature", &r.Temperature); err != nil {
		return nil, errors.New("temperature must be a number")
	}
	for _, name := range []string{"max_completion_tokens", "max_tokens"} {
		var n *int
		if err := field(raw, name, &n); err != nil || (n != nil && *n < 1) {
			return nil, errors.New(name + " must be a positive integer")
		}
		if n != nil && r.MaxTokens == 0 {
			r.MaxTokens = *n
		}
	}
	return r, nil
}

func field(raw map[string]json.RawMessage, name string, into any) error {
	v, ok := raw[name]
	if !ok || bytes.Equal(v, []byte("null")) {
		return nil
	}
	return json.Unmarshal(v, into)
}

// Upstream returns the body to send to a provider: the same request with the
// provider's model name, and, for a stream, a request for a final usage chunk.
func (r *Request) Upstream(model string) []byte {
	out := make(map[string]json.RawMessage, len(r.raw)+1)
	for k, v := range r.raw {
		out[k] = v
	}
	out["model"], _ = json.Marshal(model)
	if r.Stream {
		out["stream_options"] = json.RawMessage(`{"include_usage":true}`)
	}
	body, _ := json.Marshal(out) // map keys are sorted, so this is canonical
	return body
}

// Canonical returns a stable encoding of the request for use as a cache key.
func (r *Request) Canonical() []byte {
	body, _ := json.Marshal(r.raw)
	return body
}

// EstimateTokens approximates the prompt size before the provider counts it:
// about four characters per token plus a small overhead per message. It is used
// to reserve rate limit and budget; the provider's own count replaces it once
// the response arrives.
func EstimateTokens(messages []Message) int64 {
	var total int64
	for _, m := range messages {
		total += 4 + (int64(textLen(m.Content))+3)/4
	}
	return total
}

func textLen(content json.RawMessage) int {
	var s string
	if json.Unmarshal(content, &s) == nil {
		return len(s)
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &parts) == nil {
		n := 0
		for _, p := range parts {
			n += len(p.Text)
		}
		return n
	}
	return len(content)
}

// ResponseUsage extracts the usage block from a non-streaming response.
func ResponseUsage(body []byte) (Usage, bool) {
	var resp struct {
		Usage *Usage `json:"usage"`
	}
	if json.Unmarshal(body, &resp) != nil || resp.Usage == nil {
		return Usage{}, false
	}
	return *resp.Usage, true
}

// Chunk is what the gateway reads from one streamed event.
type Chunk struct {
	Usage      *Usage
	DeltaChars int
}

// ParseChunk reads the JSON payload of one "data:" line.
func ParseChunk(data []byte) Chunk {
	var c struct {
		Usage   *Usage `json:"usage"`
		Choices []struct {
			Delta struct {
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &c) != nil {
		return Chunk{}
	}
	out := Chunk{Usage: c.Usage}
	for _, choice := range c.Choices {
		out.DeltaChars += len(choice.Delta.Content)
	}
	return out
}

// WriteError sends an error in the shape OpenAI clients expect.
func WriteError(w http.ResponseWriter, status int, kind, message string) {
	body, _ := json.Marshal(map[string]any{
		"error": map[string]any{"message": message, "type": kind, "code": status},
	})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
