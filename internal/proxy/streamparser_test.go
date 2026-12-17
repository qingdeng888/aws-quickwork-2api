package proxy

import (
	"strings"
	"testing"
)

func runStreamParser(t *testing.T, b *ToolBridge, chunks []string) (string, []parsedToolCall, streamParseResult) {
	t.Helper()
	p := newStreamingToolParser(b)
	var out strings.Builder
	var calls []parsedToolCall
	for _, chunk := range chunks {
		r := p.Push(chunk)
		out.WriteString(r.Text)
		calls = append(calls, r.Calls...)
	}
	r := p.End()
	out.WriteString(r.Text)
	calls = append(calls, r.Calls...)
	return out.String(), calls, r
}

func TestStreamingParserFencedNeedToolAcrossDeltas(t *testing.T) {
	b := testBridge(t, "json", readTool())
	reply := "```json\n{\"status\":\"need_tool\",\"calls\":[{\"name\":\"Read\",\"input\":{\"file_path\":\"/tmp/a\"}}]}\n```"
	text, calls, r := runStreamParser(t, b, []string{reply[:7], reply[7:30], reply[30:]})
	if text != "" {
		t.Fatalf("text = %q", text)
	}
	if len(calls) != 1 || calls[0].Name != "Read" {
		t.Fatalf("calls = %#v dropped=%q", calls, r.Dropped)
	}
	args := calls[0].Arguments.(map[string]any)
	if args["file_path"] != "/tmp/a" {
		t.Fatalf("args = %#v", args)
	}
}

func TestStreamingParserTagAcrossDeltas(t *testing.T) {
	b := testBridge(t, "json", readTool())
	chunks := []string{
		"Hello <tool_call>{\"name\":\"get_weather\",\"arg",
	}
	// get_weather is not declared; declare Read instead in the real call.
	chunks = []string{"Hello <tool_call>{\"name\":\"Read\",\"arg", "uments\":{\"file_path\":\"/tmp/a\"}}</tool_call> done"}
	text, calls, _ := runStreamParser(t, b, chunks)
	if text != "Hello  done" {
		t.Fatalf("text = %q", text)
	}
	if len(calls) != 1 || calls[0].Name != "Read" {
		t.Fatalf("calls = %#v", calls)
	}
}

func TestStreamingParserSplitTagMidToken(t *testing.T) {
	b := testBridge(t, "json", readTool())
	p := newStreamingToolParser(b)
	r1 := p.Push("pre<")
	if r1.Text != "pre" || len(r1.Calls) != 0 {
		t.Fatalf("first push = %#v", r1)
	}
	r2 := p.Push("tool_call>{\"name\":\"Read\",\"arguments\":{\"file_path\":\"/a\"}}</tool_call>post")
	if r2.Text != "post" || len(r2.Calls) != 1 {
		t.Fatalf("second push = %#v", r2)
	}
	if r3 := p.End(); r3.Text != "" || len(r3.Calls) != 0 {
		t.Fatalf("end = %#v", r3)
	}
}

func TestStreamingParserUnterminatedDropped(t *testing.T) {
	b := testBridge(t, "json", readTool())
	_, _, r := runStreamParser(t, b, []string{"text <tool_call>{\"name\":\"Read\",\"arguments\":{\"file_path\":"})
	if r.Dropped == "" {
		t.Fatalf("dropped empty: %#v", r)
	}
}

func TestStreamingParserQuotedTagIsProse(t *testing.T) {
	b := testBridge(t, "json", readTool())
	input := "The parser watches for `<tool_call>` tags before flushing."
	text, calls, r := runStreamParser(t, b, []string{input})
	if len(calls) != 0 || r.Dropped != "" || text != input {
		t.Fatalf("quoted tag changed: text=%q calls=%#v dropped=%q", text, calls, r.Dropped)
	}
	text, calls, r = runStreamParser(t, b, []string{"Use `", "<tool_", "call>", "` here."})
	if len(calls) != 0 || r.Dropped != "" || text != "Use `<tool_call>` here." {
		t.Fatalf("split quoted tag changed: text=%q calls=%#v dropped=%q", text, calls, r.Dropped)
	}
}

func TestStreamingParserNonToolJSONFenceVerbatim(t *testing.T) {
	b := testBridge(t, "json", readTool())
	input := "```json\n{\"status\":\"ok\",\"x\":1}\n```"
	text, calls, _ := runStreamParser(t, b, []string{input})
	if len(calls) != 0 || text != input {
		t.Fatalf("config example changed: text=%q calls=%#v", text, calls)
	}
}

func TestStreamingParserInlineNeedToolAfterProse(t *testing.T) {
	b := testBridge(t, "json", readTool())
	body := "Let me look.\n\n{\"status\": \"need_tool\", \"calls\": [{\"name\": \"Read\", \"input\": {\"file_path\": \"/a\"}}]}\n"
	text, calls, _ := runStreamParser(t, b, []string{body[:10], body[10:40], body[40:]})
	if len(calls) != 1 || calls[0].Name != "Read" {
		t.Fatalf("calls = %#v", calls)
	}
	if !strings.Contains(text, "Let me look.") || strings.Contains(text, "need_tool") {
		t.Fatalf("text = %q", text)
	}
}

func TestStreamingParserBareJSONAtEnd(t *testing.T) {
	b := testBridge(t, "json", readTool())
	body := `{"status":"need_tool","calls":[{"name":"Read","input":{"file_path":"/b"}}]}`
	p := newStreamingToolParser(b)
	var out strings.Builder
	var calls []parsedToolCall
	for i := 0; i < len(body); i += 5 {
		end := i + 5
		if end > len(body) {
			end = len(body)
		}
		r := p.Push(body[i:end])
		out.WriteString(r.Text)
		calls = append(calls, r.Calls...)
	}
	r := p.End()
	out.WriteString(r.Text)
	calls = append(calls, r.Calls...)
	if out.String() != "" || len(calls) != 1 || calls[0].Name != "Read" {
		t.Fatalf("bare json: text=%q calls=%#v", out.String(), calls)
	}
}

func TestStreamingParserJSCodeFenceNotParsed(t *testing.T) {
	b := testBridge(t, "json", readTool())
	input := "Example:\n```js\nconst x = {\"status\":\"need_tool\",\"calls\":[{\"name\":\"Bash\",\"input\":{\"command\":\"ls\"}}]}\n```\nEnd."
	text, calls, _ := runStreamParser(t, b, []string{input})
	if len(calls) != 0 || text != input {
		t.Fatalf("js fence changed: text=%q calls=%#v", text, calls)
	}
}

func TestStreamingParserFenceCloseInsideJSONString(t *testing.T) {
	b := testBridge(t, "json", Tool{Type: "function", Function: ToolFunction{
		Name: "Write",
		Parameters: map[string]any{
			"type":       "object",
			"properties": map[string]any{"content": map[string]any{"type": "string"}},
		},
	}})
	reply := "```json\n{\"status\":\"need_tool\",\"calls\":[{\"name\":\"Write\",\"input\":{\"content\":\"markdown ``` fence inside\"}}]}\n```"
	text, calls, r := runStreamParser(t, b, []string{reply[:20], reply[20:45], reply[45:]})
	if text != "" || len(calls) != 1 || r.Dropped != "" {
		t.Fatalf("text=%q calls=%#v dropped=%q", text, calls, r.Dropped)
	}
	args := calls[0].Arguments.(map[string]any)
	if args["content"] != "markdown ``` fence inside" {
		t.Fatalf("args = %#v", args)
	}
}

func TestStreamingParserDoneEnvelope(t *testing.T) {
	b := testBridge(t, "json", readTool())
	body := `{"status":"done","text":"final answer"}`
	text, calls, _ := runStreamParser(t, b, []string{body})
	if text != "final answer" || len(calls) != 0 {
		t.Fatalf("done: text=%q calls=%#v", text, calls)
	}
}
