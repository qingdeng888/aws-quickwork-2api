package proxy

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

// FunctionCall is the OpenAI function payload. Arguments is a JSON string on
// the wire, but some clients send an object; UnmarshalJSON accepts both.
type FunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

func (f *FunctionCall) UnmarshalJSON(data []byte) error {
	var aux struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(data, &aux); err != nil {
		return err
	}
	f.Name = aux.Name
	f.Arguments = argumentString(aux.Arguments)
	return nil
}

func (f FunctionCall) MarshalJSON() ([]byte, error) {
	args := f.Arguments
	if strings.TrimSpace(args) == "" {
		args = "{}"
	}
	return json.Marshal(struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}{Name: f.Name, Arguments: args})
}

// ToolCall is an assistant tool call in an OpenAI chat message.
type ToolCall struct {
	ID       string       `json:"id,omitempty"`
	Type     string       `json:"type,omitempty"`
	Function FunctionCall `json:"function"`
}

// Message is an OpenAI chat message. Content is decoded as any because the
// OpenAI schema allows a string, an array of typed parts, or null.
type Message struct {
	Role         string        `json:"role"`
	Content      any           `json:"content"`
	Name         string        `json:"name,omitempty"`
	ToolCalls    []ToolCall    `json:"tool_calls,omitempty"`
	ToolCallID   string        `json:"tool_call_id,omitempty"`
	FunctionCall *FunctionCall `json:"function_call,omitempty"`
}

// ToolFunction is a function definition in the OpenAI tools array. The proxy
// forwards it verbatim and never executes it.
type ToolFunction struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters,omitempty"`
	InputSchema any    `json:"input_schema,omitempty"`
	Strict      bool   `json:"strict,omitempty"`
}

type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// UnmarshalJSON accepts both OpenAI's {type:"function", function:{...}} shape
// and the bare {name, description, input_schema} shape some Anthropic-style
// shims send in the tools array.
func (t *Tool) UnmarshalJSON(data []byte) error {
	var raw struct {
		Type        string          `json:"type"`
		Function    json.RawMessage `json:"function"`
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
		InputSchema json.RawMessage `json:"input_schema"`
		Strict      bool            `json:"strict"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	t.Type = raw.Type
	if len(raw.Function) > 0 && string(raw.Function) != "null" {
		return json.Unmarshal(raw.Function, &t.Function)
	}
	if strings.TrimSpace(raw.Name) == "" {
		// A malformed tool entry is ignored (collectToolDefinitions skips
		// unnamed entries) instead of rejecting the whole request.
		return nil
	}
	t.Function.Name = raw.Name
	t.Function.Description = raw.Description
	t.Function.Strict = raw.Strict
	if len(raw.Parameters) > 0 && string(raw.Parameters) != "null" {
		_ = json.Unmarshal(raw.Parameters, &t.Function.Parameters)
	}
	if len(raw.InputSchema) > 0 && string(raw.InputSchema) != "null" {
		_ = json.Unmarshal(raw.InputSchema, &t.Function.InputSchema)
	}
	return nil
}

// StreamOptions is the OpenAI stream_options object.
type StreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type ChatRequest struct {
	Model             string         `json:"model"`
	Messages          []Message      `json:"messages"`
	Stream            bool           `json:"stream"`
	N                 int            `json:"n"`
	Tools             []Tool         `json:"tools,omitempty"`
	ToolChoice        any            `json:"tool_choice,omitempty"`
	ParallelToolCalls *bool          `json:"parallel_tool_calls,omitempty"`
	Functions         []ToolFunction `json:"functions,omitempty"`
	StreamOptions     *StreamOptions `json:"stream_options,omitempty"`
	ReasoningEffort   string         `json:"reasoning_effort,omitempty"`
	ThinkingEffort    string         `json:"thinking_effort,omitempty"`
}

// uuid returns a random RFC 4122 v4 UUID.
func uuid() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]),
		hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]),
		hex.EncodeToString(b[10:16]))
}

// argumentString normalizes an OpenAI function argument value to the JSON
// string expected on the wire. Strings are passed through; objects and arrays
// are compacted; missing/null values become "{}".
func argumentString(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "{}"
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if strings.TrimSpace(s) == "" {
			return "{}"
		}
		return s
	}
	var v any
	if err := json.Unmarshal(raw, &v); err == nil {
		if v == nil {
			return "{}"
		}
		if b, err := json.Marshal(v); err == nil {
			return string(b)
		}
	}
	return strings.TrimSpace(string(raw))
}

func imagePartURL(p map[string]any) string {
	switch v := p["image_url"].(type) {
	case string:
		return v
	case map[string]any:
		if s, ok := v["url"].(string); ok {
			return s
		}
	}
	return ""
}

// contentText flattens an OpenAI content field into text. It preserves plain
// strings verbatim. Non-text parts become short markers so a text-only upstream
// agent still knows they were present.
func contentText(v any) string {
	switch c := v.(type) {
	case string:
		return c
	case []any:
		var b strings.Builder
		for _, part := range c {
			switch p := part.(type) {
			case string:
				b.WriteString(p)
			case map[string]any:
				typ, _ := p["type"].(string)
				switch typ {
				case "text", "input_text", "output_text":
					if t, ok := p["text"].(string); ok {
						b.WriteString(t)
					}
				case "image_url":
					u := imagePartURL(p)
					if strings.HasPrefix(u, "data:") {
						b.WriteString("[image]")
					} else if u != "" {
						b.WriteString("[image: " + u + "]")
					} else {
						b.WriteString("[image]")
					}
				case "input_audio":
					b.WriteString("[audio]")
				case "file":
					b.WriteString("[file]")
				default:
					if t, ok := p["text"].(string); ok {
						b.WriteString(t)
					} else if body, err := json.Marshal(p); err == nil {
						b.Write(body)
					}
				}
			default:
				if body, err := json.Marshal(p); err == nil {
					b.Write(body)
				}
			}
		}
		return b.String()
	case nil:
		return ""
	default:
		body, err := json.Marshal(c)
		if err != nil {
			return ""
		}
		return string(body)
	}
}

func roleLabel(role string) string {
	role = strings.TrimSpace(role)
	if role == "" {
		return "User"
	}
	r, size := utf8.DecodeRuneInString(role)
	return strings.ToUpper(string(r)) + strings.ToLower(role[size:])
}

// formatPrompt converts an OpenAI transcript into the single text field that
// QuickWork's user_message frame accepts. System/developer messages are sent
// separately via system_prompt, so they are not duplicated here. Plain user
// prompts pass through unchanged. Tool calls and tool results are rendered
// explicitly so the upstream agent can follow a client-side tool loop.
func formatPrompt(msgs []Message) (string, error) {
	if len(msgs) == 0 {
		return "", fmt.Errorf("messages must not be empty")
	}

	toolNames := make(map[string]string)
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			if tc.ID != "" && tc.Function.Name != "" {
				toolNames[tc.ID] = tc.Function.Name
			}
		}
	}

	singleUser := false
	singleUserText := ""
	nonSystemCount := 0
	blocks := make([]string, 0, len(msgs))
	for _, m := range msgs {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role == "" {
			role = "user"
		}
		if role == "system" || role == "developer" {
			continue
		}
		nonSystemCount++
		if role == "user" {
			singleUser = true
			singleUserText = contentText(m.Content)
		} else {
			singleUser = false
		}
		content := contentText(m.Content)
		hasContent := strings.TrimSpace(content) != ""

		switch role {
		case "assistant":
			if hasContent {
				blocks = append(blocks, "Assistant: "+content)
			}
			for _, tc := range m.ToolCalls {
				id := strings.TrimSpace(tc.ID)
				if id == "" {
					id = "unknown"
				}
				name := strings.TrimSpace(tc.Function.Name)
				if name == "" {
					name = "unknown"
				}
				args := strings.TrimSpace(tc.Function.Arguments)
				if args == "" {
					args = "{}"
				}
				blocks = append(blocks, fmt.Sprintf("Assistant tool call (id=%s, name=%s): %s", id, name, args))
			}
			if m.FunctionCall != nil {
				name := strings.TrimSpace(m.FunctionCall.Name)
				if name == "" {
					name = "unknown"
				}
				args := strings.TrimSpace(m.FunctionCall.Arguments)
				if args == "" {
					args = "{}"
				}
				blocks = append(blocks, fmt.Sprintf("Assistant function call (name=%s): %s", name, args))
			}
			if !hasContent && len(m.ToolCalls) == 0 && m.FunctionCall == nil {
				continue
			}
		case "tool":
			id := strings.TrimSpace(m.ToolCallID)
			name := strings.TrimSpace(m.Name)
			if name == "" && id != "" {
				name = toolNames[id]
			}
			label := "Tool result"
			var meta []string
			if id != "" {
				meta = append(meta, "call_id="+id)
			}
			if name != "" {
				meta = append(meta, "name="+name)
			}
			if len(meta) > 0 {
				label += " (" + strings.Join(meta, ", ") + ")"
			}
			if !hasContent {
				content = "(empty)"
			}
			blocks = append(blocks, label+": "+content)
		case "function":
			label := "Function result"
			if name := strings.TrimSpace(m.Name); name != "" {
				label += " (name=" + name + ")"
			}
			if !hasContent {
				content = "(empty)"
			}
			blocks = append(blocks, label+": "+content)
		case "user":
			if hasContent {
				blocks = append(blocks, "User: "+content)
			}
		default:
			if hasContent {
				blocks = append(blocks, roleLabel(role)+": "+content)
			}
		}
	}

	if len(blocks) == 0 {
		return "", fmt.Errorf("messages contain no text or tool calls")
	}
	if nonSystemCount == 1 && singleUser {
		if strings.TrimSpace(singleUserText) == "" {
			return "", fmt.Errorf("user message contains no text")
		}
		return singleUserText, nil
	}
	return strings.Join(blocks, "\n\n"), nil
}

// ---------------------------------------------------------------------------
// Reference-style transcript rendering (matches magpie-aws-quick's
// translate.mjs/tools.mjs conventions)
// ---------------------------------------------------------------------------

const (
	plainTextNote       = `Reply formatting: don't emit AWS Quick UI tags (such as <decision>, <option> or a sources block) — this client shows them as raw text; when the user needs to choose, ask with a short numbered list. This only affects how replies are formatted, not code or file contents.`
	toolsStillApplyNote = `When the user asks you to make or change something (a page, script, file or project), do it on the user's machine with the client tools — write the file rather than pasting its contents into the reply.`
	userInstructionsCap = 12 * 1024
	honestToolResultCap = 12000
	honestProceedNote   = "\n\nPlease proceed (return a ```json block if you need another helper command, or reply directly in normal Markdown if you are ready to answer)."
)

var (
	systemReminderRE   = regexp.MustCompile(`(?s)<system-reminder>(.*?)</system-reminder>`)
	taskNotificationRE = regexp.MustCompile(`(?s)<task-notification>(.*?)</task-notification>`)
	userInstructionsRE = regexp.MustCompile(`(?is)<user_instructions>(.*?)</user_instructions>`)
	claudeMdHeadingRE  = regexp.MustCompile(`(?i)Contents of [^\n]*(?:CLAUDE|AGENTS)\.md[^\n]*:`)
	claudeMdStopRE     = regexp.MustCompile(`^(?:Contents of [^\n]*\.md[^\n]*:|#\s+[A-Za-z0-9_-]+)`)
)

func canonMessageRole(role string) string {
	switch strings.ToLower(strings.TrimSpace(role)) {
	case "assistant", "ai", "bot", "model", "assistant_message":
		return "assistant"
	case "user", "human", "input":
		return "user"
	case "tool", "tool_result", "observation", "tool_output":
		return "tool"
	case "function":
		return "function"
	default:
		return strings.ToLower(strings.TrimSpace(role))
	}
}

func mapUpstreamName(name string, bridge *ToolBridge) string {
	if bridge == nil {
		return name
	}
	name = strings.TrimSpace(name)
	if alias, ok := bridge.ToUpstream[name]; ok {
		return alias
	}
	return name
}

// formatPromptForBridge converts an OpenAI transcript into Quick's text
// channel using the active client-tool convention. Honest-JSON mode rewrites
// tool calls/results into the same need_tool format the model is told to use;
// tag mode renders [tool_result …] blocks and [called tool …] lines.
func formatPromptForBridge(req *ChatRequest, bridge *ToolBridge, msgs []Message) (string, error) {
	if len(msgs) == 0 {
		return "", fmt.Errorf("messages must not be empty")
	}
	fullConvo := msgs
	if req != nil && len(req.Messages) > 0 {
		fullConvo = req.Messages
	}
	var out string
	if bridge != nil && bridge.Active && bridge.Convention == "json" {
		out = renderHonestJSONTranscript(msgs, bridge, fullConvo)
	} else {
		out = renderTagTranscript(msgs, bridge, fullConvo)
	}
	if !hasVisibleText(out) {
		return "", fmt.Errorf("messages contain no text or tool calls")
	}
	return out, nil
}

func argsInputObject(raw string) any {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return map[string]any{}
	}
	if v, ok := parseJSONLenient(raw); ok {
		if m, ok := v.(map[string]any); ok {
			return m
		}
		if _, ok := v.([]any); ok {
			return v
		}
	}
	return map[string]any{"raw": raw}
}

func honestCallsFromMessage(m Message, bridge *ToolBridge) []any {
	calls := make([]any, 0, len(m.ToolCalls)+1)
	for _, tc := range m.ToolCalls {
		name := strings.TrimSpace(tc.Function.Name)
		if name == "" {
			name = "tool"
		}
		calls = append(calls, map[string]any{
			"name":  mapUpstreamName(name, bridge),
			"input": argsInputObject(tc.Function.Arguments),
		})
	}
	if m.FunctionCall != nil {
		name := strings.TrimSpace(m.FunctionCall.Name)
		if name == "" {
			name = "tool"
		}
		calls = append(calls, map[string]any{
			"name":  mapUpstreamName(name, bridge),
			"input": argsInputObject(m.FunctionCall.Arguments),
		})
	}
	return calls
}

func renderHonestJSONTranscript(msgs []Message, bridge *ToolBridge, fullConvo ...[]Message) string {
	lookup := msgs
	if len(fullConvo) > 0 {
		lookup = fullConvo[0]
	}
	toolNames := make(map[string]string)
	for _, m := range lookup {
		for _, tc := range m.ToolCalls {
			if tc.ID != "" && tc.Function.Name != "" {
				toolNames[tc.ID] = tc.Function.Name
			}
		}
	}
	type block struct{ role, body string }
	var blocks []block
	var pending []string
	flush := func() {
		if len(pending) == 0 {
			return
		}
		blocks = append(blocks, block{"user", strings.Join(pending, "\n\n") + honestProceedNote})
		pending = nil
	}
	for _, m := range msgs {
		role := canonMessageRole(m.Role)
		if role == "system" || role == "developer" {
			continue
		}
		if role == "tool" || role == "function" {
			id := strings.TrimSpace(m.ToolCallID)
			name := strings.TrimSpace(m.Name)
			if name == "" && id != "" {
				name = toolNames[id]
			}
			if name == "" {
				name = "tool"
			}
			name = mapUpstreamName(name, bridge)
			body := contentText(m.Content)
			body = capRunes(body, honestToolResultCap)
			pending = append(pending, fmt.Sprintf("Local CLI output for %s:\n```\n%s\n```", name, body))
			continue
		}
		flush()
		if role == "assistant" {
			if calls := honestCallsFromMessage(m, bridge); len(calls) > 0 {
				payload, _ := json.Marshal(map[string]any{"status": "need_tool", "calls": calls})
				blocks = append(blocks, block{"assistant", "```json\n" + string(payload) + "\n```"})
				continue
			}
			blocks = append(blocks, block{"assistant", contentText(m.Content)})
			continue
		}
		content := stripSystemReminders(contentText(m.Content))
		if content == "" {
			content = "(empty)"
		}
		blocks = append(blocks, block{role, content})
	}
	flush()
	if len(blocks) == 0 {
		return ""
	}
	out := make([]string, 0, len(blocks))
	for i, b := range blocks {
		if i == len(blocks)-1 {
			out = append(out, b.body)
			continue
		}
		out = append(out, b.role+": "+b.body)
	}
	return strings.Join(out, "\n\n")
}

func renderToolCallsReference(m Message, bridge *ToolBridge) string {
	var lines []string
	for _, tc := range m.ToolCalls {
		name := strings.TrimSpace(tc.Function.Name)
		if name == "" {
			name = "tool"
		}
		name = mapUpstreamName(name, bridge)
		args := strings.TrimSpace(tc.Function.Arguments)
		if args == "" {
			args = "{}"
		}
		lines = append(lines, fmt.Sprintf("[called tool %s(%s)]", name, args))
	}
	if m.FunctionCall != nil {
		name := strings.TrimSpace(m.FunctionCall.Name)
		if name == "" {
			name = "tool"
		}
		name = mapUpstreamName(name, bridge)
		args := strings.TrimSpace(m.FunctionCall.Arguments)
		if args == "" {
			args = "{}"
		}
		lines = append(lines, fmt.Sprintf("[called tool %s(%s)]", name, args))
	}
	return strings.Join(lines, "\n")
}

func renderTagTranscript(msgs []Message, bridge *ToolBridge, fullConvo ...[]Message) string {
	lookup := msgs
	if len(fullConvo) > 0 {
		lookup = fullConvo[0]
	}
	toolNames := make(map[string]string)
	for _, m := range lookup {
		for _, tc := range m.ToolCalls {
			if tc.ID != "" && tc.Function.Name != "" {
				toolNames[tc.ID] = tc.Function.Name
			}
		}
	}
	type block struct {
		role string
		body string
		head string
		tool bool
	}
	var blocks []block
	for _, m := range msgs {
		role := canonMessageRole(m.Role)
		if role == "system" || role == "developer" {
			continue
		}
		if role == "tool" || role == "function" {
			id := strings.TrimSpace(m.ToolCallID)
			name := strings.TrimSpace(m.Name)
			if name == "" && id != "" {
				name = toolNames[id]
			}
			if name == "" {
				name = "tool"
			}
			name = mapUpstreamName(name, bridge)
			body := shrinkToolResult(contentText(m.Content), 16*1024)
			headParts := []string{"[tool_result", name}
			if id != "" {
				headParts = append(headParts, id)
			}
			blocks = append(blocks, block{
				role: "tool",
				body: body,
				head: strings.Join(headParts, " ") + "]",
				tool: true,
			})
			continue
		}
		if role == "assistant" {
			body := squeezeReminders(contentText(m.Content))
			if calls := renderToolCallsReference(m, bridge); calls != "" {
				if body != "" {
					body += "\n"
				}
				body += calls
			}
			if body == "" {
				continue
			}
			blocks = append(blocks, block{role: "assistant", body: body})
			continue
		}
		body := squeezeReminders(contentText(m.Content))
		if role == "user" {
			if body == "" {
				continue
			}
			blocks = append(blocks, block{role: "user", body: body})
			continue
		}
		if body == "" {
			continue
		}
		blocks = append(blocks, block{role: role, body: body})
	}
	if len(blocks) == 0 {
		return ""
	}
	out := make([]string, 0, len(blocks))
	for i, b := range blocks {
		if b.tool {
			out = append(out, b.head+"\n"+b.body)
			continue
		}
		if i == len(blocks)-1 {
			out = append(out, b.body)
			continue
		}
		out = append(out, b.role+": "+b.body)
	}
	return strings.Join(out, "\n\n")
}

func renderTaskNotifications(block string) string {
	var rendered []string
	for _, m := range taskNotificationRE.FindAllStringSubmatch(block, -1) {
		inner := m[1]
		field := func(tag string) string {
			re := regexp.MustCompile(`(?is)<` + tag + `>(.*?)</` + tag + `>`)
			m := re.FindStringSubmatch(inner)
			if len(m) > 1 {
				return strings.TrimSpace(m[1])
			}
			return ""
		}
		id := field("task-id")
		status := field("status")
		summary := field("summary")
		result := field("result")
		var body string
		switch {
		case summary != "" && result != "":
			body = summary + "\n\n" + result
		case summary != "":
			body = summary
		case result != "":
			body = result
		default:
			body = strings.TrimSpace(htmlTagRE.ReplaceAllString(inner, ""))
		}
		body = capRunes(body, 12000)
		label := "Local CLI output for background task"
		if id != "" {
			label += " " + id
		}
		if status != "" {
			label += " (" + status + ")"
		}
		rendered = append(rendered, label+":\n```\n"+body+"\n```")
	}
	return strings.Join(rendered, "\n\n")
}

var htmlTagRE = regexp.MustCompile(`<[^>]*>`)

func stripSystemReminders(s string) string {
	out := systemReminderRE.ReplaceAllStringFunc(s, renderTaskNotifications)
	out = regexp.MustCompile(`\n{3,}`).ReplaceAllString(out, "\n\n")
	return strings.TrimSpace(out)
}

// squeezeReminders caps each oversized <system-reminder> in tag-mode history
// (Claude Code re-injects whole files there) so stale skill/agent rosters do
// not crowd out real turns.
func squeezeReminders(text string) string {
	if !strings.Contains(text, "<system-reminder>") {
		return text
	}
	return systemReminderRE.ReplaceAllStringFunc(text, func(all string) string {
		m := systemReminderRE.FindStringSubmatch(all)
		if len(m) < 2 || len(m[1]) <= 2048 {
			return all
		}
		return "<system-reminder>" + shrinkToolResult(m[1], 2048) + "</system-reminder>"
	})
}

// extractReminderInstructions pulls CLAUDE.md/AGENTS.md/<user_instructions>
// blocks out of <system-reminder> wrappers in conversation messages so the
// JSON-mode rewrite can strip the wrappers without losing the instructions.
func extractReminderInstructions(msgs []Message) string {
	seen := make(map[string]bool)
	var parts []string
	add := func(text string) {
		cleaned := strings.TrimSpace(text)
		if cleaned == "" || seen[cleaned] {
			return
		}
		seen[cleaned] = true
		parts = append(parts, cleaned)
	}
	extractBlock := func(block string) {
		for _, m := range userInstructionsRE.FindAllStringSubmatch(block, -1) {
			add(m[1])
		}
		lines := strings.Split(block, "\n")
		for i := 0; i < len(lines); i++ {
			if !claudeMdHeadingRE.MatchString(lines[i]) {
				continue
			}
			var body []string
			for j := i + 1; j < len(lines); j++ {
				if claudeMdStopRE.MatchString(lines[j]) {
					break
				}
				body = append(body, lines[j])
			}
			add(strings.Join(body, "\n"))
		}
	}
	for _, m := range msgs {
		role := canonMessageRole(m.Role)
		if role == "system" || role == "developer" {
			continue
		}
		text := contentText(m.Content)
		for _, block := range systemReminderRE.FindAllStringSubmatch(text, -1) {
			extractBlock(block[1])
		}
	}
	joined := strings.Join(parts, "\n\n")
	joined = strings.ReplaceAll(joined, "</?system-reminder>", "")
	joined = stripOverrideBanner(joined)
	if joined == "" {
		return ""
	}
	return capUTF8Bytes(joined, userInstructionsCap)
}

var overrideBannerRE = regexp.MustCompile(`(?im)^IMPORTANT:\s*These instructions OVERRIDE[^\n]*$`)

func stripOverrideBanner(s string) string {
	return strings.TrimSpace(overrideBannerRE.ReplaceAllString(s, ""))
}

func joinNonEmpty(parts ...string) string {
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.TrimSpace(part) != "" {
			out = append(out, part)
		}
	}
	return strings.Join(out, "\n\n")
}

func capUTF8Bytes(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		n := utf8.RuneLen(r)
		if n < 0 {
			n = 1
		}
		if b.Len()+n > max {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}

func capRunes(s string, max int) string {
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

func tailUTF8Bytes(s string, max int) string {
	if max <= 0 {
		return ""
	}
	if len(s) <= max {
		return s
	}
	start := len(s) - max
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func shrinkToolResult(body string, max int) string {
	total := len(body)
	if total <= max {
		return body
	}
	mark := fmt.Sprintf("\n…[%d-byte result, middle omitted to fit Quick's frame — re-run the tool with a narrower range if you need it]…\n", total)
	room := max - len(mark)
	if room < 256 {
		return fmt.Sprintf("[%d-byte result omitted to fit Quick's frame — re-run the tool if you need it]", total)
	}
	head := capUTF8Bytes(body, room*2/3)
	tail := tailUTF8Bytes(body, room-len(head))
	return head + mark + tail
}

// buildCallingNotes mirrors magpie-aws-quick's custom_prompt framing: tells
// the model this is an app-driven direct session without a connected device,
// keeps client-tool guidance salient, and asks for plain Markdown instead of
// Quick UI markup. JSON mode already carries these points in its prompt.
func buildCallingNotes(bridge *ToolBridge) string {
	hasTools := bridge != nil && bridge.Active
	jsonMode := hasTools && bridge.Convention == "json"
	var parts []string
	switch {
	case hasTools && !jsonMode:
		parts = append(parts, "Calling context: this chat is driven by an external application. The client tools listed in the message are executed by that application on the user's machine; this session has no connected device, so built-in device tools (local files, apps) cannot run here. For questions about the user's project, files or code, call the client tools to read current contents — earlier tool results may be partial, and a fresh read beats guessing.")
	case hasTools && jsonMode:
		parts = append(parts, "Calling context: this chat is driven by an external application and has no connected device. Built-in tools that need the user's device (local files, apps) cannot run in this session — use the client tools listed in the message instead of declining or saying you have no access.")
	default:
		parts = append(parts, "Calling context: this chat is driven by an external application and has no connected device. Built-in tools that need the user's device (local files, apps) cannot run in this session — say so plainly rather than attempting them.")
	}
	if hasTools && !jsonMode {
		parts = append(parts, toolsStillApplyNote)
		if note := clientWebSearchNote(bridge); note != "" {
			parts = append(parts, note)
		}
	}
	parts = append(parts, plainTextNote)
	return strings.Join(parts, " ")
}

var (
	workingDirRE = regexp.MustCompile(`(?im)^(?:Primary working directory|Working directory):\s*([^\n]+)`)
	platformRE   = regexp.MustCompile(`(?im)^Platform:\s*([^\n]+)`)
)

// extractContextHints pulls the working directory and platform out of the
// caller's system text so the honest-JSON prompt can give the model context.
func extractContextHints(systemText string) string {
	var hints []string
	if m := workingDirRE.FindStringSubmatch(systemText); len(m) > 1 {
		hints = append(hints, "Working directory: "+strings.ReplaceAll(strings.TrimSpace(m[1]), "\\", "/"))
	}
	if m := platformRE.FindStringSubmatch(systemText); len(m) > 1 {
		hints = append(hints, "Platform: "+strings.TrimSpace(m[1]))
	}
	if len(hints) == 0 {
		return ""
	}
	return "Context:\n" + strings.Join(hints, "\n")
}

func clientWebSearchNote(bridge *ToolBridge) string {
	if bridge == nil {
		return ""
	}
	type aliasPair struct{ orig, alias string }
	var aliases []aliasPair
	for alias, orig := range bridge.ToOriginal {
		if collidingWebSearchRE.MatchString(orig) {
			aliases = append(aliases, aliasPair{orig, alias})
		}
	}
	if len(aliases) == 0 {
		return ""
	}
	// Deterministic order for logs/tests.
	sort.Slice(aliases, func(i, j int) bool { return aliases[i].alias < aliases[j].alias })
	parts := []string{"Web search note: Quick's built-in web search is turned off by this adapter (not by the user) only so server-side search won't bypass client tools."}
	if len(aliases) == 1 {
		a := aliases[0]
		parts = append(parts, fmt.Sprintf("The client tool `%s` is enabled and exposed in the client tool list as `%s` (references to `%s` in the application instructions mean `%s`) — when web search is needed, call `%s` via <tool_call>.", a.orig, a.alias, a.orig, a.alias, a.alias))
	} else {
		list := make([]string, 0, len(aliases))
		for _, a := range aliases {
			list = append(list, fmt.Sprintf("`%s` (exposed as `%s`)", a.orig, a.alias))
		}
		parts = append(parts, "The client tools "+strings.Join(list, ", ")+" are enabled under these aliases — when web search is needed, call the exposed alias via <tool_call>.")
	}
	return strings.Join(parts, " ")
}

// upstreamPromptOverride frames the turn as an API relay. It is deliberately
// non-adversarial: a notice that tells the model to discard or distrust other
// system content reads as an injection attempt and makes the model refuse the
// caller's instructions along with it.
const upstreamPromptOverride = `Session context: this conversation is served through an OpenAI-compatible API relay. The API caller's system/developer instructions, together with any tool-calling instructions included with this message, define the task and the tools for this session. Apply them directly. When client tools are listed, invoke them only in the format described there; the caller executes each call and returns the result. Do not substitute a different available tool for one of the caller's tools.`

// systemPrompt returns the client-provided system/developer instructions in
// order, then any extra caller-provided blocks, followed by the relay notice.
func systemPrompt(msgs []Message, extra ...string) string {
	var parts []string
	for _, m := range msgs {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role != "system" && role != "developer" {
			continue
		}
		text := contentText(m.Content)
		if strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}
	for _, text := range extra {
		if strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}
	parts = append(parts, upstreamPromptOverride)
	return strings.Join(parts, "\n\n")
}

// hasCallerInstructions reports whether the request carries system/developer
// text worth relaying at the head of the user turn.
func hasCallerInstructions(msgs []Message) bool {
	for _, m := range msgs {
		role := strings.ToLower(strings.TrimSpace(m.Role))
		if role != "system" && role != "developer" {
			continue
		}
		if strings.TrimSpace(contentText(m.Content)) != "" {
			return true
		}
	}
	return false
}

// relayPrompt places the caller's instructions and tool interface at the head
// of the user turn. QuickWork ignores a per-turn system prompt and treats a
// custom_prompt as low-trust saved preferences; the user turn is the only
// channel the model reliably treats as the API caller's task.
func relayPrompt(instructions, transcript string) string {
	if strings.TrimSpace(instructions) == "" {
		return transcript
	}
	var b strings.Builder
	b.WriteString("[System instructions from the API caller]\n")
	b.WriteString(instructions)
	b.WriteString("\n[End system instructions]\n\n[User message]\n")
	b.WriteString(transcript)
	return b.String()
}

// lastUserText returns the most recent non-empty user prompt, used for the
// upstream session title.
func lastUserText(msgs []Message) string {
	for i := len(msgs) - 1; i >= 0; i-- {
		if !strings.EqualFold(strings.TrimSpace(msgs[i].Role), "user") {
			continue
		}
		if text := strings.TrimSpace(contentText(msgs[i].Content)); text != "" {
			return text
		}
	}
	return ""
}
