package proxy

import (
	"regexp"
	"strings"
)

// citationsOnlyRE matches a Quick citation block whose content is nothing but
// markdown links, e.g. `<sources> [numeric tool args](mem://…) </sources>`. A
// real XML <sources> element in code or docs never matches, so it is kept.
var citationsOnlyRE = regexp.MustCompile(`^\s*(?:\[[^\]\n]*\]\([^)\s]+\)[\s,;]*)+$`)

const sourcesScanCap = 4096

// stripSources removes Quick-app memory citation blocks from visible text.
// Conservative: a block is dropped only when it sits outside a ``` code fence
// and contains nothing but markdown links; anything else passes through
// verbatim, mirroring magpie-aws-quick's createSourcesStripper.
func stripSources(text string) string {
	if !strings.Contains(text, "<sources>") {
		return text
	}
	var out strings.Builder
	inFence := false
	for i := 0; i < len(text); {
		fence := strings.Index(text[i:], "```")
		if fence >= 0 {
			fence += i
		}
		src := -1
		if !inFence {
			if p := strings.Index(text[i:], "<sources>"); p >= 0 {
				src = i + p
			}
		}
		if src >= 0 && (fence < 0 || src < fence) {
			out.WriteString(text[i:src])
			openEnd := src + len("<sources>")
			closeRel := strings.Index(text[openEnd:], "</sources>")
			if closeRel < 0 {
				out.WriteString(text[src:])
				return out.String()
			}
			closeEnd := openEnd + closeRel + len("</sources>")
			inner := text[openEnd : openEnd+closeRel]
			if len(inner) <= sourcesScanCap && citationsOnlyRE.MatchString(inner) {
				i = closeEnd
				continue
			}
			out.WriteString(text[src:closeEnd])
			i = closeEnd
			continue
		}
		if fence < 0 {
			out.WriteString(text[i:])
			break
		}
		out.WriteString(text[i : fence+3])
		inFence = !inFence
		i = fence + 3
	}
	return out.String()
}

func heldPrefixLen(buf, tag string) int {
	max := len(tag) - 1
	if len(buf) < max {
		max = len(buf)
	}
	for k := max; k >= 1; k-- {
		if strings.HasSuffix(buf, tag[:k]) {
			return k
		}
	}
	return 0
}

// sourcesStripper is the streaming counterpart of stripSources, ported from
// magpie-aws-quick's createSourcesStripper. It holds back a potential tag
// prefix across deltas and only removes a complete citation block outside
// code fences whose body is nothing but markdown links.
type sourcesStripper struct {
	buf     string
	inBlock bool
	inner   string
	inFence bool
}

func newSourcesStripper() *sourcesStripper { return &sourcesStripper{} }

func (s *sourcesStripper) emit(v string) string {
	n := strings.Count(v, "```")
	if n%2 == 1 {
		s.inFence = !s.inFence
	}
	return v
}

func (s *sourcesStripper) drain() string {
	const open, closeTag = "<sources>", "</sources>"
	var out strings.Builder
	for {
		if !s.inBlock {
			i := -1
			if !s.inFence {
				i = strings.Index(s.buf, open)
			}
			fence := strings.Index(s.buf, "```")
			if fence >= 0 && (i < 0 || fence < i) {
				out.WriteString(s.emit(s.buf[:fence+3]))
				s.buf = s.buf[fence+3:]
				continue
			}
			if i < 0 {
				hold := heldPrefixLen(s.buf, "```")
				if !s.inFence {
					if h := heldPrefixLen(s.buf, open); h > hold {
						hold = h
					}
				}
				out.WriteString(s.emit(s.buf[:len(s.buf)-hold]))
				s.buf = s.buf[len(s.buf)-hold:]
				return out.String()
			}
			out.WriteString(s.emit(s.buf[:i]))
			s.buf = s.buf[i+len(open):]
			s.inBlock = true
			s.inner = ""
		}
		j := strings.Index(s.buf, closeTag)
		if j < 0 {
			hold := heldPrefixLen(s.buf, closeTag)
			s.inner += s.buf[:len(s.buf)-hold]
			s.buf = s.buf[len(s.buf)-hold:]
			if len(s.inner) > sourcesScanCap {
				out.WriteString(s.emit(open + s.inner))
				s.inBlock = false
				s.inner = ""
				continue
			}
			return out.String()
		}
		s.inner += s.buf[:j]
		s.buf = s.buf[j+len(closeTag):]
		s.inBlock = false
		if !citationsOnlyRE.MatchString(s.inner) {
			out.WriteString(s.emit(open + s.inner + closeTag))
		}
		s.inner = ""
	}
}

func (s *sourcesStripper) Push(delta string) string {
	if delta == "" {
		return ""
	}
	s.buf += delta
	return s.drain()
}

func (s *sourcesStripper) End() string {
	out := s.drain()
	const open = "<sources>"
	if s.inBlock {
		out += s.emit(open + s.inner + s.buf)
	} else {
		out += s.emit(s.buf)
	}
	s.buf = ""
	s.inner = ""
	s.inBlock = false
	return out
}
