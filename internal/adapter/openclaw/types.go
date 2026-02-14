package openclaw

import (
	"encoding/json"
	"time"
)

// RawLine represents any JSONL line from an OpenClaw session.
type RawLine struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	ParentID  string          `json:"parentId"`
	Timestamp time.Time       `json:"timestamp"`
	Message   *MessageContent `json:"message,omitempty"`

	// Session header fields (type="session")
	Version int    `json:"version,omitempty"`
	CWD     string `json:"cwd,omitempty"`

	// Model change fields (type="model_change")
	Provider string `json:"provider,omitempty"`
	ModelID  string `json:"modelId,omitempty"`
}

// MessageContent holds the actual message data.
type MessageContent struct {
	Role       string          `json:"role"`    // "user", "assistant", "toolResult"
	Content    json.RawMessage `json:"content"` // array of content blocks
	Model      string          `json:"model,omitempty"`
	Provider   string          `json:"provider,omitempty"`
	API        string          `json:"api,omitempty"`
	Usage      *Usage          `json:"usage,omitempty"`
	StopReason string          `json:"stopReason,omitempty"`
	ToolCallID string          `json:"toolCallId,omitempty"` // for toolResult role
	ToolName   string          `json:"toolName,omitempty"`   // for toolResult role
	Details    json.RawMessage `json:"details,omitempty"`    // for toolResult extra info
}

// Usage tracks token usage for a message.
type Usage struct {
	Input       int   `json:"input"`
	Output      int   `json:"output"`
	CacheRead   int   `json:"cacheRead"`
	CacheWrite  int   `json:"cacheWrite"`
	TotalTokens int   `json:"totalTokens"`
	Cost        *Cost `json:"cost,omitempty"`
}

// Cost holds pre-calculated cost data.
type Cost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	Total      float64 `json:"total"`
}

// ContentBlock represents a block in the content array.
type ContentBlock struct {
	Type              string          `json:"type"`                        // "text", "thinking", "toolCall", "image"
	Text              string          `json:"text,omitempty"`              // for text blocks
	Thinking          string          `json:"thinking,omitempty"`          // for thinking blocks
	ThinkingSignature string          `json:"thinkingSignature,omitempty"` // for thinking blocks
	ID                string          `json:"id,omitempty"`                // for toolCall (the tool_use_id)
	Name              string          `json:"name,omitempty"`              // for toolCall (tool name)
	Arguments         json.RawMessage `json:"arguments,omitempty"`         // for toolCall (tool input)
}

// SessionMetadata holds extracted metadata from a session file.
type SessionMetadata struct {
	Path             string
	SessionID        string
	CWD              string
	Version          int
	FirstMsg         time.Time
	LastMsg          time.Time
	MsgCount         int
	TotalTokens      int
	EstCost          float64
	PrimaryModel     string
	FirstUserMessage string
}
