package openclaw

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/marcus/sidecar/internal/adapter"
	"github.com/marcus/sidecar/internal/adapter/cache"
)

const (
	adapterID           = "openclaw"
	adapterName         = "OpenClaw"
	metaCacheMaxEntries = 2048
	msgCacheMaxEntries  = 128
	dirCacheTTL         = 500 * time.Millisecond
)

// dirCacheEntry caches the directory listing with expiration.
type dirCacheEntry struct {
	files     []sessionFileEntry
	expiresAt time.Time
}

// Adapter implements the adapter.Adapter interface for OpenClaw sessions.
type Adapter struct {
	sessionsDir  string
	sessionIndex map[string]string // sessionID -> file path
	metaCache    map[string]sessionMetaCacheEntry
	msgCache     *cache.Cache[messageCacheEntry]
	dirCache     *dirCacheEntry
	mu           sync.RWMutex // guards sessionIndex
	metaMu       sync.RWMutex // guards metaCache
	dirCacheMu   sync.RWMutex // guards dirCache
}

// messageCacheEntry holds cached messages with incremental parsing state.
type messageCacheEntry struct {
	messages    []adapter.Message
	toolUseRefs map[string]toolUseRef // tool call ID -> location for result linking
	byteOffset  int64
}

// toolUseRef tracks location of a tool use for deferred result linking.
type toolUseRef struct {
	msgIdx     int
	toolIdx    int
	contentIdx int
}

// sessionFileEntry holds a session file path with its FileInfo.
type sessionFileEntry struct {
	path string
	info os.FileInfo
}

type sessionMetaCacheEntry struct {
	meta       *SessionMetadata
	modTime    time.Time
	size       int64
	lastAccess time.Time
	byteOffset int64              // for incremental metadata parsing
	modelCount map[string]int     // per-model message counts
}

// New creates a new OpenClaw adapter.
func New() *Adapter {
	home, _ := os.UserHomeDir()
	return &Adapter{
		sessionsDir:  filepath.Join(home, ".openclaw", "agents", "main", "sessions"),
		sessionIndex: make(map[string]string),
		metaCache:    make(map[string]sessionMetaCacheEntry),
		msgCache:     cache.New[messageCacheEntry](msgCacheMaxEntries),
	}
}

// ID returns the adapter identifier.
func (a *Adapter) ID() string { return adapterID }

// Name returns the human-readable adapter name.
func (a *Adapter) Name() string { return adapterName }

// Icon returns the adapter icon for badge display.
func (a *Adapter) Icon() string { return "🐾" }

// WatchScope returns Global because OpenClaw watches a single global sessions directory.
func (a *Adapter) WatchScope() adapter.WatchScope {
	return adapter.WatchScopeGlobal
}

// Detect checks if OpenClaw sessions exist for the given project.
func (a *Adapter) Detect(projectRoot string) (bool, error) {
	files, err := a.sessionFiles()
	if err != nil {
		return false, err
	}
	for _, f := range files {
		meta, err := a.sessionMetadata(f.path, f.info)
		if err != nil {
			continue
		}
		if cwdMatchesProject(projectRoot, meta.CWD) {
			return true, nil
		}
	}
	return false, nil
}

// Capabilities returns the supported features.
func (a *Adapter) Capabilities() adapter.CapabilitySet {
	return adapter.CapabilitySet{
		adapter.CapSessions: true,
		adapter.CapMessages: true,
		adapter.CapUsage:    true,
		adapter.CapWatch:    true,
	}
}

// Sessions returns all sessions for the given project, sorted by update time.
func (a *Adapter) Sessions(projectRoot string) ([]adapter.Session, error) {
	files, err := a.sessionFiles()
	if err != nil {
		return nil, err
	}

	resolvedProject := newResolvedProjectPath(projectRoot)

	sessions := make([]adapter.Session, 0, len(files))
	seenPaths := make(map[string]struct{}, len(files))
	newIndex := make(map[string]string, len(files))

	for _, f := range files {
		seenPaths[f.path] = struct{}{}
		meta, err := a.sessionMetadata(f.path, f.info)
		if err != nil {
			continue
		}
		if !resolvedProject.matchesCWD(meta.CWD) {
			continue
		}

		// Skip sessions with no messages
		if meta.MsgCount == 0 {
			continue
		}

		name := ""
		if meta.FirstUserMessage != "" {
			name = truncateTitle(meta.FirstUserMessage, 120)
		}
		if name == "" {
			name = shortID(meta.SessionID)
		}

		newIndex[meta.SessionID] = f.path

		sessions = append(sessions, adapter.Session{
			ID:           meta.SessionID,
			Name:         name,
			AdapterID:    adapterID,
			AdapterName:  adapterName,
			AdapterIcon:  a.Icon(),
			CreatedAt:    meta.FirstMsg,
			UpdatedAt:    meta.LastMsg,
			Duration:     meta.LastMsg.Sub(meta.FirstMsg),
			IsActive:     time.Since(meta.LastMsg) < 5*time.Minute,
			TotalTokens:  meta.TotalTokens,
			EstCost:      meta.EstCost,
			MessageCount: meta.MsgCount,
			FileSize:     f.info.Size(),
			Path:         f.path,
		})
	}

	a.mu.Lock()
	a.sessionIndex = newIndex
	a.mu.Unlock()

	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].UpdatedAt.After(sessions[j].UpdatedAt)
	})

	a.pruneSessionMetaCache(seenPaths)

	return sessions, nil
}

// SessionByID returns a single session by ID without scanning the directory.
// Implements adapter.TargetedRefresher.
func (a *Adapter) SessionByID(sessionID string) (*adapter.Session, error) {
	path := a.sessionFilePath(sessionID)
	if path == "" {
		return nil, fmt.Errorf("session %s not found", sessionID)
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	meta, err := a.sessionMetadata(path, info)
	if err != nil {
		return nil, err
	}
	if meta.MsgCount == 0 {
		return nil, fmt.Errorf("session %s has no messages", sessionID)
	}

	name := ""
	if meta.FirstUserMessage != "" {
		name = truncateTitle(meta.FirstUserMessage, 120)
	}
	if name == "" {
		name = shortID(meta.SessionID)
	}

	return &adapter.Session{
		ID:           meta.SessionID,
		Name:         name,
		AdapterID:    adapterID,
		AdapterName:  adapterName,
		AdapterIcon:  a.Icon(),
		CreatedAt:    meta.FirstMsg,
		UpdatedAt:    meta.LastMsg,
		Duration:     meta.LastMsg.Sub(meta.FirstMsg),
		IsActive:     time.Since(meta.LastMsg) < 5*time.Minute,
		TotalTokens:  meta.TotalTokens,
		EstCost:      meta.EstCost,
		MessageCount: meta.MsgCount,
		FileSize:     info.Size(),
		Path:         path,
	}, nil
}

// Messages returns all messages for the given session.
// Uses caching with incremental parsing for append-only growth optimization.
func (a *Adapter) Messages(sessionID string) ([]adapter.Message, error) {
	path := a.sessionFilePath(sessionID)
	if path == "" {
		return nil, nil
	}

	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	if a.msgCache != nil {
		cached, offset, cachedSize, cachedModTime, ok := a.msgCache.GetWithOffset(path)
		if ok {
			if info.Size() == cachedSize && info.ModTime().Equal(cachedModTime) {
				return copyMessages(cached.messages), nil
			}
			if info.Size() > cachedSize && offset > 0 {
				messages, entry, err := a.parseMessagesIncremental(path, cached, offset, info)
				if err == nil {
					a.msgCache.Set(path, entry, info.Size(), info.ModTime(), entry.byteOffset)
					return messages, nil
				}
			}
		}
	}

	messages, entry, err := a.parseMessagesFull(path, info)
	if err != nil {
		return nil, err
	}

	if a.msgCache != nil {
		a.msgCache.Set(path, entry, info.Size(), info.ModTime(), entry.byteOffset)
	}
	return messages, nil
}

// parseMessagesFull parses all messages from a session file.
func (a *Adapter) parseMessagesFull(path string, info os.FileInfo) ([]adapter.Message, messageCacheEntry, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, messageCacheEntry{}, err
	}
	defer func() { _ = file.Close() }()

	var messages []adapter.Message
	toolUseRefs := make(map[string]toolUseRef)
	var bytesRead int64

	scanner := bufio.NewScanner(file)
	buf := cache.GetScannerBuffer()
	defer cache.PutScannerBuffer(buf)
	scanner.Buffer(buf, 10*1024*1024)

	for scanner.Scan() {
		line := scanner.Bytes()
		bytesRead += int64(len(line)) + 1

		a.processMessageLine(line, &messages, toolUseRefs)
	}

	if err := scanner.Err(); err != nil {
		return messages, messageCacheEntry{}, err
	}

	entry := messageCacheEntry{
		messages:    copyMessages(messages),
		toolUseRefs: copyToolUseRefs(toolUseRefs),
		byteOffset:  bytesRead,
	}

	a.invalidateSessionMetaCacheIfChanged(path, info)
	return messages, entry, nil
}

// parseMessagesIncremental resumes parsing from a byte offset.
func (a *Adapter) parseMessagesIncremental(path string, cached messageCacheEntry, startOffset int64, info os.FileInfo) ([]adapter.Message, messageCacheEntry, error) {
	reader, err := cache.NewIncrementalReader(path, startOffset)
	if err != nil {
		return nil, messageCacheEntry{}, err
	}
	defer func() { _ = reader.Close() }()

	messages := copyMessages(cached.messages)
	toolUseRefs := copyToolUseRefs(cached.toolUseRefs)

	for {
		line, err := reader.Next()
		if err != nil {
			if err == io.EOF {
				break
			}
			return nil, messageCacheEntry{}, err
		}

		a.processMessageLine(line, &messages, toolUseRefs)
	}

	entry := messageCacheEntry{
		messages:    copyMessages(messages),
		toolUseRefs: copyToolUseRefs(toolUseRefs),
		byteOffset:  reader.Offset(),
	}

	a.invalidateSessionMetaCacheIfChanged(path, info)
	return messages, entry, nil
}

// processMessageLine parses a single JSONL line and appends messages or links tool results.
func (a *Adapter) processMessageLine(line []byte, messages *[]adapter.Message, toolUseRefs map[string]toolUseRef) {
	var raw RawLine
	if err := json.Unmarshal(line, &raw); err != nil {
		return
	}

	if raw.Type != "message" || raw.Message == nil {
		return
	}

	switch raw.Message.Role {
	case "user":
		content, contentBlocks := parseContent(raw.Message.Content)
		msg := adapter.Message{
			ID:            raw.ID,
			Role:          "user",
			Content:       content,
			Timestamp:     raw.Timestamp,
			ContentBlocks: contentBlocks,
		}
		*messages = append(*messages, msg)

	case "assistant":
		content, toolUses, thinkingBlocks, contentBlocks := parseAssistantContent(raw.Message.Content)
		msg := adapter.Message{
			ID:             raw.ID,
			Role:           "assistant",
			Content:        content,
			Timestamp:      raw.Timestamp,
			Model:          raw.Message.Model,
			ToolUses:       toolUses,
			ThinkingBlocks: thinkingBlocks,
			ContentBlocks:  contentBlocks,
		}

		if raw.Message.Usage != nil {
			msg.TokenUsage = adapter.TokenUsage{
				InputTokens:  raw.Message.Usage.Input,
				OutputTokens: raw.Message.Usage.Output,
				CacheRead:    raw.Message.Usage.CacheRead,
				CacheWrite:   raw.Message.Usage.CacheWrite,
			}
		}

		msgIdx := len(*messages)
		*messages = append(*messages, msg)

		// Track tool uses for result linking
		for toolIdx, tu := range toolUses {
			if tu.ID != "" {
				contentIdx := -1
				for ci, cb := range contentBlocks {
					if cb.Type == "tool_use" && cb.ToolUseID == tu.ID {
						contentIdx = ci
						break
					}
				}
				toolUseRefs[tu.ID] = toolUseRef{
					msgIdx:     msgIdx,
					toolIdx:    toolIdx,
					contentIdx: contentIdx,
				}
			}
		}

	case "toolResult":
		// Link tool result back to the originating tool call
		if raw.Message.ToolCallID == "" {
			return
		}
		ref, ok := toolUseRefs[raw.Message.ToolCallID]
		if !ok {
			return
		}

		resultContent := extractToolResultContent(raw.Message.Content)

		if ref.toolIdx >= 0 && ref.toolIdx < len((*messages)[ref.msgIdx].ToolUses) {
			(*messages)[ref.msgIdx].ToolUses[ref.toolIdx].Output = resultContent
		}
		if ref.contentIdx >= 0 && ref.contentIdx < len((*messages)[ref.msgIdx].ContentBlocks) {
			(*messages)[ref.msgIdx].ContentBlocks[ref.contentIdx].ToolOutput = resultContent
		}

		delete(toolUseRefs, raw.Message.ToolCallID)
	}
}

// Usage returns aggregate usage stats for the given session.
func (a *Adapter) Usage(sessionID string) (*adapter.UsageStats, error) {
	messages, err := a.Messages(sessionID)
	if err != nil {
		return nil, err
	}

	stats := &adapter.UsageStats{}
	for _, m := range messages {
		stats.TotalInputTokens += m.InputTokens
		stats.TotalOutputTokens += m.OutputTokens
		stats.TotalCacheRead += m.CacheRead
		stats.TotalCacheWrite += m.CacheWrite
		stats.MessageCount++
	}

	return stats, nil
}

// Watch returns a channel that emits events when session data changes.
func (a *Adapter) Watch(projectRoot string) (<-chan adapter.Event, io.Closer, error) {
	return NewWatcher(a.sessionsDir)
}

// --- Session file discovery ---

func (a *Adapter) sessionFiles() ([]sessionFileEntry, error) {
	a.dirCacheMu.RLock()
	if a.dirCache != nil && time.Now().Before(a.dirCache.expiresAt) {
		files := a.dirCache.files
		a.dirCacheMu.RUnlock()
		return files, nil
	}
	a.dirCacheMu.RUnlock()

	entries, err := os.ReadDir(a.sessionsDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	files := make([]sessionFileEntry, 0, len(entries))
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".jsonl") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		files = append(files, sessionFileEntry{
			path: filepath.Join(a.sessionsDir, e.Name()),
			info: info,
		})
	}

	a.dirCacheMu.Lock()
	a.dirCache = &dirCacheEntry{
		files:     files,
		expiresAt: time.Now().Add(dirCacheTTL),
	}
	a.dirCacheMu.Unlock()

	return files, nil
}

func (a *Adapter) sessionFilePath(sessionID string) string {
	a.mu.RLock()
	if path, ok := a.sessionIndex[sessionID]; ok {
		a.mu.RUnlock()
		return path
	}
	a.mu.RUnlock()

	// Fallback: check for file directly (OpenClaw uses session ID as filename)
	path := filepath.Join(a.sessionsDir, sessionID+".jsonl")
	if _, err := os.Stat(path); err == nil {
		a.mu.Lock()
		a.sessionIndex[sessionID] = path
		a.mu.Unlock()
		return path
	}

	return ""
}

// --- Metadata parsing ---

func (a *Adapter) sessionMetadata(path string, info os.FileInfo) (*SessionMetadata, error) {
	now := time.Now()

	a.metaMu.Lock()
	entry, cached := a.metaCache[path]
	if cached {
		if entry.size == info.Size() && entry.modTime.Equal(info.ModTime()) {
			entry.lastAccess = now
			a.metaCache[path] = entry
			metaCopy := *entry.meta
			a.metaMu.Unlock()
			return &metaCopy, nil
		}
		if info.Size() > entry.size && entry.byteOffset > 0 {
			a.metaMu.Unlock()
			meta, newOffset, mc, err := a.parseSessionMetadataIncremental(path, entry.meta, entry.byteOffset, entry.modelCount)
			if err == nil {
				a.metaMu.Lock()
				a.metaCache[path] = sessionMetaCacheEntry{
					meta:       meta,
					modTime:    info.ModTime(),
					size:       info.Size(),
					lastAccess: now,
					byteOffset: newOffset,
					modelCount: mc,
				}
				a.enforceSessionMetaCacheLimitLocked()
				a.metaMu.Unlock()
				return meta, nil
			}
			// Fall through to full parse
		} else {
			a.metaMu.Unlock()
		}
	} else {
		a.metaMu.Unlock()
	}

	meta, offset, mc, err := a.parseSessionMetadataFull(path)
	if err != nil {
		return nil, err
	}

	a.metaMu.Lock()
	a.metaCache[path] = sessionMetaCacheEntry{
		meta:       meta,
		modTime:    info.ModTime(),
		size:       info.Size(),
		lastAccess: now,
		byteOffset: offset,
		modelCount: mc,
	}
	a.enforceSessionMetaCacheLimitLocked()
	a.metaMu.Unlock()
	return meta, nil
}

func (a *Adapter) parseSessionMetadataFull(path string) (*SessionMetadata, int64, map[string]int, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, nil, err
	}
	defer func() { _ = file.Close() }()

	meta := &SessionMetadata{
		Path:      path,
		SessionID: strings.TrimSuffix(filepath.Base(path), ".jsonl"),
	}

	scanner := bufio.NewScanner(file)
	buf := cache.GetScannerBuffer()
	defer cache.PutScannerBuffer(buf)
	scanner.Buffer(buf, 10*1024*1024)

	modelCount := make(map[string]int)
	var bytesRead int64

	for scanner.Scan() {
		line := scanner.Bytes()
		bytesRead += int64(len(line)) + 1
		a.processMetadataLine(line, meta, modelCount)
	}

	a.finalizeMetadata(meta, modelCount)
	return meta, bytesRead, modelCount, nil
}

func (a *Adapter) parseSessionMetadataIncremental(path string, base *SessionMetadata, offset int64, baseModelCount map[string]int) (*SessionMetadata, int64, map[string]int, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, 0, nil, err
	}
	defer func() { _ = file.Close() }()

	if _, err := file.Seek(offset, 0); err != nil {
		return nil, 0, nil, err
	}

	meta := &SessionMetadata{
		Path:             base.Path,
		SessionID:        base.SessionID,
		CWD:              base.CWD,
		Version:          base.Version,
		FirstMsg:         base.FirstMsg,
		LastMsg:          base.LastMsg,
		MsgCount:         base.MsgCount,
		TotalTokens:      base.TotalTokens,
		EstCost:          base.EstCost,
		FirstUserMessage: base.FirstUserMessage,
	}

	modelCount := make(map[string]int, len(baseModelCount))
	for k, v := range baseModelCount {
		modelCount[k] = v
	}

	scanner := bufio.NewScanner(file)
	buf := cache.GetScannerBuffer()
	defer cache.PutScannerBuffer(buf)
	scanner.Buffer(buf, 10*1024*1024)

	bytesRead := offset
	for scanner.Scan() {
		line := scanner.Bytes()
		bytesRead += int64(len(line)) + 1
		a.processMetadataLine(line, meta, modelCount)
	}

	a.finalizeMetadata(meta, modelCount)
	return meta, bytesRead, modelCount, nil
}

func (a *Adapter) processMetadataLine(line []byte, meta *SessionMetadata, modelCount map[string]int) {
	var raw RawLine
	if err := json.Unmarshal(line, &raw); err != nil {
		return
	}

	switch raw.Type {
	case "session":
		// Session header: extract CWD, version, session ID
		if meta.CWD == "" {
			meta.CWD = raw.CWD
		}
		if meta.Version == 0 {
			meta.Version = raw.Version
		}
		// Prefer the session header's ID over the filename-derived default
		if raw.ID != "" {
			meta.SessionID = raw.ID
		}
		return

	case "model_change":
		if raw.ModelID != "" {
			modelCount[raw.ModelID]++
		}
		return

	case "message":
		// Only count user/assistant messages
		if raw.Message == nil {
			return
		}
		role := raw.Message.Role
		if role != "user" && role != "assistant" {
			return
		}

		if meta.FirstMsg.IsZero() {
			meta.FirstMsg = raw.Timestamp
		}
		meta.LastMsg = raw.Timestamp
		meta.MsgCount++

		// Extract first user message for title
		if meta.FirstUserMessage == "" && role == "user" {
			content, _ := parseContent(raw.Message.Content)
			if content != "" {
				meta.FirstUserMessage = content
			}
		}

		// Accumulate tokens and cost from assistant messages
		if role == "assistant" && raw.Message.Usage != nil {
			usage := raw.Message.Usage
			meta.TotalTokens += usage.Input + usage.Output + usage.CacheRead + usage.CacheWrite
			if usage.Cost != nil {
				meta.EstCost += usage.Cost.Total
			}
			if raw.Message.Model != "" {
				modelCount[raw.Message.Model]++
			}
		}
	}
}

func (a *Adapter) finalizeMetadata(meta *SessionMetadata, modelCount map[string]int) {
	// Determine primary model
	var maxCount int
	for model, count := range modelCount {
		if count > maxCount {
			maxCount = count
			meta.PrimaryModel = model
		}
	}

	if meta.FirstMsg.IsZero() {
		meta.FirstMsg = time.Now()
		meta.LastMsg = time.Now()
	}
}

// --- Cache management ---

func (a *Adapter) pruneSessionMetaCache(seenPaths map[string]struct{}) {
	a.metaMu.Lock()
	for path := range a.metaCache {
		if _, ok := seenPaths[path]; !ok {
			delete(a.metaCache, path)
		}
	}
	a.enforceSessionMetaCacheLimitLocked()
	a.metaMu.Unlock()
}

func (a *Adapter) enforceSessionMetaCacheLimitLocked() {
	excess := len(a.metaCache) - metaCacheMaxEntries
	if excess <= 0 {
		return
	}

	type pathAccess struct {
		path       string
		lastAccess time.Time
	}
	entries := make([]pathAccess, 0, len(a.metaCache))
	for path, entry := range a.metaCache {
		entries = append(entries, pathAccess{path, entry.lastAccess})
	}

	sort.Slice(entries, func(i, j int) bool {
		return entries[i].lastAccess.Before(entries[j].lastAccess)
	})

	for i := 0; i < excess; i++ {
		delete(a.metaCache, entries[i].path)
	}
}

func (a *Adapter) invalidateSessionMetaCacheIfChanged(path string, info os.FileInfo) {
	if info == nil {
		return
	}
	a.metaMu.Lock()
	if entry, ok := a.metaCache[path]; ok {
		if entry.size != info.Size() || !entry.modTime.Equal(info.ModTime()) {
			delete(a.metaCache, path)
		}
	}
	a.metaMu.Unlock()
}

// --- Content parsing helpers ---

// parseContent extracts text from a content array (for user messages).
func parseContent(rawContent json.RawMessage) (string, []adapter.ContentBlock) {
	if len(rawContent) == 0 {
		return "", nil
	}

	// Try string first
	var strContent string
	if err := json.Unmarshal(rawContent, &strContent); err == nil {
		return strContent, []adapter.ContentBlock{{Type: "text", Text: strContent}}
	}

	var blocks []ContentBlock
	if err := json.Unmarshal(rawContent, &blocks); err != nil {
		return "", nil
	}

	var texts []string
	var contentBlocks []adapter.ContentBlock
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			texts = append(texts, b.Text)
			contentBlocks = append(contentBlocks, adapter.ContentBlock{
				Type: "text",
				Text: b.Text,
			})
		}
	}

	return strings.Join(texts, "\n"), contentBlocks
}

// parseAssistantContent extracts text, tool uses, and thinking blocks from assistant content.
func parseAssistantContent(rawContent json.RawMessage) (string, []adapter.ToolUse, []adapter.ThinkingBlock, []adapter.ContentBlock) {
	if len(rawContent) == 0 {
		return "", nil, nil, nil
	}

	var strContent string
	if err := json.Unmarshal(rawContent, &strContent); err == nil {
		return strContent, nil, nil, []adapter.ContentBlock{{Type: "text", Text: strContent}}
	}

	var blocks []ContentBlock
	if err := json.Unmarshal(rawContent, &blocks); err != nil {
		return "", nil, nil, nil
	}

	var texts []string
	var toolUses []adapter.ToolUse
	var thinkingBlocks []adapter.ThinkingBlock
	var contentBlocks []adapter.ContentBlock

	for _, b := range blocks {
		switch b.Type {
		case "text":
			texts = append(texts, b.Text)
			contentBlocks = append(contentBlocks, adapter.ContentBlock{
				Type: "text",
				Text: b.Text,
			})

		case "thinking":
			tokenCount := len(b.Thinking) / 4
			thinkingBlocks = append(thinkingBlocks, adapter.ThinkingBlock{
				Content:    b.Thinking,
				TokenCount: tokenCount,
			})
			contentBlocks = append(contentBlocks, adapter.ContentBlock{
				Type:       "thinking",
				Text:       b.Thinking,
				TokenCount: tokenCount,
			})

		case "toolCall":
			inputStr := ""
			if len(b.Arguments) > 0 {
				inputStr = string(b.Arguments)
			}
			toolUses = append(toolUses, adapter.ToolUse{
				ID:    b.ID,
				Name:  b.Name,
				Input: inputStr,
			})
			contentBlocks = append(contentBlocks, adapter.ContentBlock{
				Type:      "tool_use",
				ToolUseID: b.ID,
				ToolName:  b.Name,
				ToolInput: inputStr,
			})
		}
	}

	return strings.Join(texts, "\n"), toolUses, thinkingBlocks, contentBlocks
}

// extractToolResultContent extracts text from a tool result's content field.
func extractToolResultContent(rawContent json.RawMessage) string {
	if len(rawContent) == 0 {
		return ""
	}

	var strContent string
	if err := json.Unmarshal(rawContent, &strContent); err == nil {
		return strContent
	}

	var blocks []ContentBlock
	if err := json.Unmarshal(rawContent, &blocks); err != nil {
		return ""
	}

	var parts []string
	for _, b := range blocks {
		if b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// --- Utility functions ---

func copyMessages(msgs []adapter.Message) []adapter.Message {
	if msgs == nil {
		return nil
	}
	cp := make([]adapter.Message, len(msgs))
	for i, m := range msgs {
		cp[i] = m
		if m.ToolUses != nil {
			cp[i].ToolUses = make([]adapter.ToolUse, len(m.ToolUses))
			copy(cp[i].ToolUses, m.ToolUses)
		}
		if m.ThinkingBlocks != nil {
			cp[i].ThinkingBlocks = make([]adapter.ThinkingBlock, len(m.ThinkingBlocks))
			copy(cp[i].ThinkingBlocks, m.ThinkingBlocks)
		}
		if m.ContentBlocks != nil {
			cp[i].ContentBlocks = make([]adapter.ContentBlock, len(m.ContentBlocks))
			copy(cp[i].ContentBlocks, m.ContentBlocks)
		}
	}
	return cp
}

func copyToolUseRefs(refs map[string]toolUseRef) map[string]toolUseRef {
	if refs == nil {
		return make(map[string]toolUseRef)
	}
	cp := make(map[string]toolUseRef, len(refs))
	for k, v := range refs {
		cp[k] = v
	}
	return cp
}

// resolvedProjectPath holds a pre-resolved project path for efficient matching.
type resolvedProjectPath struct {
	abs string
}

func newResolvedProjectPath(projectRoot string) *resolvedProjectPath {
	if projectRoot == "" {
		return nil
	}
	projectAbs, err := filepath.Abs(projectRoot)
	if err != nil {
		return nil
	}
	if resolved, err := filepath.EvalSymlinks(projectAbs); err == nil {
		projectAbs = resolved
	}
	return &resolvedProjectPath{abs: filepath.Clean(projectAbs)}
}

func (r *resolvedProjectPath) matchesCWD(cwd string) bool {
	if r == nil || cwd == "" {
		return false
	}
	cwdAbs, err := filepath.Abs(cwd)
	if err != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(cwdAbs); err == nil {
		cwdAbs = resolved
	}
	cwdAbs = filepath.Clean(cwdAbs)

	rel, err := filepath.Rel(r.abs, cwdAbs)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return !strings.HasPrefix(rel, "..")
}

func cwdMatchesProject(projectRoot, cwd string) bool {
	if projectRoot == "" || cwd == "" {
		return false
	}
	projectAbs, err := filepath.Abs(projectRoot)
	if err != nil {
		return false
	}
	cwdAbs, err := filepath.Abs(cwd)
	if err != nil {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(projectAbs); err == nil {
		projectAbs = resolved
	}
	if resolved, err := filepath.EvalSymlinks(cwdAbs); err == nil {
		cwdAbs = resolved
	}
	projectAbs = filepath.Clean(projectAbs)
	cwdAbs = filepath.Clean(cwdAbs)

	rel, err := filepath.Rel(projectAbs, cwdAbs)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return !strings.HasPrefix(rel, "..")
}

func shortID(id string) string {
	if len(id) >= 8 {
		return id[:8]
	}
	return id
}

func truncateTitle(s string, maxLen int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", "")
	s = strings.TrimSpace(s)

	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}
