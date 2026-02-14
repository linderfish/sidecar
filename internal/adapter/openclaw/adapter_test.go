package openclaw

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/marcus/sidecar/internal/adapter"
	"github.com/marcus/sidecar/internal/adapter/cache"
)

// newTestAdapter creates an adapter pointing at the testdata directory.
func newTestAdapter(t *testing.T) *Adapter {
	t.Helper()
	dir, err := filepath.Abs("testdata")
	if err != nil {
		t.Fatal(err)
	}
	return &Adapter{
		sessionsDir:  dir,
		sessionIndex: make(map[string]string),
		metaCache:    make(map[string]sessionMetaCacheEntry),
	}
}

func TestDetect(t *testing.T) {
	a := newTestAdapter(t)

	// Should detect sessions for /test/project (matches basic-session.jsonl CWD)
	found, err := a.Detect("/test/project")
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Error("expected Detect to return true for /test/project")
	}

	// Should not detect sessions for /nonexistent/project
	found, err = a.Detect("/nonexistent/project")
	if err != nil {
		t.Fatal(err)
	}
	if found {
		t.Error("expected Detect to return false for /nonexistent/project")
	}
}

func TestSessions(t *testing.T) {
	a := newTestAdapter(t)

	sessions, err := a.Sessions("/test/project")
	if err != nil {
		t.Fatal(err)
	}

	// Should find basic-session but not different-cwd or empty-session
	if len(sessions) != 1 {
		t.Fatalf("expected 1 session, got %d", len(sessions))
	}

	s := sessions[0]
	if s.ID != "test-session-1" {
		t.Errorf("expected session ID 'test-session-1', got %q", s.ID)
	}
	if s.AdapterID != "openclaw" {
		t.Errorf("expected adapter ID 'openclaw', got %q", s.AdapterID)
	}
	if s.AdapterIcon != "🐾" {
		t.Errorf("expected adapter icon '🐾', got %q", s.AdapterIcon)
	}
	if s.MessageCount != 3 { // 1 user + 2 assistant (toolResult doesn't count)
		t.Errorf("expected 3 messages, got %d", s.MessageCount)
	}
	if s.TotalTokens == 0 {
		t.Error("expected non-zero total tokens")
	}
	if s.EstCost == 0 {
		t.Error("expected non-zero estimated cost")
	}
	if s.Name == "" {
		t.Error("expected non-empty session name")
	}
}

func TestSessionsDifferentProject(t *testing.T) {
	a := newTestAdapter(t)

	sessions, err := a.Sessions("/other/project")
	if err != nil {
		t.Fatal(err)
	}

	if len(sessions) != 1 {
		t.Fatalf("expected 1 session for /other/project, got %d", len(sessions))
	}
	if sessions[0].ID != "test-session-2" {
		t.Errorf("expected session ID 'test-session-2', got %q", sessions[0].ID)
	}
}

func TestSessionsEmptyFiltered(t *testing.T) {
	a := newTestAdapter(t)

	// Empty sessions should be filtered out even if CWD matches
	sessions, err := a.Sessions("/test/project")
	if err != nil {
		t.Fatal(err)
	}

	for _, s := range sessions {
		if s.ID == "test-session-3" {
			t.Error("empty session (test-session-3) should have been filtered out")
		}
	}
}

func TestMessages(t *testing.T) {
	a := newTestAdapter(t)

	// Populate the session index first
	_, _ = a.Sessions("/test/project")

	messages, err := a.Messages("test-session-1")
	if err != nil {
		t.Fatal(err)
	}

	// Expected: user message, assistant message (with tool call and thinking)
	// toolResult is linked back, not a separate message
	if len(messages) != 3 {
		t.Fatalf("expected 3 messages (user, assistant+tool, assistant), got %d", len(messages))
	}

	// First message: user
	if messages[0].Role != "user" {
		t.Errorf("expected first message role 'user', got %q", messages[0].Role)
	}
	if messages[0].Content != "Hello, what files are in this directory?" {
		t.Errorf("unexpected user message content: %q", messages[0].Content)
	}

	// Second message: assistant with tool call and thinking
	if messages[1].Role != "assistant" {
		t.Errorf("expected second message role 'assistant', got %q", messages[1].Role)
	}
	if len(messages[1].ToolUses) != 1 {
		t.Fatalf("expected 1 tool use, got %d", len(messages[1].ToolUses))
	}
	if messages[1].ToolUses[0].Name != "exec" {
		t.Errorf("expected tool name 'exec', got %q", messages[1].ToolUses[0].Name)
	}
	// Tool result should be linked
	if messages[1].ToolUses[0].Output == "" {
		t.Error("expected tool use output to be linked from toolResult")
	}
	if len(messages[1].ThinkingBlocks) != 1 {
		t.Errorf("expected 1 thinking block, got %d", len(messages[1].ThinkingBlocks))
	}
	if messages[1].Model != "claude-opus-4-5" {
		t.Errorf("expected model 'claude-opus-4-5', got %q", messages[1].Model)
	}

	// Third message: assistant response
	if messages[2].Role != "assistant" {
		t.Errorf("expected third message role 'assistant', got %q", messages[2].Role)
	}
}

func TestUsage(t *testing.T) {
	a := newTestAdapter(t)
	_, _ = a.Sessions("/test/project")

	usage, err := a.Usage("test-session-1")
	if err != nil {
		t.Fatal(err)
	}

	if usage.MessageCount != 3 {
		t.Errorf("expected 3 messages in usage, got %d", usage.MessageCount)
	}
	// Only assistant messages have token counts
	if usage.TotalInputTokens == 0 {
		t.Error("expected non-zero input tokens")
	}
	if usage.TotalOutputTokens == 0 {
		t.Error("expected non-zero output tokens")
	}
}

func TestWatchScope(t *testing.T) {
	a := New()
	if a.WatchScope() != 1 { // adapter.WatchScopeGlobal
		t.Error("expected WatchScopeGlobal")
	}
}

func TestCapabilities(t *testing.T) {
	a := New()
	caps := a.Capabilities()
	for _, cap := range []string{"sessions", "messages", "usage", "watch"} {
		if !caps[adapter.Capability(cap)] {
			t.Errorf("expected capability %q to be true", cap)
		}
	}
}

func TestIdentity(t *testing.T) {
	a := New()
	if a.ID() != "openclaw" {
		t.Errorf("expected ID 'openclaw', got %q", a.ID())
	}
	if a.Name() != "OpenClaw" {
		t.Errorf("expected Name 'OpenClaw', got %q", a.Name())
	}
	if a.Icon() != "🐾" {
		t.Errorf("expected Icon '🐾', got %q", a.Icon())
	}
}

func TestNonexistentSessionsDir(t *testing.T) {
	a := &Adapter{
		sessionsDir:  "/tmp/nonexistent-openclaw-test-dir",
		sessionIndex: make(map[string]string),
		metaCache:    make(map[string]sessionMetaCacheEntry),
	}

	sessions, err := a.Sessions("/test/project")
	if err != nil {
		t.Fatal(err)
	}
	if len(sessions) != 0 {
		t.Errorf("expected 0 sessions for nonexistent dir, got %d", len(sessions))
	}
}

func TestSessionByID(t *testing.T) {
	a := newTestAdapter(t)

	// Populate index
	_, _ = a.Sessions("/test/project")

	session, err := a.SessionByID("test-session-1")
	if err != nil {
		t.Fatal(err)
	}
	if session.ID != "test-session-1" {
		t.Errorf("expected session ID 'test-session-1', got %q", session.ID)
	}
	if session.MessageCount != 3 {
		t.Errorf("expected 3 messages, got %d", session.MessageCount)
	}
}

func TestCwdMatchesProject(t *testing.T) {
	tests := []struct {
		project string
		cwd     string
		want    bool
	}{
		{"/test/project", "/test/project", true},
		{"/test/project", "/test/project/subdir", true},
		{"/test/project", "/other/project", false},
		{"/test/project", "", false},
		{"", "/test/project", false},
	}

	for _, tt := range tests {
		got := cwdMatchesProject(tt.project, tt.cwd)
		if got != tt.want {
			t.Errorf("cwdMatchesProject(%q, %q) = %v, want %v", tt.project, tt.cwd, got, tt.want)
		}
	}
}

func TestParseContent(t *testing.T) {
	// String content
	text, blocks := parseContent([]byte(`"hello world"`))
	if text != "hello world" {
		t.Errorf("expected 'hello world', got %q", text)
	}
	if len(blocks) != 1 {
		t.Fatalf("expected 1 block, got %d", len(blocks))
	}

	// Array content
	text, blocks = parseContent([]byte(`[{"type":"text","text":"line1"},{"type":"text","text":"line2"}]`))
	if text != "line1\nline2" {
		t.Errorf("expected 'line1\\nline2', got %q", text)
	}
	if len(blocks) != 2 {
		t.Fatalf("expected 2 blocks, got %d", len(blocks))
	}
}

func TestParseAssistantContent(t *testing.T) {
	raw := []byte(`[
		{"type":"thinking","thinking":"Let me think..."},
		{"type":"text","text":"Here is my answer."},
		{"type":"toolCall","id":"tc1","name":"read","arguments":{"path":"/foo"}}
	]`)

	text, toolUses, thinking, contentBlocks := parseAssistantContent(raw)

	if text != "Here is my answer." {
		t.Errorf("unexpected text: %q", text)
	}
	if len(toolUses) != 1 {
		t.Fatalf("expected 1 tool use, got %d", len(toolUses))
	}
	if toolUses[0].Name != "read" {
		t.Errorf("expected tool name 'read', got %q", toolUses[0].Name)
	}
	if len(thinking) != 1 {
		t.Fatalf("expected 1 thinking block, got %d", len(thinking))
	}
	if thinking[0].Content != "Let me think..." {
		t.Errorf("unexpected thinking content: %q", thinking[0].Content)
	}
	if len(contentBlocks) != 3 {
		t.Errorf("expected 3 content blocks, got %d", len(contentBlocks))
	}
}

func TestExtractToolResultContent(t *testing.T) {
	// Array content
	result := extractToolResultContent([]byte(`[{"type":"text","text":"success"}]`))
	if result != "success" {
		t.Errorf("expected 'success', got %q", result)
	}

	// String content
	result = extractToolResultContent([]byte(`"plain result"`))
	if result != "plain result" {
		t.Errorf("expected 'plain result', got %q", result)
	}
}

func TestTruncateTitle(t *testing.T) {
	short := "hello"
	if truncateTitle(short, 10) != "hello" {
		t.Error("short string should not be truncated")
	}

	long := "this is a very long title that should be truncated at some point"
	result := truncateTitle(long, 20)
	if len(result) > 20 {
		t.Errorf("result length %d exceeds max 20", len(result))
	}
	if !contains(result, "...") {
		t.Error("truncated title should end with ...")
	}
}

func TestShortID(t *testing.T) {
	if shortID("abcdefghijklmnop") != "abcdefgh" {
		t.Error("expected first 8 chars")
	}
	if shortID("abc") != "abc" {
		t.Error("short ID should return full string")
	}
}

// TestIncrementalParsing verifies that appending to a session file
// produces the same messages as a full parse.
func TestIncrementalParsing(t *testing.T) {
	// Create a temp file with the first part of the session
	dir := t.TempDir()
	path := filepath.Join(dir, "incremental-test.jsonl")

	part1 := `{"type":"session","version":3,"id":"inc-1","timestamp":"2026-02-01T00:00:00Z","cwd":"/test/project"}
{"type":"message","id":"m1","parentId":null,"timestamp":"2026-02-01T00:00:01Z","message":{"role":"user","content":[{"type":"text","text":"first message"}]}}
{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-02-01T00:00:02Z","message":{"role":"assistant","content":[{"type":"text","text":"first reply"}],"model":"claude-opus-4-5","usage":{"input":100,"output":50,"cacheRead":0,"cacheWrite":0,"totalTokens":150,"cost":{"total":0.005}}}}
`
	if err := os.WriteFile(path, []byte(part1), 0644); err != nil {
		t.Fatal(err)
	}

	a := &Adapter{
		sessionsDir:  dir,
		sessionIndex: map[string]string{"inc-1": path},
		metaCache:    make(map[string]sessionMetaCacheEntry),
		msgCache:     cache.New[messageCacheEntry](10),
	}

	// First parse (full)
	msgs1, err := a.Messages("inc-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs1) != 2 {
		t.Fatalf("expected 2 messages after part1, got %d", len(msgs1))
	}

	// Append more data
	part2 := `{"type":"message","id":"m3","parentId":"m2","timestamp":"2026-02-01T00:00:03Z","message":{"role":"user","content":[{"type":"text","text":"second question"}]}}
{"type":"message","id":"m4","parentId":"m3","timestamp":"2026-02-01T00:00:04Z","message":{"role":"assistant","content":[{"type":"text","text":"second reply"}],"model":"claude-opus-4-5","usage":{"input":200,"output":60,"cacheRead":0,"cacheWrite":0,"totalTokens":260,"cost":{"total":0.008}}}}
`
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(part2); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	// Second parse (should be incremental)
	msgs2, err := a.Messages("inc-1")
	if err != nil {
		t.Fatal(err)
	}
	if len(msgs2) != 4 {
		t.Fatalf("expected 4 messages after part2, got %d", len(msgs2))
	}

	// Verify incremental includes the original messages
	if msgs2[0].Content != "first message" {
		t.Errorf("first message content mismatch: %q", msgs2[0].Content)
	}
	if msgs2[2].Content != "second question" {
		t.Errorf("third message content mismatch: %q", msgs2[2].Content)
	}
}

func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s[len(s)-len(substr):] == substr || containsHelper(s, substr))
}

func containsHelper(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}
