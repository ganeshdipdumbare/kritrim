package kritrim

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func serveJSON(t *testing.T, body *map[string]any, reply string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body != nil {
			_ = json.NewDecoder(r.Body).Decode(body)
		}
		w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestUsageAddCache(t *testing.T) {
	got := Usage{In: 10, Out: 1, CacheRead: 4}.Add(Usage{In: 5, Out: 2, CacheRead: 1, CacheWrite: 3})
	if got != (Usage{In: 15, Out: 3, CacheRead: 5, CacheWrite: 3}) {
		t.Fatalf("%+v", got)
	}
	if got.Total() != 18 {
		t.Fatalf("total %d", got.Total())
	}
}

func TestAnthropicCacheUsage(t *testing.T) {
	srv := serveJSON(t, nil, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
		"usage":{"input_tokens":5,"output_tokens":2,"cache_read_input_tokens":100,"cache_creation_input_tokens":20}}`)
	resp, err := Anthropic("c", ModelConfig{BaseURL: srv.URL, APIKey: "k"}).Generate(context.Background(),
		Request{Messages: []Message{{Role: RoleUser, Content: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	// Anthropic leaves the cached prefix out of input_tokens; kritrim folds
	// it back in so In is the whole prompt.
	if resp.Usage != (Usage{In: 125, Out: 2, CacheRead: 100, CacheWrite: 20}) {
		t.Fatalf("%+v", resp.Usage)
	}
}

func TestAnthropicStreamCacheUsage(t *testing.T) {
	srv := serveJSON(t, nil, `data: {"type":"message_start","message":{"usage":{"input_tokens":5,"cache_read_input_tokens":50}}}

data: {"type":"content_block_start","index":0,"content_block":{"type":"text"}}

data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}

data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}

`)
	resp, err := Anthropic("c", ModelConfig{BaseURL: srv.URL, APIKey: "k"}).Stream(context.Background(),
		Request{Messages: []Message{{Role: RoleUser, Content: "x"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Usage != (Usage{In: 55, Out: 2, CacheRead: 50}) {
		t.Fatalf("%+v", resp.Usage)
	}
}

func TestBedrockCachePoint(t *testing.T) {
	var body map[string]any
	srv := serveJSON(t, &body, `{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"stopReason":"end_turn",
		"usage":{"inputTokens":3,"outputTokens":2,"cacheReadInputTokens":40,"cacheWriteInputTokens":7}}`)
	m := Bedrock("anthropic.claude-sonnet-4-5-20250929-v1:0", ModelConfig{BaseURL: srv.URL, Region: "us-east-1", AccessKey: "AK", SecretKey: "SK"})
	resp, err := m.Generate(context.Background(), Request{
		System:   "be brief",
		Messages: []Message{{Role: RoleUser, Content: "hi"}},
		Tools:    []Tool{{Name: "lookup", Description: "d", Schema: objectSchema(map[string]any{})}},
		Cache:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Usage != (Usage{In: 50, Out: 2, CacheRead: 40, CacheWrite: 7}) {
		t.Fatalf("%+v", resp.Usage)
	}
	sys := body["system"].([]any)
	if len(sys) != 2 || sys[1].(map[string]any)["cachePoint"] == nil {
		t.Fatalf("system %#v", sys)
	}
	tools := body["toolConfig"].(map[string]any)["tools"].([]any)
	last := tools[len(tools)-1].(map[string]any)
	if last["cachePoint"] == nil || last["toolSpec"] != nil {
		t.Fatalf("tools %#v", tools)
	}
	if first := tools[0].(map[string]any); first["toolSpec"] == nil || first["cachePoint"] != nil {
		t.Fatalf("tool spec %#v", first)
	}
}

func TestBedrockNoCachePointByDefault(t *testing.T) {
	var body map[string]any
	srv := serveJSON(t, &body, `{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"usage":{"inputTokens":1,"outputTokens":1}}`)
	m := Bedrock("b", ModelConfig{BaseURL: srv.URL, Region: "us-east-1", AccessKey: "AK", SecretKey: "SK"})
	if _, err := m.Generate(context.Background(), Request{System: "s", Messages: []Message{{Role: RoleUser, Content: "hi"}},
		Tools: []Tool{{Name: "t", Schema: objectSchema(map[string]any{})}}}); err != nil {
		t.Fatal(err)
	}
	if len(body["system"].([]any)) != 1 || len(body["toolConfig"].(map[string]any)["tools"].([]any)) != 1 {
		t.Fatalf("unexpected cache point: %#v", body)
	}
}

func TestOpenAICachedTokens(t *testing.T) {
	srv := serveJSON(t, nil, `data: {"choices":[{"delta":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":3,"prompt_tokens_details":{"cached_tokens":64}}}

data: [DONE]

`)
	resp, err := OpenAI("g", ModelConfig{BaseURL: srv.URL, APIKey: "k"}).Stream(context.Background(),
		Request{Messages: []Message{{Role: RoleUser, Content: "x"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Usage != (Usage{In: 100, Out: 3, CacheRead: 64}) {
		t.Fatalf("%+v", resp.Usage)
	}
}

func TestResponsesCachedTokens(t *testing.T) {
	srv := serveJSON(t, nil, `{"status":"completed","output":[{"type":"message","content":[{"type":"output_text","text":"ok"}]}],
		"usage":{"input_tokens":80,"output_tokens":2,"input_tokens_details":{"cached_tokens":32}}}`)
	resp, err := OpenAIResponses("g", ModelConfig{BaseURL: srv.URL, APIKey: "k"}).Generate(context.Background(),
		Request{Messages: []Message{{Role: RoleUser, Content: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Usage != (Usage{In: 80, Out: 2, CacheRead: 32}) {
		t.Fatalf("%+v", resp.Usage)
	}
}

func TestGeminiCachedTokens(t *testing.T) {
	srv := serveJSON(t, nil, `data: {"candidates":[{"content":{"role":"model","parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":90,"candidatesTokenCount":2,"cachedContentTokenCount":60}}

`)
	resp, err := Gemini("g", ModelConfig{BaseURL: srv.URL, APIKey: "k"}).Stream(context.Background(),
		Request{Messages: []Message{{Role: RoleUser, Content: "x"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Usage != (Usage{In: 90, Out: 2, CacheRead: 60}) {
		t.Fatalf("%+v", resp.Usage)
	}
}

func TestBedrockCachePointOnlyWhereSupported(t *testing.T) {
	yes := []string{"anthropic.claude-sonnet-4-5-20250929-v1:0", "us.anthropic.claude-3-7-sonnet-20250219-v1:0",
		"anthropic.claude-3-5-haiku-20241022-v1:0", "amazon.nova-pro-v1:0"}
	no := []string{"meta.llama3-70b-instruct-v1:0", "mistral.mistral-large-2402-v1:0", "anthropic.claude-v2:1",
		"anthropic.claude-3-sonnet-20240229-v1:0", "anthropic.claude-3-5-sonnet-20240620-v1:0", "anthropic.claude-instant-v1"}
	for _, id := range yes {
		if !bedrockCaches(id) {
			t.Errorf("%s should cache", id)
		}
	}
	for _, id := range no {
		if bedrockCaches(id) {
			t.Errorf("%s should not cache", id)
		}
	}
	var body map[string]any
	srv := serveJSON(t, &body, `{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"usage":{"inputTokens":1,"outputTokens":1}}`)
	m := Bedrock("meta.llama3-70b-instruct-v1:0", ModelConfig{BaseURL: srv.URL, Region: "us-east-1", AccessKey: "AK", SecretKey: "SK"})
	if _, err := m.Generate(context.Background(), Request{System: "s", Cache: true, Messages: []Message{{Role: RoleUser, Content: "hi"}},
		Tools: []Tool{{Name: "t", Schema: objectSchema(map[string]any{})}}}); err != nil {
		t.Fatal(err)
	}
	if len(body["system"].([]any)) != 1 || len(body["toolConfig"].(map[string]any)["tools"].([]any)) != 1 {
		t.Fatalf("cache point sent to a model without caching: %#v", body)
	}
}
