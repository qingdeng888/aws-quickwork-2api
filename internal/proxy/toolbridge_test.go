package proxy

import (
	"encoding/json"
	"strings"
	"testing"
)

func testBridge(t *testing.T, convention string, tools ...Tool) *ToolBridge {
	t.Helper()
	req := &ChatRequest{Tools: tools}
	return newToolBridge(req, convention)
}

func readTool() Tool {
	return Tool{Type: "function", Function: ToolFunction{
		Name:        "Read",
		Description: "Read a file",
		Parameters: map[string]any{
			"type":     "object",
			"required": []any{"file_path"},
			"properties": map[string]any{
				"file_path": map[string]any{"type": "string"},
			},
		},
	}}
}

func TestHonestJSONFencedCall(t *testing.T) {
	b := testBridge(t, "json", readTool())
	text := "```json\n{\"status\":\"need_tool\",\"calls\":[{\"name\":\"Read\",\"input\":{\"file_path\":\"/tmp/a\"}}]}\n```"
	res := parseToolReply(text, b)
	if res.Text != "" {
		t.Fatalf("text = %q, want empty", res.Text)
	}
	if len(res.Calls) != 1 {
		t.Fatalf("calls = %d, want 1", len(res.Calls))
	}
	if res.Calls[0].Name != "Read" {
		t.Fatalf("name = %q", res.Calls[0].Name)
	}
	args := res.Calls[0].Arguments.(map[string]any)
	if args["file_path"] != "/tmp/a" {
		t.Fatalf("args = %#v", args)
	}
}

func TestHonestJSONMultipleCallsWithProse(t *testing.T) {
	b := testBridge(t, "json", readTool(), Tool{Type: "function", Function: ToolFunction{Name: "Bash", Parameters: map[string]any{"type": "object"}}})
	text := "Reading both files now.\n```json\n{\"status\": \"need_tool\", \"calls\": [\n {\"name\": \"Read\", \"input\": {\"file_path\": \"a\"}},\n {\"name\": \"Read\", \"input\": {\"file_path\": \"b\"}}\n]}\n```\n"
	res := parseToolReply(text, b)
	if res.Text != "Reading both files now." {
		t.Fatalf("text = %q", res.Text)
	}
	if len(res.Calls) != 2 {
		t.Fatalf("calls = %d", len(res.Calls))
	}
	if args := res.Calls[1].Arguments.(map[string]any); args["file_path"] != "b" {
		t.Fatalf("second args = %#v", args)
	}
}

func TestLegacyTagFallbackAndStringCloseTag(t *testing.T) {
	b := testBridge(t, "json", readTool())
	text := "before <tool_call>{\"name\":\"Read\",\"arguments\":{\"file_path\":\"a </tool_call> b\"}}</tool_call> after"
	res := parseToolReply(text, b)
	if len(res.Calls) != 1 {
		t.Fatalf("calls = %d, dropped=%q text=%q", len(res.Calls), res.Dropped, res.Text)
	}
	args := res.Calls[0].Arguments.(map[string]any)
	if args["file_path"] != "a </tool_call> b" {
		t.Fatalf("args = %#v", args)
	}
	if strings.TrimSpace(res.Text) != "before  after" {
		t.Fatalf("text = %q", res.Text)
	}
}

func TestClientToolCallTagAndQuotedProse(t *testing.T) {
	b := testBridge(t, "json", readTool())
	quoted := "Use `<tool_call>` in prose."
	if res := parseToolReply(quoted, b); len(res.Calls) != 0 || res.Text != quoted {
		t.Fatalf("quoted prose changed: %#v", res)
	}
	res := parseToolReply(`<client_tool_call>{"name":"Read","parameters":{"file_path":"x"}}</client_tool_call>`, b)
	if len(res.Calls) != 1 || res.Calls[0].Name != "Read" {
		t.Fatalf("calls = %#v", res.Calls)
	}
}

func TestBareJSONAndInlineNeedTool(t *testing.T) {
	b := testBridge(t, "json", readTool())
	res := parseToolReply(`{"name":"Read","arguments":{"file_path":"bare"}}`, b)
	if len(res.Calls) != 1 || res.Text != "" {
		t.Fatalf("bare = %#v", res)
	}
	res = parseToolReply(`Let me check. {"status":"need_tool","calls":[{"name":"Read","input":{"file_path":"inline"}}]}`, b)
	if len(res.Calls) != 1 || strings.TrimSpace(res.Text) != "Let me check." {
		t.Fatalf("inline = text %q calls %#v", res.Text, res.Calls)
	}
}

func TestLenientArguments(t *testing.T) {
	b := testBridge(t, "json", readTool())
	// Raw newline inside a JSON string plus an invalid Windows-path escape.
	text := "```json\n{\"status\":\"need_tool\",\"calls\":[{\"name\":\"Read\",\"input\":{\"file_path\":\"D:\\Mimir\\package.json\",\"note\":\"line1\nline2\"}}]}\n```"
	res := parseToolReply(text, b)
	if len(res.Calls) != 1 {
		t.Fatalf("calls = %#v dropped=%q", res.Calls, res.Dropped)
	}
	args := res.Calls[0].Arguments.(map[string]any)
	if args["file_path"] != `D:\Mimir\package.json` {
		t.Fatalf("file_path = %#v", args["file_path"])
	}
	if args["note"] != "line1\nline2" {
		t.Fatalf("note = %#v", args["note"])
	}
}

func TestWebSearchAlias(t *testing.T) {
	ws := Tool{Type: "function", Function: ToolFunction{Name: "web_search", Description: "search", Parameters: map[string]any{"type": "object"}}}
	b := testBridge(t, "json", ws)
	if !b.Active || len(b.Definitions) != 1 || b.Definitions[0].Name == "web_search" {
		t.Fatalf("alias not applied: %#v", b.Definitions)
	}
	alias := b.Definitions[0].Name
	prompt := b.Prompt()
	if !strings.Contains(prompt, alias) || strings.Contains(prompt, "- web_search:") {
		t.Fatalf("prompt should use alias: %s", prompt)
	}
	res := parseToolReply("```json\n{\"status\":\"need_tool\",\"calls\":[{\"name\":\""+alias+"\",\"input\":{}}]}\n```", b)
	if len(res.Calls) != 1 || res.Calls[0].Name != "web_search" {
		t.Fatalf("alias not restored: %#v", res.Calls)
	}
	replies, _ := b.repliesFromParsed(res.Calls)
	if len(replies) != 1 || replies[0].Name != "web_search" {
		t.Fatalf("replies = %#v", replies)
	}
}

func TestUnknownToolLeavesText(t *testing.T) {
	b := testBridge(t, "json", readTool())
	text := "```json\n{\"status\":\"need_tool\",\"calls\":[{\"name\":\"Nope\",\"input\":{}}]}\n```"
	res := parseToolReply(text, b)
	if len(res.Calls) != 0 {
		t.Fatalf("unknown tool produced calls: %#v", res.Calls)
	}
	if res.Text != text {
		t.Fatalf("text changed: %q", res.Text)
	}
}

func TestTruncatedToolRequestReported(t *testing.T) {
	b := testBridge(t, "json", readTool())
	res := parseToolReply("```json\n{\"status\":\"need_tool\",\"calls\":[{\"name\":\"Read\",\"input\":{\"file_path\":\"x\"", b)
	if res.Dropped == "" {
		t.Fatalf("expected dropped, got %#v", res)
	}
	if res.Text != "" {
		t.Fatalf("text = %q, want empty", res.Text)
	}
	tr := resolveToolTurn(b, ChatResult{Text: "```json\n{\"status\":\"need_tool\",\"calls\":[{\"name\":\"Read\",\"input\":{\"file_path\":\"x\""})
	if len(tr.OutTools) != 1 || tr.OutTools[0].Function.Name != invalidToolCallName {
		t.Fatalf("placeholder = %#v", tr.OutTools)
	}
	if !strings.Contains(tr.OutTools[0].Function.Arguments, `"reason":"unterminated"`) {
		t.Fatalf("placeholder args = %s", tr.OutTools[0].Function.Arguments)
	}
}

func TestNonToolCodeFencePreserved(t *testing.T) {
	b := testBridge(t, "json", readTool())
	text := "Example:\n```python\nprint('<tool_call>')\n```\nDone."
	res := parseToolReply(text, b)
	if len(res.Calls) != 0 || res.Text != text {
		t.Fatalf("python fence changed: %#v", res)
	}
}

func TestSlimSchemaAndDegradation(t *testing.T) {
	slim := slimSchema(map[string]any{
		"type":        "object",
		"description": "verbose",
		"title":       "T",
		"required":    []any{"a"},
		"properties": map[string]any{
			"a": map[string]any{"type": "string", "description": "doc", "enum": []any{"x", "y"}},
			"b": map[string]any{"type": "object", "properties": map[string]any{"c": map[string]any{"type": "number", "examples": []any{1}}}},
		},
	}, 0).(map[string]any)
	if _, ok := slim["description"]; ok {
		t.Fatalf("description not stripped: %#v", slim)
	}
	props := slim["properties"].(map[string]any)
	a := props["a"].(map[string]any)
	if _, ok := a["description"]; ok {
		t.Fatalf("property description not stripped: %#v", a)
	}
	if _, ok := props["b"].(map[string]any)["properties"].(map[string]any)["c"].(map[string]any)["examples"]; ok {
		t.Fatalf("examples not stripped")
	}

	bigProps := map[string]any{}
	for i := 0; i < 200; i++ {
		bigProps[strings.Repeat("f", 1)+strings.Repeat("x", 3)+string(rune('a'+i%26))+string(rune('a'+i/26))] = map[string]any{"type": "string", "description": strings.Repeat("d", 80)}
	}
	huge := toolDefinition{Name: "huge", Description: "h", Parameters: map[string]any{"type": "object", "properties": bigProps, "required": []any{"field_0"}}}
	stats := &promptStats{}
	bounded := boundedParameters(huge.Parameters, schemaAnnotationCap, stats).(map[string]any)
	if !stats.ToolsTrimmed || len(bounded["properties"].(map[string]any)) != 0 {
		t.Fatalf("bounded = %#v stats=%#v", bounded, stats)
	}
	if _, ok := bounded["required"]; !ok {
		t.Fatalf("required lost: %#v", bounded)
	}

	var defs []toolDefinition
	for i := 0; i < 120; i++ {
		props := map[string]any{}
		for j := 0; j < 15; j++ {
			props["p"+string(rune('a'+j))] = map[string]any{"type": "string", "description": strings.Repeat("x", 60)}
		}
		defs = append(defs, toolDefinition{
			Name:        "tool_" + string(rune('A'+i)),
			Description: strings.Repeat("description ", 30),
			Parameters:  map[string]any{"type": "object", "required": []any{"pa"}, "properties": props},
		})
	}
	prompt, pstats := buildToolPreamble(defs, "auto", "", true, "json", promptOptions{})
	if len(prompt) > toolPreambleCap || !pstats.ToolsTrimmed {
		t.Fatalf("preamble len=%d stats=%#v", len(prompt), pstats)
	}
	if !strings.Contains(prompt, "compact signatures") && !strings.Contains(prompt, "parameter schemas omitted") && !strings.Contains(prompt, "names only") {
		t.Fatalf("preamble did not degrade: %.300s", prompt)
	}
	if !strings.Contains(prompt, "pa!") && !strings.Contains(prompt, "- tool_") {
		t.Fatalf("tools missing: %.300s", prompt)
	}
}

func TestPromptConventionsAndToolChoice(t *testing.T) {
	b := testBridge(t, "json", readTool())
	p := b.Prompt()
	if !strings.Contains(p, "need_tool") || !strings.Contains(p, "input_schema") || !strings.Contains(p, "- Read:") {
		t.Fatalf("json prompt missing parts: %s", p)
	}
	b = testBridge(t, "tag", readTool())
	p = b.Prompt()
	if !strings.Contains(p, "<tool_call>") || !strings.Contains(p, "parameters:") {
		t.Fatalf("tag prompt missing parts: %s", p)
	}
	cases := []struct {
		choice any
		mode   string
		name   string
	}{
		{"required", "required", ""},
		{"none", "none", ""},
		{map[string]any{"type": "function", "function": map[string]any{"name": "Read"}}, "function", "Read"},
		{map[string]any{"type": "tool", "name": "Read"}, "function", "Read"},
		{map[string]any{"type": "any"}, "required", ""},
	}
	for _, c := range cases {
		mode, name := parseToolChoice(c.choice)
		if mode != c.mode || name != c.name {
			t.Fatalf("parseToolChoice(%#v) = %s,%s want %s,%s", c.choice, mode, name, c.mode, c.name)
		}
	}
	forced := &ChatRequest{Tools: []Tool{readTool()}, ToolChoice: "required"}
	fb := newToolBridge(forced, "json")
	if !strings.Contains(fb.Prompt(), "requires at least one client tool") {
		t.Fatalf("forced requirement missing: %s", fb.Prompt())
	}
}

func TestValidateToolArgumentsAndReplies(t *testing.T) {
	b := testBridge(t, "json", readTool())
	res := parseToolReply("```json\n{\"status\":\"need_tool\",\"calls\":[{\"name\":\"Read\",\"input\":{\"file_path\":42}}]}\n```", b)
	if len(res.Calls) != 1 {
		t.Fatalf("calls = %#v", res.Calls)
	}
	replies, argErrors := b.repliesFromParsed(res.Calls)
	if len(replies) != 1 || replies[0].Name != "Read" {
		t.Fatalf("replies = %#v", replies)
	}
	if len(argErrors) != 1 || !strings.Contains(argErrors[0], "should be string") {
		t.Fatalf("argErrors = %#v", argErrors)
	}
	// Missing required key.
	res = parseToolReply("```json\n{\"status\":\"need_tool\",\"calls\":[{\"name\":\"Read\",\"input\":{}}]}\n```", b)
	_, errs := b.repliesFromParsed(res.Calls)
	if len(errs) != 1 || !strings.Contains(errs[0], "missing required") {
		t.Fatalf("errs = %#v", errs)
	}
}

func TestToolDefinitionAnthropicShape(t *testing.T) {
	raw := `{"tools":[{"name":"Read","description":"d","input_schema":{"type":"object","properties":{"p":{"type":"string"}}}},{"type":"function","function":{"name":"Bash","parameters":{"type":"object"}}}]}`
	var req ChatRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatal(err)
	}
	b := newToolBridge(&req, "json")
	if len(b.Definitions) != 2 {
		t.Fatalf("definitions = %#v", b.Definitions)
	}
	if b.Definitions[0].Name != "Read" || b.Definitions[1].Name != "Bash" {
		t.Fatalf("names = %#v", b.Definitions)
	}
}

func TestResolveToolNameShapes(t *testing.T) {
	allowed := map[string]bool{"read_file": true, "write_file": true}
	for _, in := range []string{"read_file", "READ_FILE", "functions.read_file", "mcp__fs__read_file", "fs/read_file"} {
		if got := resolveToolName(in, allowed); got != "read_file" {
			t.Fatalf("resolve(%q) = %q", in, got)
		}
	}
	if got := resolveToolName("unknown", allowed); got != "" {
		t.Fatalf("unknown resolved to %q", got)
	}
}
