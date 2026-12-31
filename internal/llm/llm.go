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
)

// Usage counts the tokens of one call.
type Usage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
}

// Total is the sum of input and output tokens.
func (u Usage) Total() int { return u.InputTokens + u.OutputTokens }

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
	Usage   Usage
}

// Model answers one request. It must honour ctx.
type Model interface {
	Complete(ctx context.Context, r Request) (Response, error)
}
