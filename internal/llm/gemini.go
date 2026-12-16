// Native Google Gemini API support (fourth mode, "gemini" / "google-generative-ai").
//
// POST <base>/v1beta/models/<model>:streamGenerateContent?alt=sse
//
// Auth uses the official x-goog-api-key header (never query-string ?key=, so
// credentials never appear in URLs or logs). Wire differences from OpenAI and
// Anthropic are kept entirely inside this adapter:
//   - system messages become top-level systemInstruction.parts.
//   - assistant messages use role "model" with text and functionCall parts.
//   - tool results use role "user" with functionResponse parts, merged with
//     adjacent user turns so Gemini sees alternating user/model turns.
//   - thinking parts (thought: true) stream through onThinking and are never
//     mixed into the answer text.
//   - JSON Schemas for tool parameters have unsupported keywords ($schema,
//     additionalProperties) stripped recursively.
package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

type geminiInlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type geminiFunctionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type geminiFunctionResponse struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type geminiPart struct {
	Text             string                  `json:"text,omitempty"`
	Thought          bool                    `json:"thought,omitempty"`
	ThoughtSignature string                  `json:"thoughtSignature,omitempty"`
	InlineData       *geminiInlineData       `json:"inlineData,omitempty"`
	FunctionCall     *geminiFunctionCall     `json:"functionCall,omitempty"`
	FunctionResponse *geminiFunctionResponse `json:"functionResponse,omitempty"`
}

type geminiContent struct {
	Role  string       `json:"role,omitempty"`
	Parts []geminiPart `json:"parts"`
}

type geminiFunctionDecl struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters,omitempty"`
}

type geminiTool struct {
	FunctionDeclarations []geminiFunctionDecl `json:"functionDeclarations"`
}

type geminiThinkingConfig struct {
	IncludeThoughts bool `json:"includeThoughts,omitempty"`
	ThinkingBudget  int  `json:"thinkingBudget,omitempty"`
}

type geminiGenerationConfig struct {
	MaxOutputTokens int                   `json:"maxOutputTokens,omitempty"`
	Temperature     *float64              `json:"temperature,omitempty"`
	TopP            *float64              `json:"topP,omitempty"`
	TopK            *int                  `json:"topK,omitempty"`
	ThinkingConfig  *geminiThinkingConfig `json:"thinkingConfig,omitempty"`
}

type geminiRequest struct {
	SystemInstruction *geminiContent          `json:"systemInstruction,omitempty"`
	Contents          []geminiContent         `json:"contents"`
	Tools             []geminiTool            `json:"tools,omitempty"`
	GenerationConfig  *geminiGenerationConfig `json:"generationConfig,omitempty"`
}

type geminiUsageMetadata struct {
	PromptTokenCount        int  `json:"promptTokenCount"`
	CandidatesTokenCount    int  `json:"candidatesTokenCount"`
	TotalTokenCount         int  `json:"totalTokenCount"`
	CachedContentTokenCount *int `json:"cachedContentTokenCount"`
	ThoughtsTokenCount      int  `json:"thoughtsTokenCount"`
}

type geminiCandidate struct {
	Content      *geminiContent `json:"content"`
	FinishReason string         `json:"finishReason"`
}

type geminiStreamChunk struct {
	Candidates    []geminiCandidate    `json:"candidates"`
	UsageMetadata *geminiUsageMetadata `json:"usageMetadata"`
}

// geminiEndpoint builds <base>/v1beta/models/<model>:streamGenerateContent?alt=sse.
func geminiEndpoint(rawBase, model string) string {
	base := strings.TrimSuffix(strings.TrimSpace(rawBase), "/")
	if base == "" {
		base = "https://generativelanguage.googleapis.com/v1beta"
	}
	if strings.Contains(base, ":streamGenerateContent") {
		if !strings.Contains(base, "alt=sse") {
			sep := "?"
			if strings.Contains(base, "?") {
				sep = "&"
			}
			return base + sep + "alt=sse"
		}
		return base
	}
	if !strings.HasSuffix(base, "/v1beta") && !strings.HasSuffix(base, "/v1") && !strings.HasSuffix(base, "/v1alpha") {
		base += "/v1beta"
	}
	m := strings.TrimPrefix(strings.TrimSpace(model), "models/")
	return base + "/models/" + url.PathEscape(m) + ":streamGenerateContent?alt=sse"
}

func toGeminiContents(messages []Message) (*geminiContent, []geminiContent) {
	var system []string
	var contents []geminiContent
	callNames := make(map[string]string)

	appendPart := func(role string, p geminiPart) {
		if len(contents) > 0 && contents[len(contents)-1].Role == role {
			contents[len(contents)-1].Parts = append(contents[len(contents)-1].Parts, p)
			return
		}
		contents = append(contents, geminiContent{Role: role, Parts: []geminiPart{p}})
	}

	for _, m := range messages {
		switch m.Role {
		case "system":
			if m.Content != "" {
				system = append(system, m.Content)
			}
		case "user":
			for _, img := range imageParts(m) {
				appendPart("user", geminiPart{
					InlineData: &geminiInlineData{MimeType: img.MediaType, Data: img.Data},
				})
			}
			if m.Content != "" {
				appendPart("user", geminiPart{Text: m.Content})
			}
			for _, f := range m.Files {
				appendPart("user", geminiPart{Text: f.PromptText()})
			}
			if text := unavailableImageText(m); text != "" {
				appendPart("user", geminiPart{Text: text})
			}
		case "assistant":
			if m.Content != "" {
				appendPart("model", geminiPart{Text: m.Content})
			}
			for _, tc := range m.ToolCalls {
				if tc.ID != "" && tc.Function.Name != "" {
					callNames[tc.ID] = tc.Function.Name
				}
				args := json.RawMessage(strings.TrimSpace(tc.Function.Arguments))
				if len(args) == 0 || !json.Valid(args) || args[0] != '{' {
					args = json.RawMessage("{}")
				}
				appendPart("model", geminiPart{
					ThoughtSignature: m.GeminiThoughtSignatures[tc.ID],
					FunctionCall: &geminiFunctionCall{
						ID:   tc.ID,
						Name: tc.Function.Name,
						Args: args,
					},
				})
			}
		case "tool":
			name := callNames[m.ToolCallID]
			if name == "" {
				name = "tool"
			}
			content := m.Content
			if content == "" {
				content = "(no output)"
			}
			respObj := map[string]any{"output": content}
			if m.ToolError {
				respObj = map[string]any{"error": content}
			}
			appendPart("user", geminiPart{
				FunctionResponse: &geminiFunctionResponse{
					ID:       m.ToolCallID,
					Name:     name,
					Response: respObj,
				},
			})
		}
	}

	var sysContent *geminiContent
	if len(system) > 0 {
		sysContent = &geminiContent{Parts: []geminiPart{{Text: strings.Join(system, "\n\n")}}}
	}
	return sysContent, contents
}

// sanitizeGeminiSchema strips JSON Schema keywords rejected by Gemini's
// functionDeclaration.parameters validator ($schema, additionalProperties).
func sanitizeGeminiSchema(raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return raw
	}
	cleanGeminiSchemaNode(v)
	out, err := json.Marshal(v)
	if err != nil {
		return raw
	}
	return out
}

func cleanGeminiSchemaNode(node any) {
	switch x := node.(type) {
	case map[string]any:
		delete(x, "$schema")
		delete(x, "additionalProperties")
		for _, v := range x {
			cleanGeminiSchemaNode(v)
		}
	case []any:
		for _, v := range x {
			cleanGeminiSchemaNode(v)
		}
	}
}

func toGeminiTools(tools []ToolDef) []geminiTool {
	if len(tools) == 0 {
		return nil
	}
	decls := make([]geminiFunctionDecl, 0, len(tools))
	for _, t := range tools {
		decls = append(decls, geminiFunctionDecl{
			Name:        t.Function.Name,
			Description: t.Function.Description,
			Parameters:  sanitizeGeminiSchema(t.Function.Parameters),
		})
	}
	return []geminiTool{{FunctionDeclarations: decls}}
}

func geminiThinkingForEffort(effort string) *geminiThinkingConfig {
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "low":
		return &geminiThinkingConfig{IncludeThoughts: true, ThinkingBudget: 2048}
	case "medium":
		return &geminiThinkingConfig{IncludeThoughts: true, ThinkingBudget: 8192}
	case "high":
		return &geminiThinkingConfig{IncludeThoughts: true, ThinkingBudget: 24576}
	default:
		return nil
	}
}

func buildGeminiGenerationConfig(maxTokens int, effort string, sampling map[string]any) *geminiGenerationConfig {
	cfg := &geminiGenerationConfig{
		MaxOutputTokens: maxTokens,
		ThinkingConfig:  geminiThinkingForEffort(effort),
	}
	has := maxTokens > 0 || cfg.ThinkingConfig != nil
	for k, v := range sampling {
		switch strings.ToLower(k) {
		case "temperature":
			if f, ok := asFloat64(v); ok {
				cfg.Temperature = &f
				has = true
			}
		case "top_p", "topp":
			if f, ok := asFloat64(v); ok {
				cfg.TopP = &f
				has = true
			}
		case "top_k", "topk":
			if f, ok := asFloat64(v); ok {
				n := int(f)
				cfg.TopK = &n
				has = true
			}
		}
	}
	if !has {
		return nil
	}
	return cfg
}

func asFloat64(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}

func mapGeminiFinishReason(raw string, hasToolCalls bool) string {
	switch strings.ToUpper(strings.TrimSpace(raw)) {
	case "":
		return ""
	case "STOP":
		if hasToolCalls {
			return "tool_calls"
		}
		return "stop"
	case "MAX_TOKENS":
		return "max_tokens"
	case "SAFETY", "RECITATION", "PROHIBITED_CONTENT", "BLOCKLIST", "SPII", "IMAGE_SAFETY":
		return "content_filter"
	default:
		return strings.ToLower(strings.TrimSpace(raw))
	}
}

func (c *Client) streamGemini(ctx context.Context, messages []Message, tools []ToolDef, onText func(string), onDone func(Message, Usage), onThinking func(string)) error {
	sys, contents := toGeminiContents(messages)
	req := geminiRequest{
		SystemInstruction: sys,
		Contents:          contents,
		Tools:             toGeminiTools(tools),
		GenerationConfig:  buildGeminiGenerationConfig(c.MaxTokens, c.Effort, c.SamplingParams),
	}
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	headers := map[string]string{"x-goog-api-key": c.APIKey}
	resp, cancel, err := c.doPostHeaders(ctx, body, headers, false)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	defer cancel()

	var msg Message
	msg.Role = "assistant"
	var contentBuf strings.Builder
	var usage Usage
	var rawFinish string
	callSeq := 0

	if _, err := c.scanSSE(resp.Body, "gemini", func(data string) error {
		var chunk geminiStreamChunk
		if err := decodeStreamJSON(ctx, "gemini", data, &chunk); err != nil {
			return err
		}
		if u := chunk.UsageMetadata; u != nil {
			usage.PromptTokens = u.PromptTokenCount
			if u.CachedContentTokenCount != nil {
				usage.CachedTokens = *u.CachedContentTokenCount
				usage.CacheUsageReported = true
				usage.CacheUsageSource = "usageMetadata.cachedContentTokenCount"
			}
			usage.ReasoningTokens = u.ThoughtsTokenCount
			out := u.CandidatesTokenCount + u.ThoughtsTokenCount
			if out == 0 && u.TotalTokenCount > u.PromptTokenCount {
				out = u.TotalTokenCount - u.PromptTokenCount
			}
			usage.CompletionTokens = out
			if u.TotalTokenCount > 0 {
				usage.TotalTokens = u.TotalTokenCount
			} else {
				usage.TotalTokens = usage.PromptTokens + usage.CompletionTokens
			}
			usage.normalize()
			traceUsage(ctx, usage, usage.PromptTokens > 0, usage.CompletionTokens > 0)
		}
		if len(chunk.Candidates) == 0 {
			return nil
		}
		cand := chunk.Candidates[0]
		if cand.Content != nil {
			for _, part := range cand.Content.Parts {
				if part.Thought {
					if part.Text != "" && onThinking != nil {
						onThinking(part.Text)
					}
					continue
				}
				if part.Text != "" {
					contentBuf.WriteString(part.Text)
					if onText != nil {
						onText(part.Text)
					}
				}
				if part.FunctionCall != nil {
					callSeq++
					id := strings.TrimSpace(part.FunctionCall.ID)
					if id == "" {
						id = fmt.Sprintf("call_gemini_%d", callSeq)
					}
					args := strings.TrimSpace(string(part.FunctionCall.Args))
					if args == "" || args == "null" {
						args = "{}"
					}
					msg.ToolCalls = append(msg.ToolCalls, ToolCall{
						ID:   id,
						Type: "function",
						Function: FunctionCall{
							Name:      part.FunctionCall.Name,
							Arguments: args,
						},
					})
					if part.ThoughtSignature != "" {
						if msg.GeminiThoughtSignatures == nil {
							msg.GeminiThoughtSignatures = make(map[string]string)
						}
						msg.GeminiThoughtSignatures[id] = part.ThoughtSignature
					}
				}
			}
		}
		if cand.FinishReason != "" {
			rawFinish = cand.FinishReason
		}
		return nil
	}); err != nil {
		return err
	}

	if rawFinish == "" {
		return protocolError("gemini", "stream ended without a finishReason")
	}
	msg.Content = contentBuf.String()
	msg.FinishReason = mapGeminiFinishReason(rawFinish, len(msg.ToolCalls) > 0)
	return completeStream("gemini", msg, usage, onDone)
}
