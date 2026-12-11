package openai

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParse(t *testing.T) {
	r, err := Parse([]byte(`{"model":"fast","stream":true,"temperature":0,"max_tokens":64,
		"messages":[{"role":"user","content":"hello there"}],"top_p":0.9}`))
	if err != nil {
		t.Fatal(err)
	}
	if r.Model != "fast" || !r.Stream || *r.Temperature != 0 || r.MaxTokens != 64 || len(r.Messages) != 1 {
		t.Fatalf("parsed %+v", r)
	}
	var up map[string]any
	_ = json.Unmarshal(r.Upstream("gpt-real"), &up)
	if up["model"] != "gpt-real" || up["top_p"] != 0.9 {
		t.Fatalf("unknown fields must survive and the model must be rewritten: %v", up)
	}
	if up["stream_options"].(map[string]any)["include_usage"] != true {
		t.Fatal("a stream should ask the provider for usage")
	}

	r, _ = Parse([]byte(`{"model":"m","messages":[{"role":"user","content":"x"}],"max_completion_tokens":9,"max_tokens":5}`))
	if r.MaxTokens != 9 || r.Temperature != nil || strings.Contains(string(r.Upstream("m")), "stream_options") {
		t.Fatalf("max_completion_tokens wins; no stream options without a stream: %+v", r)
	}
}

func TestParseRejects(t *testing.T) {
	for _, body := range []string{
		`[]`, `{}`, `{"model":"m"}`, `{"model":"m","messages":[]}`, `{"model":"","messages":[{"role":"user"}]}`,
		`{"model":"m","messages":[{"role":"user","content":"x"}],"stream":"yes"}`,
		`{"model":"m","messages":[{"role":"user","content":"x"}],"temperature":"hot"}`,
		`{"model":"m","messages":[{"role":"user","content":"x"}],"max_tokens":0}`,
	} {
		if _, err := Parse([]byte(body)); err == nil {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestCanonicalIgnoresKeyOrder(t *testing.T) {
	a, _ := Parse([]byte(`{"model":"m","temperature":0,"messages":[{"role":"user","content":"x"}]}`))
	b, _ := Parse([]byte(`{"messages":[{"role":"user","content":"x"}],"temperature":0,"model":"m"}`))
	if string(a.Canonical()) != string(b.Canonical()) {
		t.Fatal("the same request in a different key order must have the same cache key")
	}
}

func TestEstimateTokens(t *testing.T) {
	messages := []Message{
		{Content: json.RawMessage(`"12345678"`)},                                            // 8 chars → 2, +4
		{Content: json.RawMessage(`[{"type":"text","text":"abcde"},{"type":"image_url"}]`)}, // 5 chars → 2, +4
	}
	if got := EstimateTokens(messages); got != 12 {
		t.Fatalf("estimate = %d, want 12", got)
	}
}

func TestUsageAndChunks(t *testing.T) {
	u, ok := ResponseUsage([]byte(`{"usage":{"prompt_tokens":5,"completion_tokens":7}}`))
	if !ok || u.PromptTokens != 5 || u.CompletionTokens != 7 {
		t.Fatalf("usage %+v %v", u, ok)
	}
	if _, ok := ResponseUsage([]byte(`{"choices":[]}`)); ok {
		t.Fatal("no usage block")
	}
	c := ParseChunk([]byte(`{"choices":[{"delta":{"content":"abcd"}},{"delta":{"content":"ef"}}]}`))
	if c.DeltaChars != 6 || c.Usage != nil {
		t.Fatalf("chunk %+v", c)
	}
	if c := ParseChunk([]byte(`{"choices":[],"usage":{"prompt_tokens":1,"completion_tokens":2}}`)); c.Usage == nil {
		t.Fatal("usage chunk")
	}
	if c := ParseChunk([]byte(`not json`)); c.DeltaChars != 0 {
		t.Fatal("garbage is ignored")
	}
}

func TestWriteError(t *testing.T) {
	w := httptest.NewRecorder()
	WriteError(w, 429, "rate_limit", "slow down")
	if w.Code != 429 || !strings.Contains(w.Body.String(), `"type":"rate_limit"`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
