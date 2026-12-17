package proxy

import (
	"regexp"
	"strings"
)

// streamingToolParser is the Go port of magpie-aws-quick's
// createHonestJsonParser. It parses the streaming text convention (fenced or
// inline need_tool JSON, bare JSON, and legacy <tool_call>/<client_tool_call>/
// <function_call> tags) incrementally so visible text and completed tool calls
// can be forwarded before the turn ends.
type streamingToolParser struct {
	bridge *ToolBridge

	buf         string
	pending     []parsedToolCall
	atStart     bool
	bareJSON    bool
	inCodeFence bool
	prevChar    byte

	inBlock     bool
	fenceOpen   string
	blockBody   string
	bodyStarted bool
	inStr       bool
	esc         bool

	inTag    bool
	tagOpen  string
	tagClose string
	tagBody  string
	tagInStr bool
	tagEsc   bool

	inJSON    bool
	jsonBody  string
	jsonDepth int
	jsonInStr bool
	jsonEsc   bool

	dropped     string
	droppedName string
}

type streamParseResult struct {
	Text        string
	Calls       []parsedToolCall
	Dropped     string
	DroppedName string
}

func newStreamingToolParser(bridge *ToolBridge) *streamingToolParser {
	return &streamingToolParser{bridge: bridge, atStart: true}
}

var (
	fenceLineRE        = regexp.MustCompile("(?:^|\n)([ \t]*)```([^\n]*)\n")
	inlineNeedToolRE   = regexp.MustCompile(`(?i)\{\s*"status"\s*:\s*"need_tool"`)
	fencePartialRE     = regexp.MustCompile(`^[ \t]*` + "`" + `{0,2}$`)
	fenceInfoPartialRE = regexp.MustCompile("^[ \\t]*```[A-Za-z0-9+_-]*$")
	doneFallbackRE     = regexp.MustCompile(`(?is)^\s*(?:` + "```" + `(?:json)?\s*)?\{\s*"status"\s*:\s*"done"\s*,\s*"text"\s*:\s*"([\s\S]*)"\s*\}\s*(?:` + "```" + `\s*)?$`)
)

const needToolHead = `{"status":"need_tool"`

func isJSONSpace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\r' || b == '\n'
}

func (p *streamingToolParser) resetBlock() {
	p.inBlock = false
	p.fenceOpen = ""
	p.blockBody = ""
	p.bodyStarted = false
	p.inStr = false
	p.esc = false
}

func (p *streamingToolParser) resetTag() {
	p.inTag = false
	p.tagOpen = ""
	p.tagClose = ""
	p.tagBody = ""
	p.tagInStr = false
	p.tagEsc = false
}

func (p *streamingToolParser) resetJSON() {
	p.inJSON = false
	p.jsonBody = ""
	p.jsonDepth = 0
	p.jsonInStr = false
	p.jsonEsc = false
}

// streamBlockCalls extracts calls from a finished fenced/JSON block: a
// need_tool envelope or one inferred call object whose name is a known tool.
func streamBlockCalls(raw string, bridge *ToolBridge) []parsedToolCall {
	v, ok := parseJSONLenient(raw)
	if !ok {
		return nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	if status, _ := m["status"].(string); strings.EqualFold(strings.TrimSpace(status), "need_tool") {
		items, _ := m["calls"].([]any)
		return convertCallItems(items, bridge)
	}
	if _, hasStatus := m["status"]; hasStatus {
		return nil
	}
	if call, ok := parseCallObject(m, bridge); ok {
		return []parsedToolCall{call}
	}
	return nil
}

func streamTagCall(raw string, bridge *ToolBridge) (parsedToolCall, bool) {
	v, ok := parseJSONLenient(raw)
	if !ok {
		return parsedToolCall{}, false
	}
	m, ok := v.(map[string]any)
	if !ok {
		return parsedToolCall{}, false
	}
	return parseCallObject(m, bridge)
}

func (p *streamingToolParser) blockCalls(raw string) []parsedToolCall {
	return streamBlockCalls(raw, p.bridge)
}

func findEarliestOpenTag(buf string) (int, string, string) {
	best := -1
	var open, close string
	for _, tag := range [][2]string{
		{clientToolCallOpen, clientToolCallClose},
		{genericToolCallOpen, genericToolCallClose},
		{functionCallOpen, functionCallClose},
	} {
		if i := strings.Index(buf, tag[0]); i >= 0 && (best < 0 || i < best) {
			best, open, close = i, tag[0], tag[1]
		}
	}
	return best, open, close
}

func heldNeedToolLen(s string) int {
	max := len(needToolHead) - 1
	start := len(s) - max - 8
	if start < 0 {
		start = 0
	}
	for i := start; i < len(s); i++ {
		if s[i] != '{' {
			continue
		}
		tail := strings.ToLower(strings.Join(strings.Fields(s[i:]), ""))
		if len(tail) <= max && strings.HasPrefix(needToolHead, tail) {
			return len(s) - i
		}
	}
	return 0
}

func lastByte(s string) byte {
	if s == "" {
		return 0
	}
	return s[len(s)-1]
}

func (p *streamingToolParser) drain() streamParseResult {
	var text strings.Builder
	var calls []parsedToolCall
	flushText := func(s string) {
		if s != "" {
			text.WriteString(s)
		}
	}
	before := func(at int) byte {
		if at > 0 {
			return p.buf[at-1]
		}
		if out := text.String(); out != "" {
			return out[len(out)-1]
		}
		return p.prevChar
	}
	for {
		if p.bareJSON {
			break
		}
		if p.atStart {
			idx := -1
			for i := 0; i < len(p.buf); i++ {
				if !isJSONSpace(p.buf[i]) {
					idx = i
					break
				}
			}
			if idx < 0 {
				break
			}
			p.atStart = false
			if p.buf[idx] == '{' {
				p.bareJSON = true
				break
			}
		}
		if p.inTag {
			closeIdx := -1
			holdAt := -1
			for i := 0; i < len(p.buf); i++ {
				if !p.tagInStr {
					if strings.HasPrefix(p.buf[i:], p.tagClose) {
						closeIdx = i
						break
					}
					if len(p.buf)-i < len(p.tagClose) && strings.HasPrefix(p.tagClose, p.buf[i:]) {
						holdAt = i
						break
					}
					if p.buf[i] == '"' {
						p.tagInStr = true
					}
				} else if p.tagEsc {
					p.tagEsc = false
				} else if p.buf[i] == '\\' {
					p.tagEsc = true
				} else if p.buf[i] == '"' {
					p.tagInStr = false
				}
			}
			if closeIdx < 0 {
				if holdAt >= 0 {
					p.tagBody += p.buf[:holdAt]
					p.buf = p.buf[holdAt:]
				} else {
					p.tagBody += p.buf
					p.buf = ""
				}
				break
			}
			p.tagBody += p.buf[:closeIdx]
			p.buf = p.buf[closeIdx+len(p.tagClose):]
			raw := p.tagBody
			p.resetTag()
			if call, ok := streamTagCall(raw, p.bridge); ok {
				calls = append(calls, call)
			} else {
				if p.dropped == "" {
					p.dropped = "invalid"
				}
				if p.droppedName == "" {
					p.droppedName = guessToolName(raw)
				}
			}
			continue
		}
		if p.inJSON {
			done := -1
			for i := 0; i < len(p.buf); i++ {
				ch := p.buf[i]
				if p.jsonInStr {
					if p.jsonEsc {
						p.jsonEsc = false
					} else if ch == '\\' {
						p.jsonEsc = true
					} else if ch == '"' {
						p.jsonInStr = false
					}
				} else if ch == '"' {
					p.jsonInStr = true
				} else if ch == '{' {
					p.jsonDepth++
				} else if ch == '}' {
					p.jsonDepth--
					if p.jsonDepth <= 0 {
						done = i
						break
					}
				}
			}
			if done < 0 {
				p.jsonBody += p.buf
				p.buf = ""
				break
			}
			p.jsonBody += p.buf[:done+1]
			p.buf = p.buf[done+1:]
			raw := p.jsonBody
			p.resetJSON()
			if parsed := p.blockCalls(raw); len(parsed) > 0 {
				calls = append(calls, parsed...)
			} else {
				flushText(raw)
			}
			continue
		}
		if p.inBlock {
			if !p.bodyStarted {
				j := 0
				for j < len(p.buf) && isJSONSpace(p.buf[j]) {
					j++
				}
				if j == len(p.buf) {
					p.blockBody += p.buf
					p.buf = ""
					break
				}
				if p.buf[j] != '{' {
					flushText(p.fenceOpen + p.blockBody + p.buf[:j])
					p.buf = p.buf[j:]
					p.resetBlock()
					continue
				}
				p.bodyStarted = true
				p.blockBody += p.buf[:j+1]
				p.buf = p.buf[j+1:]
			}
			closeIdx := -1
			holdAt := -1
			for i := 0; i < len(p.buf); i++ {
				if !p.inStr {
					if strings.HasPrefix(p.buf[i:], "```") {
						closeIdx = i
						break
					}
					if len(p.buf)-i < 3 && strings.HasPrefix("```", p.buf[i:]) {
						holdAt = i
						break
					}
					if p.buf[i] == '"' {
						p.inStr = true
					}
				} else if p.esc {
					p.esc = false
				} else if p.buf[i] == '\\' {
					p.esc = true
				} else if p.buf[i] == '"' {
					p.inStr = false
				}
			}
			if closeIdx < 0 {
				if holdAt >= 0 {
					p.blockBody += p.buf[:holdAt]
					p.buf = p.buf[holdAt:]
				} else {
					p.blockBody += p.buf
					p.buf = ""
				}
				break
			}
			p.blockBody += p.buf[:closeIdx]
			p.buf = p.buf[closeIdx+3:]
			openTxt := p.fenceOpen
			raw := p.blockBody
			p.resetBlock()
			if parsed := p.blockCalls(raw); len(parsed) > 0 {
				calls = append(calls, parsed...)
			} else if v, ok := parseJSONLenient(raw); ok {
				if done, ok := doneEnvelopeText(v); ok {
					flushText(done)
				} else {
					flushText(openTxt + raw + "```")
				}
			} else {
				flushText(openTxt + raw + "```")
			}
			continue
		}

		// Text mode: find the earliest fence line, tag, or inline need_tool.
		fenceAt := -1
		fenceMatchStart, fenceMatchEnd := 0, 0
		info := ""
		nlLen := 0
		if m := fenceLineRE.FindStringSubmatchIndex(p.buf); m != nil {
			fenceMatchStart, fenceMatchEnd = m[0], m[1]
			if p.buf[fenceMatchStart] == '\n' {
				nlLen = 1
			}
			fenceAt = fenceMatchStart + nlLen
			if len(m) >= 6 && m[4] >= 0 {
				info = strings.TrimSpace(p.buf[m[4]:m[5]])
			}
		}
		tagAt := -1
		tagOpen, tagClose := "", ""
		if !p.inCodeFence {
			tagAt, tagOpen, tagClose = findEarliestOpenTag(p.buf)
		}
		jsonAt := -1
		if !p.inCodeFence {
			if loc := inlineNeedToolRE.FindStringIndex(p.buf); loc != nil {
				jsonAt = loc[0]
			}
		}
		kind := ""
		at := -1
		consider := func(k string, i int) {
			if i >= 0 && (at < 0 || i < at) {
				kind, at = k, i
			}
		}
		consider("fence", fenceAt)
		consider("tag", tagAt)
		consider("json", jsonAt)
		switch kind {
		case "tag":
			if before(at) == '`' {
				afterPos := at + len(tagOpen)
				if afterPos >= len(p.buf) {
					flushText(p.buf[:at])
					p.buf = p.buf[at:]
					goto done
				}
				if p.buf[afterPos] == '`' {
					flushText(p.buf[:afterPos])
					p.buf = p.buf[afterPos:]
					continue
				}
			}
			flushText(p.buf[:at])
			p.buf = p.buf[at+len(tagOpen):]
			p.resetTag()
			p.inTag = true
			p.tagOpen = tagOpen
			p.tagClose = tagClose
			continue
		case "json":
			flushText(p.buf[:at])
			p.buf = p.buf[at:]
			p.resetJSON()
			p.inJSON = true
			p.jsonDepth = 0
			continue
		case "fence":
			flushText(p.buf[:fenceMatchStart+nlLen])
			fenceLine := p.buf[fenceMatchStart+nlLen : fenceMatchEnd]
			p.buf = p.buf[fenceMatchEnd:]
			if p.inCodeFence {
				flushText(fenceLine)
				if info == "" {
					p.inCodeFence = false
				}
				continue
			}
			if info == "" || strings.EqualFold(info, "json") {
				p.inBlock = true
				p.fenceOpen = fenceLine
				p.blockBody = ""
				p.bodyStarted = false
				p.inStr = false
				p.esc = false
				continue
			}
			p.inCodeFence = true
			flushText(fenceLine)
			continue
		}
		// Nothing decidable: emit everything except a suffix that could grow
		// into a fence line, a tag, or an inline need_tool head.
		lineStart := strings.LastIndexByte(p.buf, '\n') + 1
		last := p.buf[lineStart:]
		fenceHold := 0
		if fencePartialRE.MatchString(last) || fenceInfoPartialRE.MatchString(last) {
			fenceHold = len(last)
		}
		hold := fenceHold
		if !p.inCodeFence {
			for _, tag := range []string{clientToolCallOpen, genericToolCallOpen, functionCallOpen} {
				if h := heldPrefixLen(p.buf, tag); h > hold {
					hold = h
				}
			}
			if h := heldNeedToolLen(p.buf); h > hold {
				hold = h
			}
		}
		flushText(p.buf[:len(p.buf)-hold])
		p.buf = p.buf[len(p.buf)-hold:]
		break
	}
done:
	out := text.String()
	if out != "" {
		p.prevChar = out[len(out)-1]
	}
	return streamParseResult{Text: out, Calls: calls}
}

func (p *streamingToolParser) endBareJSON(raw string) streamParseResult {
	if calls := p.blockCalls(raw); len(calls) > 0 {
		return streamParseResult{Calls: calls}
	}
	if v, ok := parseJSONLenient(raw); ok {
		if text, ok := doneEnvelopeText(v); ok {
			return streamParseResult{Text: text}
		}
	}
	if m := doneFallbackRE.FindStringSubmatch(raw); len(m) > 1 {
		unwrapped := strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\"`, `"`, `\\`, `\`).Replace(m[1])
		return streamParseResult{Text: unwrapped}
	}
	return streamParseResult{Text: raw}
}

func (p *streamingToolParser) Push(delta string) streamParseResult {
	if delta == "" {
		return streamParseResult{}
	}
	p.buf += delta
	r := p.drain()
	p.pending = append(p.pending, r.Calls...)
	return r
}

func (p *streamingToolParser) End() streamParseResult {
	if p.bareJSON {
		raw := p.buf
		p.buf = ""
		p.bareJSON = false
		r := p.endBareJSON(raw)
		p.pending = append(p.pending, r.Calls...)
		r.Dropped = p.dropped
		r.DroppedName = p.droppedName
		return r
	}
	r := p.drain()
	p.pending = append(p.pending, r.Calls...)
	tail := r.Text
	if p.inTag {
		raw := p.tagBody + p.buf
		if call, ok := streamTagCall(raw, p.bridge); ok {
			p.pending = append(p.pending, call)
			r.Calls = append(r.Calls, call)
		} else if strings.Contains(raw, "{") || strings.Contains(raw, `"name"`) {
			if p.dropped == "" {
				if strings.Contains(raw, p.tagClose) {
					p.dropped = "invalid"
				} else {
					p.dropped = "unterminated"
				}
			}
			if p.droppedName == "" {
				p.droppedName = guessToolName(raw)
			}
		} else {
			tail += p.tagOpen + raw
		}
		p.resetTag()
		p.buf = ""
	} else if p.inJSON {
		tail += p.jsonBody + p.buf
		p.resetJSON()
		p.buf = ""
	} else if p.inBlock {
		raw := p.blockBody + p.buf
		if calls := p.blockCalls(raw); len(calls) > 0 {
			p.pending = append(p.pending, calls...)
			r.Calls = append(r.Calls, calls...)
		} else if v, ok := parseJSONLenient(raw); ok && doneEnvelopeTextOK(v) {
			text, _ := doneEnvelopeText(v)
			tail += text
		} else if strings.Contains(raw, `"need_tool"`) || (strings.Contains(raw, `"calls"`) && strings.Contains(raw, `"name"`)) {
			if p.dropped == "" {
				p.dropped = "unterminated"
			}
			if p.droppedName == "" {
				p.droppedName = guessToolName(raw)
			}
		} else {
			tail += p.fenceOpen + raw
		}
		p.resetBlock()
		p.buf = ""
	} else if p.buf != "" {
		tail += p.buf
		p.buf = ""
	}
	return streamParseResult{Text: tail, Calls: r.Calls, Dropped: p.dropped, DroppedName: p.droppedName}
}

func doneEnvelopeTextOK(v any) bool {
	_, ok := doneEnvelopeText(v)
	return ok
}
