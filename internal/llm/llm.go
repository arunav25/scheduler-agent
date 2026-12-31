// Package llm defines the model interface the agent depends on. It is
// provider-neutral: an adapter for a real provider implements Model.
package llm

import (
	"context"
	"encoding/json"
)

// Role is the author of a message.
type Role string

const (
	System    Role = "system"
	User      Role = "user"
	Assistant Role = "assistant"
	Tool      Role = "tool"
)

// ToolCall is a request from the model to run one tool.
type ToolCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// Message is one turn. ToolCalls is set on assistant messages only.
// ToolCallID is set on tool messages only and names the call they answer.
type Message struct {
	Role       Role       `json:"role"`
	Text       string     `json:"text,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	// Raw is opaque provider data: the reply's content blocks as the provider
	// sent them, thinking included. Only the adapter that made it reads it.
	// On an assistant message sent to the adapter, Raw replaces Text and ToolCalls.
	Raw json.RawMessage `json:"raw,omitempty"`
}

// ToolDef describes a tool to the model. Schema is a JSON Schema object.
type ToolDef struct {
	Name        string
	Description string
	Schema      json.RawMessage
}

// StopReason tells why the model stopped.
type StopReason string

const (
	StopEndTurn   StopReason = "end_turn"
	StopToolUse   StopReason = "tool_use"
	StopMaxTokens StopReason = "max_tokens"
	StopRefusal   StopReason = "refusal"
	StopUnknown   StopReason = "unknown" // a provider reason this code does not handle
)

// DefaultModel is the model used when ANTHROPIC_MODEL is not set.
const DefaultModel = "claude-opus-5-6"

// TimePrefix starts the line that tells the model the time of a run.
const TimePrefix = "Current time: "

// Usage counts the tokens of one call.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`

	CacheReadTokens     int `json:"cache_read_tokens,omitempty"`
	CacheCreationTokens int `json:"cache_creation_tokens,omitempty"`
}

// Total is the sum of all tokens, cached input included.
func (u Usage) Total() int {
	return u.InputTokens + u.OutputTokens + u.CacheReadTokens + u.CacheCreationTokens
}

// Request is one call to the model.
type Request struct {
	System    string
	Messages  []Message
	Tools     []ToolDef
	MaxTokens int // cap on output tokens
}

// Response is the model's reply to a Request.
type Response struct {
	Message Message
	Stop    StopReason
	StopRaw string // the provider's own stop reason, for logs only
	Usage   Usage
}

// Model answers one request. It must honour ctx.
type Model interface {
	Complete(ctx context.Context, r Request) (Response, error)
	// Name is "demo", "scripted" or the provider's model id.
	Name() string
}
