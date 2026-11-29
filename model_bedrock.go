package kritrim

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/ganeshdipdumbare/kritrim/internal/awssig"
)

// Bedrock returns an Amazon Bedrock model using the Converse API. Region and
// credentials come from ModelConfig, then the AWS_* environment variables.
// Streaming falls back to one text delta (Converse is non-streaming here).
func Bedrock(model string, cfg ...ModelConfig) Model {
	c := first(cfg)
	creds := awsCredentials(c)
	c.Region, c.AccessKey, c.SecretKey, c.SessionToken = creds.Region, creds.AccessKey, creds.SecretKey, creds.SessionToken
	if g := c.Guardrail; g != nil && (g.ID == "" || g.Version == "") {
		return &invalidModel{fmt.Errorf("kritrim: bedrock: Guardrail needs ID and Version")}
	}
	return &bedrockModel{name: model, cfg: c}
}

type bedrockModel struct {
	name string
	cfg  ModelConfig
}

func (m *bedrockModel) Name() string { return "bedrock:" + m.name }

func (m *bedrockModel) endpoint() string {
	if m.cfg.BaseURL != "" {
		return strings.TrimSuffix(m.cfg.BaseURL, "/") + "/model/" + m.name + "/converse"
	}
	return "https://bedrock-runtime." + m.cfg.Region + ".amazonaws.com/model/" + m.name + "/converse"
}

func (m *bedrockModel) Generate(ctx context.Context, req Request) (*Response, error) {
	body, err := json.Marshal(m.request(req))
	if err != nil {
		return nil, err
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, m.endpoint(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	if err := awssig.Sign(hreq, body, "bedrock", awsCredentials(m.cfg)); err != nil {
		return nil, err
	}
	resp, err := m.cfg.client().Do(hreq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, &StatusError{Provider: m.Name(), Code: resp.StatusCode, Status: resp.Status, Body: strings.TrimSpace(string(msg))}
	}
	var raw brResponse
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	return m.parse(raw, req), nil
}

func (m *bedrockModel) Stream(ctx context.Context, req Request, emit func(Delta)) (*Response, error) {
	resp, err := m.Generate(ctx, req)
	if err == nil && resp.Text != "" && emit != nil {
		emit(Delta{Text: resp.Text})
	}
	return resp, err
}

type brContent struct {
	Text       string        `json:"text,omitempty"`
	CachePoint *brCachePoint `json:"cachePoint,omitempty"`
	ToolUse    *brToolUse    `json:"toolUse,omitempty"`
	ToolResult *brToolResult `json:"toolResult,omitempty"`
}

type brToolUse struct {
	ToolUseID string         `json:"toolUseId"`
	Name      string         `json:"name"`
	Input     map[string]any `json:"input,omitempty"`
}

type brToolResult struct {
	ToolUseID string      `json:"toolUseId"`
	Content   []brContent `json:"content"`
	Status    string      `json:"status,omitempty"`
}

type brMessage struct {
	Role    string      `json:"role"`
	Content []brContent `json:"content"`
}

type brToolSpec struct {
	ToolSpec struct {
		Name        string `json:"name"`
		Description string `json:"description,omitempty"`
		InputSchema struct {
			JSON map[string]any `json:"json"`
		} `json:"inputSchema"`
	} `json:"toolSpec,omitzero"`
	CachePoint *brCachePoint `json:"cachePoint,omitempty"`
}

// brCachePoint marks the end of a cacheable prefix in a Converse request.
type brCachePoint struct {
	Type string `json:"type"`
}

var brCache = &brCachePoint{Type: "default"}

type brRequest struct {
	Messages        []brMessage `json:"messages"`
	System          []brContent `json:"system,omitempty"`
	InferenceConfig *struct {
		MaxTokens   int      `json:"maxTokens,omitempty"`
		Temperature *float64 `json:"temperature,omitempty"`
	} `json:"inferenceConfig,omitempty"`
	ToolConfig *struct {
		Tools      []brToolSpec `json:"tools"`
		ToolChoice any          `json:"toolChoice,omitempty"`
	} `json:"toolConfig,omitempty"`
	AdditionalModelRequestFields map[string]any     `json:"additionalModelRequestFields,omitempty"`
	GuardrailConfig              *brGuardrailConfig `json:"guardrailConfig,omitempty"`
}

type brGuardrailConfig struct {
	ID      string `json:"guardrailIdentifier"`
	Version string `json:"guardrailVersion"`
	Trace   string `json:"trace,omitempty"`
}

type brResponse struct {
	Output struct {
		Message brMessage `json:"message"`
	} `json:"output"`
	StopReason string `json:"stopReason"`
	Usage      struct {
		InputTokens  int `json:"inputTokens"`
		OutputTokens int `json:"outputTokens"`
		CacheRead    int `json:"cacheReadInputTokens"`
		CacheWrite   int `json:"cacheWriteInputTokens"`
	} `json:"usage"`
}

func (m *bedrockModel) request(req Request) brRequest {
	out := brRequest{}
	if req.System != "" {
		out.System = []brContent{{Text: req.System}}
		if req.Cache && bedrockCaches(m.name) {
			out.System = append(out.System, brContent{CachePoint: brCache})
		}
	}
	for _, msg := range req.Messages {
		out.Messages = appendBR(out.Messages, msg)
	}
	if b := req.Reasoning.budget(); b > 0 {
		out.AdditionalModelRequestFields = map[string]any{
			"reasoning_config": map[string]any{"type": "enabled", "budget_tokens": b},
		}
		// Converse rejects a temperature while reasoning is enabled, and
		// the reply needs room beyond the thinking budget.
		req.Temperature = nil
		if req.MaxTokens > 0 && req.MaxTokens <= b {
			req.MaxTokens = b + 4096
		}
	}
	if req.MaxTokens > 0 || req.Temperature != nil {
		out.InferenceConfig = &struct {
			MaxTokens   int      `json:"maxTokens,omitempty"`
			Temperature *float64 `json:"temperature,omitempty"`
		}{req.MaxTokens, req.Temperature}
	}
	if len(req.Tools) > 0 && req.ToolChoice != "none" {
		tc := &struct {
			Tools      []brToolSpec `json:"tools"`
			ToolChoice any          `json:"toolChoice,omitempty"`
		}{}
		for _, t := range req.Tools {
			var spec brToolSpec
			spec.ToolSpec.Name = t.Name
			spec.ToolSpec.Description = t.Description
			spec.ToolSpec.InputSchema.JSON = t.Schema
			tc.Tools = append(tc.Tools, spec)
		}
		switch req.ToolChoice {
		case "auto":
			tc.ToolChoice = map[string]any{"auto": map[string]any{}}
		}
		if req.Schema != nil {
			name := req.SchemaName
			if name == "" {
				name = "output"
			}
			var spec brToolSpec
			spec.ToolSpec.Name = name
			spec.ToolSpec.Description = "Return the result"
			spec.ToolSpec.InputSchema.JSON = req.Schema
			tc.Tools = append(tc.Tools, spec)
			tc.ToolChoice = map[string]any{"tool": map[string]any{"name": name}}
		}
		if req.Cache && bedrockCaches(m.name) {
			tc.Tools = append(tc.Tools, brToolSpec{CachePoint: brCache})
		}
		out.ToolConfig = tc
	}
	if g := m.cfg.Guardrail; g != nil {
		out.GuardrailConfig = &brGuardrailConfig{ID: g.ID, Version: g.Version}
		if g.Trace {
			out.GuardrailConfig.Trace = "enabled"
		}
	}
	return out
}

func appendBR(msgs []brMessage, msg Message) []brMessage {
	switch msg.Role {
	case RoleTool:
		block := brContent{ToolResult: &brToolResult{ToolUseID: msg.ToolCallID, Content: []brContent{{Text: msg.Content}}}}
		if n := len(msgs); n > 0 && msgs[n-1].Role == "user" {
			msgs[n-1].Content = append(msgs[n-1].Content, block)
			return msgs
		}
		return append(msgs, brMessage{Role: "user", Content: []brContent{block}})
	case RoleAssistant:
		var blocks []brContent
		if msg.Content != "" {
			blocks = append(blocks, brContent{Text: msg.Content})
		}
		for _, c := range msg.ToolCalls {
			blocks = append(blocks, brContent{ToolUse: &brToolUse{ToolUseID: c.ID, Name: c.Name, Input: c.Args}})
		}
		return append(msgs, brMessage{Role: "assistant", Content: blocks})
	default:
		var blocks []brContent
		if msg.Content != "" {
			blocks = append(blocks, brContent{Text: msg.Content})
		}
		return append(msgs, brMessage{Role: "user", Content: blocks})
	}
}

func (m *bedrockModel) parse(raw brResponse, req Request) *Response {
	// Like Anthropic, Converse counts the cached prefix outside inputTokens.
	u := raw.Usage
	out := &Response{Usage: Usage{In: u.InputTokens + u.CacheRead + u.CacheWrite, Out: u.OutputTokens, CacheRead: u.CacheRead, CacheWrite: u.CacheWrite}}
	for _, b := range raw.Output.Message.Content {
		switch {
		case b.ToolUse != nil:
			if req.Schema != nil && b.ToolUse.Name == schemaTool(req) {
				out.Text = jsonString(b.ToolUse.Input)
				continue
			}
			out.ToolCalls = append(out.ToolCalls, ToolCall{ID: b.ToolUse.ToolUseID, Name: b.ToolUse.Name, Args: b.ToolUse.Input})
		default:
			out.Text += b.Text
		}
	}
	switch raw.StopReason {
	case "tool_use":
		out.Stop = StopToolCalls
	case "max_tokens":
		out.Stop = StopLength
	case "guardrail_intervened", "content_filtered":
		out.Stop = StopGuardrail
	default:
		out.Stop = StopDone
	}
	return out
}

// awsCredentials is the ModelConfig's AWS fields, completed from the
// environment.
func awsCredentials(c ModelConfig) awssig.Credentials {
	return awssig.Credentials{Region: c.Region, AccessKey: c.AccessKey, SecretKey: c.SecretKey, SessionToken: c.SessionToken}.FromEnv()
}

// bedrockCaches reports whether a Bedrock model accepts cachePoint blocks.
// Converse rejects them on other models, so PromptCache is a no-op there, as
// it always was. Supported: Amazon Nova, and Claude from 3.5 Haiku and 3.7
// Sonnet on; Claude 2, Instant, 3 and 3.5 Sonnet are not.
func bedrockCaches(model string) bool {
	m := strings.ToLower(model)
	if strings.Contains(m, "amazon.nova") {
		return true
	}
	if !strings.Contains(m, "anthropic.claude") {
		return false
	}
	for _, old := range []string{"claude-v2", "claude-instant", "claude-3-sonnet", "claude-3-haiku", "claude-3-opus", "claude-3-5-sonnet"} {
		if strings.Contains(m, old) {
			return false
		}
	}
	return true
}
