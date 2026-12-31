package llm

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/shared/constant"
)

const publicBaseURL = "https://api.anthropic.com"

// AnthropicConfig configures the adapter. BaseURL is for tests; empty means
// the public API.
type AnthropicConfig struct {
	APIKey  string
	Model   string
	BaseURL string
}

// Anthropic is a Model backed by Anthropic's Messages API. It makes one
// non-streaming call per Complete. The SDK retries 429, overload and network
// errors twice with backoff and honours Retry-After; the call's context bounds
// all attempts and waits. Other failures return *Error.
type Anthropic struct {
	client anthropic.Client
	model  string
}

// NewAnthropic builds the adapter. The key and the address are passed
// explicitly: nothing is read from the environment, so ANTHROPIC_BASE_URL or
// ANTHROPIC_AUTH_TOKEN cannot change where the key goes.
func NewAnthropic(c AnthropicConfig) *Anthropic {
	base := c.BaseURL
	if base == "" {
		base = publicBaseURL
	}
	model := c.Model
	if model == "" {
		model = DefaultModel
	}
	return &Anthropic{model: model, client: anthropic.NewClient(
		option.WithoutEnvironmentDefaults(),
		option.WithAPIKey(c.APIKey),
		option.WithBaseURL(base),
		option.WithMaxRetries(2),
	)}
}

// Name returns the model id.
func (a *Anthropic) Name() string { return a.model }

// Complete sends one request and maps the reply.
func (a *Anthropic) Complete(ctx context.Context, r Request) (Response, error) {
	p := anthropic.MessageNewParams{
		Model:        anthropic.Model(a.model),
		MaxTokens:    int64(r.MaxTokens),
		Messages:     toParams(r.Messages),
		OutputConfig: anthropic.OutputConfigParam{Effort: anthropic.OutputConfigEffortMedium},
		CacheControl: anthropic.CacheControlEphemeralParam{Type: constant.ValueOf[constant.Ephemeral]()},
	}
	if r.System != "" {
		p.System = []anthropic.TextBlockParam{{Text: r.System}}
	}
	for _, t := range r.Tools {
		tp, err := toolParam(t)
		if err != nil {
			return Response{}, err
		}
		p.Tools = append(p.Tools, anthropic.ToolUnionParam{OfTool: &tp})
	}
	msg, err := a.client.Messages.New(ctx, p)
	if err != nil {
		return Response{}, mapError(ctx, err)
	}
	return mapResponse(msg), nil
}

func toolParam(t ToolDef) (anthropic.ToolParam, error) {
	var schema map[string]any
	if len(t.Schema) > 0 {
		if err := json.Unmarshal(t.Schema, &schema); err != nil {
			return anthropic.ToolParam{}, errors.New("llm: tool " + t.Name + " has an invalid schema")
		}
	}
	in := anthropic.ToolInputSchemaParam{Properties: schema["properties"]}
	if req, ok := schema["required"].([]any); ok {
		for _, v := range req {
			if s, ok := v.(string); ok {
				in.Required = append(in.Required, s)
			}
		}
	}
	delete(schema, "type")
	delete(schema, "properties")
	delete(schema, "required")
	in.ExtraFields = schema
	tp := anthropic.ToolParam{Name: t.Name, InputSchema: in}
	if t.Description != "" {
		tp.Description = anthropic.String(t.Description)
	}
	return tp, nil
}

func mapResponse(m *anthropic.Message) Response {
	var texts []string
	var calls []ToolCall
	raws := make([]json.RawMessage, 0, len(m.Content))
	for _, b := range m.Content {
		raws = append(raws, json.RawMessage(b.RawJSON()))
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
		case "tool_use":
			calls = append(calls, ToolCall{ID: b.ID, Name: b.Name, Input: b.Input})
		}
	}
	raw, _ := json.Marshal(raws)
	stop := StopUnknown
	switch m.StopReason {
	case anthropic.StopReasonEndTurn:
		stop = StopEndTurn
	case anthropic.StopReasonToolUse:
		stop = StopToolUse
	case anthropic.StopReasonMaxTokens:
		stop = StopMaxTokens
	case anthropic.StopReasonRefusal:
		stop = StopRefusal
	}
	return Response{
		Message: Message{Role: Assistant, Text: strings.Join(texts, ""), ToolCalls: calls, Raw: raw},
		Stop:    stop,
		StopRaw: string(m.StopReason),
		Usage: Usage{
			InputTokens: int(m.Usage.InputTokens), OutputTokens: int(m.Usage.OutputTokens),
			CacheReadTokens: int(m.Usage.CacheReadInputTokens), CacheCreationTokens: int(m.Usage.CacheCreationInputTokens),
		},
	}
}

// mapError returns the context's error when the context ended, and otherwise
// an *Error built from the status only. The SDK's own text is dropped.
func mapError(ctx context.Context, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var ae *anthropic.Error
	if errors.As(err, &ae) {
		return &Error{Kind: kindOf(ae.StatusCode), Status: ae.StatusCode, RequestID: ae.RequestID}
	}
	return &Error{Kind: KindNetwork}
}
