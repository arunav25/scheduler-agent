package llm

import "fmt"

// ErrKind says why a model call failed.
type ErrKind string

const (
	KindAuth       ErrKind = "auth"
	KindBilling    ErrKind = "billing"
	KindPermission ErrKind = "permission_or_model"
	KindRateLimit  ErrKind = "rate_limit"
	KindInvalid    ErrKind = "invalid_request"
	KindNetwork    ErrKind = "network"
)

// Error is a failed model call. It holds the status and the request id only:
// never the provider's message, body or headers, which could echo a secret.
type Error struct {
	Kind      ErrKind
	Status    int // 0 for transport errors
	RequestID string
}

func (e *Error) Error() string {
	if e.Status == 0 {
		return fmt.Sprintf("llm: %s", e.Kind)
	}
	return fmt.Sprintf("llm: %s (status %d)", e.Kind, e.Status)
}

// UserMessage is a fixed text that is safe to show to the user.
func (e *Error) UserMessage() string {
	switch e.Kind {
	case KindAuth:
		return "The API key was refused. Check ANTHROPIC_API_KEY."
	case KindBilling:
		return "The Anthropic account has a billing problem. Check its credit, then try again."
	case KindPermission:
		return "The API key cannot use this model, or the model name is wrong. Check ANTHROPIC_MODEL."
	case KindRateLimit:
		return "The model service is busy or over its rate limit. Please try again in a minute."
	case KindInvalid:
		return "The model service rejected the request. Check that the Anthropic account has credit and may use this model. If it does, please report this."
	}
	return "The model service could not be reached. Please try again."
}

// kindOf maps an HTTP status to a kind.
func kindOf(status int) ErrKind {
	switch {
	case status == 401:
		return KindAuth
	case status == 402:
		return KindBilling
	case status == 403, status == 404:
		return KindPermission
	case status == 429, status == 529, status == 503:
		return KindRateLimit
	case status >= 400 && status < 500:
		return KindInvalid
	}
	return KindNetwork
}
