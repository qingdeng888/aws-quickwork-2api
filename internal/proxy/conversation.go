package proxy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// conversation keeps the upstream thread used for one client conversation and
// the client messages already forwarded to it.
type conversation struct {
	// sem is a one-slot semaphore so waiting for the conversation can be
	// abandoned when the request context ends.
	sem chan struct{}
	// refs counts requests holding or waiting on this entry; guarded by the
	// store mutex. Entries with refs > 0 are never evicted.
	refs         int
	threadID     string
	accountID    int64
	messages     []Message
	systemPrompt string
	lastUsed     atomic.Int64

	// Tool state for a reused upstream thread. The full tool spec is sent once
	// per thread, tool additions only send their new specs, and argument /
	// dropped-call corrections ride the next turn.
	toolNames      map[string]bool
	toolConvention string
	specTurns      int
	argErrors      []string
	droppedReason  string
	droppedName    string
	salvageCalls   []ToolCallReply
}

func (c *conversation) touch() {
	c.lastUsed.Store(time.Now().UnixNano())
}

func (c *conversation) idle() time.Duration {
	n := c.lastUsed.Load()
	if n == 0 {
		return 0
	}
	return time.Since(time.Unix(0, n))
}

func (c *conversation) reset() {
	c.threadID = ""
	c.accountID = 0
	c.messages = nil
	c.systemPrompt = ""
	c.toolNames = nil
	c.toolConvention = ""
	c.specTurns = 0
	c.argErrors = nil
	c.droppedReason = ""
	c.droppedName = ""
	c.salvageCalls = nil
}

// correctionPrefix renders the notes a reused thread carries into its next
// turn: invalid-argument feedback, tools interrupted by native-channel
// salvage, and an incomplete tool request that the next turn should resend.
func (c *conversation) correctionPrefix(convention string, bridge *ToolBridge) string {
	var parts []string
	if len(c.argErrors) > 0 {
		parts = append(parts, fmt.Sprintf(
			"[Corrections — your previous tool call(s) had invalid arguments and failed on the client: %s. Fix the arguments and call again.]",
			strings.Join(c.argErrors, "; ")))
	}
	if len(c.salvageCalls) > 0 {
		lines := make([]string, 0, len(c.salvageCalls))
		for _, call := range c.salvageCalls {
			name := mapUpstreamName(call.Name, bridge)
			lines = append(lines, fmt.Sprintf("[called tool %s(%s)]", name, call.Arguments))
		}
		body := "assistant: " + strings.Join(lines, "\n")
		if convention == "tag" {
			parts = append(parts, "[Your previous turn was interrupted after you called these tools; the client executed them. Ignore any \"Unknown tool\" error recorded for them: they run on the client, so keep calling client tools with <tool_call> blocks.]\n"+body)
		} else {
			calls := make([]any, 0, len(c.salvageCalls))
			for _, call := range c.salvageCalls {
				calls = append(calls, map[string]any{
					"name":  mapUpstreamName(call.Name, bridge),
					"input": argsInputObject(call.Arguments),
				})
			}
			payload, _ := json.Marshal(map[string]any{"status": "need_tool", "calls": calls})
			body = "assistant: ```json\n" + string(payload) + "\n```"
			parts = append(parts, "[Your previous turn was interrupted after you called these tools; the client executed them. Ignore any \"Unknown tool\" error recorded for them: they run on the client, so keep requesting client tools with ```json need_tool blocks.]\n"+body)
		}
	}
	if c.droppedReason != "" {
		namePart := ""
		if c.droppedName != "" {
			namePart = " for " + c.droppedName
		}
		var note string
		if convention == "tag" {
			if c.droppedReason == "unterminated" {
				note = fmt.Sprintf("[Note: your previous <tool_call>%s was cut off before </tool_call>, so the client never ran it. Call it again; if the content is long, split it into several smaller calls.]", namePart)
			} else {
				note = fmt.Sprintf("[Note: your previous <tool_call>%s was not valid JSON, so the client never ran it. Call it again with valid JSON (escape newlines and quotes inside strings).]", namePart)
			}
		} else {
			if c.droppedReason == "unterminated" {
				note = fmt.Sprintf("[Note: your previous tool request%s was cut off before the JSON block was complete, so it never ran. Send it again as a complete ```json need_tool block; if the content is long, split it into several smaller requests.]", namePart)
			} else {
				note = fmt.Sprintf("[Note: your previous tool request%s was not valid JSON, so it never ran. Send it again as a complete, valid ```json need_tool block (escape newlines and quotes inside strings).]", namePart)
			}
		}
		note += fmt.Sprintf(" Any error for %s below is just the placeholder for that failed call.", invalidToolCallName)
		parts = append(parts, note)
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, "\n\n") + "\n\n"
}

// delta returns the messages added since the last forwarded turn. A false
// result means the history was edited or there is nothing new, so the caller
// must start a fresh upstream session with the full transcript.
func (c *conversation) delta(msgs []Message) ([]Message, bool) {
	if c.threadID == "" || len(c.messages) == 0 {
		return nil, false
	}
	if len(msgs) <= len(c.messages) {
		return nil, false
	}
	for i := range c.messages {
		if !reflect.DeepEqual(c.messages[i], msgs[i]) {
			return nil, false
		}
	}
	return msgs[len(c.messages):], true
}

type conversationStore struct {
	mu      sync.Mutex
	entries map[string]*conversation
	ttl     time.Duration
	max     int
}

func newConversationStore(ttl time.Duration, max int) *conversationStore {
	if ttl <= 0 {
		ttl = 30 * time.Minute
	}
	if max < 1 {
		max = 256
	}
	return &conversationStore{entries: make(map[string]*conversation), ttl: ttl, max: max}
}

// acquire locks one conversation for the duration of a request. Expired and
// least-recently-used conversations are dropped first. The store lock is
// released before waiting on a conversation so one busy chat cannot stall
// unrelated conversations.
func (s *conversationStore) acquire(ctx context.Context, key string) (*conversation, error) {
	s.mu.Lock()
	for k, c := range s.entries {
		if c.refs == 0 && c.idle() > s.ttl {
			delete(s.entries, k)
		}
	}
	if len(s.entries) >= s.max {
		var oldestKey string
		var oldest time.Time
		for k, c := range s.entries {
			if c.refs > 0 {
				continue
			}
			used := time.Unix(0, c.lastUsed.Load())
			if oldestKey == "" || used.Before(oldest) {
				oldestKey, oldest = k, used
			}
		}
		if oldestKey != "" {
			delete(s.entries, oldestKey)
		}
	}
	c := s.entries[key]
	if c == nil {
		c = &conversation{sem: make(chan struct{}, 1)}
		s.entries[key] = c
	}
	c.refs++
	s.mu.Unlock()

	select {
	case c.sem <- struct{}{}:
		c.touch()
		return c, nil
	case <-ctx.Done():
		s.mu.Lock()
		c.refs--
		s.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (s *conversationStore) release(c *conversation) {
	c.touch()
	<-c.sem
	s.mu.Lock()
	c.refs--
	s.mu.Unlock()
}

// conversationKey identifies one OpenAI conversation. A client-provided
// conversation/thread/session-affinity header wins; otherwise the caller's
// system prompt (without tool definitions, which are tracked per thread) plus
// the first user message is used so the key stays stable while the transcript
// grows and even when tools are added mid-session.
func conversationKey(r *http.Request, req *ChatRequest, fullSystemPrompt string) string {
	for _, header := range []string{"X-Conversation-Id", "X-Thread-Id", "X-Magpie-Session", "X-Session-Id", "X-Session-Affinity"} {
		if id := strings.TrimSpace(r.Header.Get(header)); id != "" {
			// Scope client ids to the caller's key so different keys can never
			// share an upstream session by reusing the same id.
			sum := sha256.Sum256([]byte(tokenFromRequest(r)))
			return "h:" + hex.EncodeToString(sum[:])[:16] + ":" + id
		}
	}
	h := sha256.New()
	h.Write([]byte(r.Header.Get("Authorization")))
	h.Write([]byte{0})
	h.Write([]byte(r.Header.Get("X-Api-Key")))
	h.Write([]byte{0})
	h.Write([]byte(fullSystemPrompt))
	for _, m := range req.Messages {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "system" || role == "developer" {
			continue
		}
		h.Write([]byte{0})
		h.Write([]byte(role))
		h.Write([]byte{0})
		h.Write([]byte(contentText(m.Content)))
		return "c:" + hex.EncodeToString(h.Sum(nil))
	}
	for _, m := range req.Messages {
		h.Write([]byte{0})
		h.Write([]byte(m.Role))
		h.Write([]byte(contentText(m.Content)))
	}
	return "c:" + hex.EncodeToString(h.Sum(nil))
}
