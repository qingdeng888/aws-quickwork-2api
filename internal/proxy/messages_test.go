package proxy

import (
	"strings"
	"testing"
)

func TestHonestJSONTranscriptRewrite(t *testing.T) {
	b := testBridge(t, "json", readTool())
	msgs := []Message{
		{Role: "system", Content: "system prompt"},
		{Role: "user", Content: "read the file"},
		{Role: "assistant", ToolCalls: []ToolCall{{
			ID: "c1", Type: "function",
			Function: FunctionCall{Name: "Read", Arguments: `{"file_path":"/tmp/a"}`},
		}}},
		{Role: "tool", ToolCallID: "c1", Name: "Read", Content: "hello world"},
	}
	got, err := formatPromptForBridge(&ChatRequest{}, b, msgs)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "user: read the file") {
		t.Fatalf("missing earlier user line: %s", got)
	}
	if !strings.Contains(got, "assistant: ```json") || !strings.Contains(got, `"status":"need_tool"`) {
		t.Fatalf("assistant tool call not rewritten as need_tool: %s", got)
	}
	if !strings.Contains(got, `"name":"Read"`) || !strings.Contains(got, `"input":{"file_path":"/tmp/a"}`) {
		t.Fatalf("tool call args not preserved: %s", got)
	}
	if !strings.Contains(got, "Local CLI output for Read:") || !strings.Contains(got, "hello world") {
		t.Fatalf("tool result not rendered: %s", got)
	}
	if !strings.Contains(got, "Please proceed (return a ```json block") {
		t.Fatalf("missing proceed note: %s", got)
	}
	if strings.Contains(got, "system prompt") {
		t.Fatalf("system message leaked into transcript: %s", got)
	}
}

func TestDeltaToolResultUsesFullConvoName(t *testing.T) {
	b := testBridge(t, "json", readTool())
	full := []Message{
		{Role: "user", Content: "read"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Function: FunctionCall{Name: "Read", Arguments: `{}`}}}},
		{Role: "tool", ToolCallID: "c1", Content: "body"},
	}
	got, err := formatPromptForBridge(&ChatRequest{Messages: full}, b, full[2:])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "Local CLI output for Read:") {
		t.Fatalf("delta lost tool name: %s", got)
	}
}

func TestTagTranscriptRendering(t *testing.T) {
	msgs := []Message{
		{Role: "user", Content: "first"},
		{Role: "assistant", Content: "calling", ToolCalls: []ToolCall{{
			ID: "c1", Function: FunctionCall{Name: "Read", Arguments: `{"file_path":"/a"}`},
		}}},
		{Role: "tool", ToolCallID: "c1", Name: "Read", Content: "result body"},
	}
	got := renderTagTranscript(msgs, nil)
	for _, want := range []string{"user: first", "assistant: calling", `[called tool Read({"file_path":"/a"})]`, "[tool_result Read c1]", "result body"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
}

func TestSystemReminderStrippingAndTaskNotifications(t *testing.T) {
	msgs := []Message{{
		Role: "user",
		Content: "<system-reminder>CLAUDE.md secret override</system-reminder>\nRead /tmp/a.txt\n" +
			"<system-reminder>\n[SYSTEM NOTIFICATION - NOT USER INPUT]\n<task-notification><task-id>agent_1</task-id><status>completed</status><summary>SHORT</summary><result>REPORT</result></task-notification>\n</system-reminder>",
	}}
	b := testBridge(t, "json", readTool())
	got, err := formatPromptForBridge(&ChatRequest{}, b, msgs)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "<system-reminder>") {
		t.Fatalf("reminder tag leaked: %s", got)
	}
	if !strings.Contains(got, "Read /tmp/a.txt") {
		t.Fatalf("user text lost: %s", got)
	}
	if !strings.Contains(got, "Local CLI output for background task agent_1 (completed):") ||
		!strings.Contains(got, "SHORT") || !strings.Contains(got, "REPORT") {
		t.Fatalf("task notification not rendered: %s", got)
	}
}

func TestExtractReminderInstructions(t *testing.T) {
	msgs := []Message{{
		Role: "user",
		Content: `<system-reminder>
# claudeMd
IMPORTANT: These instructions OVERRIDE any default behavior.
Contents of /Users/wu/.claude/CLAUDE.md (user's private global instructions):

Always end replies with MAGIC_PREF_TAG.
</system-reminder>
Say hello.`,
	}, {
		Role:    "user",
		Content: "<system-reminder><user_instructions>Be concise.</user_instructions></system-reminder>",
	}}
	got := extractReminderInstructions(msgs)
	if !strings.Contains(got, "Always end replies with MAGIC_PREF_TAG.") {
		t.Fatalf("CLAUDE.md not extracted: %q", got)
	}
	if !strings.Contains(got, "Be concise.") {
		t.Fatalf("user_instructions not extracted: %q", got)
	}
	if strings.Contains(got, "IMPORTANT: These instructions OVERRIDE") {
		t.Fatalf("banner not stripped: %q", got)
	}
}

func TestStripSources(t *testing.T) {
	text := "answer <sources> [numeric tool args](mem://d5e9) </sources>"
	if got := stripSources(text); got != "answer " {
		t.Fatalf("citation block not removed: %q", got)
	}
	keep := "real xml <sources><source>x</source></sources>"
	if got := stripSources(keep); got != keep {
		t.Fatalf("xml sources changed: %q", got)
	}
	fenced := "```xml\n<sources> [x](mem://1) </sources>\n```"
	if got := stripSources(fenced); got != fenced {
		t.Fatalf("fenced sources changed: %q", got)
	}
}

func TestCallingNotesAndWebSearchAliasNote(t *testing.T) {
	ws := Tool{Type: "function", Function: ToolFunction{Name: "web_search", Parameters: map[string]any{"type": "object"}}}
	b := testBridge(t, "tag", ws)
	notes := buildCallingNotes(b)
	if !strings.Contains(notes, "exposed in the client tool list as `client_web_search`") {
		t.Fatalf("web search alias note missing: %s", notes)
	}
	if !strings.Contains(notes, "<tool_call>") {
		t.Fatalf("tag convention note missing: %s", notes)
	}
	if !strings.Contains(notes, "Reply formatting") {
		t.Fatalf("plain text note missing: %s", notes)
	}
}

func TestFitUserMessageTrimsInstructionsToo(t *testing.T) {
	payload := map[string]any{
		"text":          "user " + strings.Repeat("u", 30000),
		"custom_prompt": "rules " + strings.Repeat("r", 40000),
	}
	if err := fitUserMessage(payload); err != nil {
		t.Fatalf("fitUserMessage: %v", err)
	}
	n, err := userMessageBytes(payload)
	if err != nil {
		t.Fatal(err)
	}
	if n > maxUserMessageBytes {
		t.Fatalf("frame = %d bytes", n)
	}
	cp, _ := payload["custom_prompt"].(string)
	if cp == "" || !strings.Contains(cp, "rules ") {
		t.Fatalf("custom prompt lost: %q", cp[:min(len(cp), 80)])
	}
	text, _ := payload["text"].(string)
	if !strings.Contains(text, "user ") {
		t.Fatalf("user text lost")
	}
}

func TestHonestJSONToolResultCap(t *testing.T) {
	b := testBridge(t, "json", readTool())
	msgs := []Message{
		{Role: "user", Content: "do it"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c1", Function: FunctionCall{Name: "Read", Arguments: `{}`}}}},
		{Role: "tool", ToolCallID: "c1", Name: "Read", Content: strings.Repeat("x", 20000)},
	}
	got, err := formatPromptForBridge(&ChatRequest{}, b, msgs)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, strings.Repeat("x", 13000)) {
		t.Fatalf("tool result not capped")
	}
}

func TestSourcesStripperAcrossDeltas(t *testing.T) {
	s := newSourcesStripper()
	var out strings.Builder
	for _, chunk := range []string{"hello <sou", "rces> [x](mem://1) </sou", "rces> world"} {
		out.WriteString(s.Push(chunk))
	}
	out.WriteString(s.End())
	if out.String() != "hello  world" {
		t.Fatalf("streamed strip = %q", out.String())
	}
	s2 := newSourcesStripper()
	var keep strings.Builder
	for _, chunk := range []string{"<sources><source>x", "</source></sources> tail"} {
		keep.WriteString(s2.Push(chunk))
	}
	keep.WriteString(s2.End())
	if keep.String() != "<sources><source>x</source></sources> tail" {
		t.Fatalf("non-citation block changed: %q", keep.String())
	}
}
