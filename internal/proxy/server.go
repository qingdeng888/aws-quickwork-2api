package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"quickwork-openai/internal/accounts"
	"quickwork-openai/internal/config"
	"quickwork-openai/internal/store"
)

type Server struct {
	cfg      *config.Config
	accounts *accounts.Manager
	tokens   *APIKeyAuth
	upstream *Upstream
	sessions *conversationStore
	records  chatRecorder

	// adminHandler, when set by MountAdmin, is served under adminPrefix on the
	// same listener as the OpenAI-compatible API.
	adminHandler http.Handler
	adminPrefix  string
}

func NewServer(cfg *config.Config, mgr *accounts.Manager) *Server {
	return &Server{
		cfg:      cfg,
		accounts: mgr,
		tokens:   NewAPIKeyAuth(cfg.APIKeys),
		upstream: NewUpstream(cfg),
		sessions: newConversationStore(cfg.SessionTTL.Duration(), 256),
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealth)
	mux.HandleFunc("/v1/models", s.handleModels)
	mux.HandleFunc("/v1/chat/completions", s.handleChat)
	if s.adminHandler != nil {
		prefix := s.adminPrefix
		if prefix == "" {
			prefix = "/admin/"
		}
		trimmed := strings.TrimSuffix(prefix, "/")
		mux.Handle(trimmed, http.RedirectHandler(prefix, http.StatusTemporaryRedirect))
		mux.Handle(prefix, s.adminHandler)
	}
	return s.withCORS(mux)
}

// MountAdmin serves h under prefix on the proxy's own listener, so the
// management UI and the API share an address. It must be called before
// Handler.
func (s *Server) MountAdmin(prefix string, h http.Handler) {
	if prefix == "" {
		prefix = "/admin/"
	}
	if !strings.HasSuffix(prefix, "/") {
		prefix += "/"
	}
	s.adminPrefix = prefix
	s.adminHandler = h
}

// ChatHandler exposes the chat endpoint for the management UI playground,
// which reuses the full upstream path in-process.
func (s *Server) ChatHandler() http.Handler { return http.HandlerFunc(s.handleChat) }

// ChatRecords returns up to limit finished requests, newest first.
func (s *Server) ChatRecords(limit int) []ChatRecord { return s.records.list(limit) }

// ChatStats aggregates the requests currently held in memory.
func (s *Server) ChatStats() ChatStats { return s.records.stats() }

func (s *Server) withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The management interface is same-origin only: a wildcard CORS
		// header would let any page on the internet drive it with cookies.
		if strings.HasPrefix(r.URL.Path, "/admin") {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Api-Key, X-Thread-Id, X-Conversation-Id, X-Magpie-Session, X-Magpie-Effort, X-Session-Id, X-Session-Affinity")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok", "service": "quickwork-openai"})
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "GET required")
		return
	}
	if !s.tokens.Allowed(r) {
		writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "invalid proxy API key")
		return
	}
	created := time.Now().Unix()
	data := make([]map[string]any, 0, len(s.cfg.Models))
	for _, id := range s.cfg.Models {
		data = append(data, map[string]any{
			"id":       id,
			"object":   "model",
			"created":  created,
			"owned_by": "quickwork",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": data})
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeOpenAIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "POST required")
		return
	}
	if !s.tokens.Allowed(r) && !adminAuthenticated(r) {
		writeOpenAIError(w, http.StatusUnauthorized, "invalid_api_key", "invalid proxy API key")
		return
	}

	var req ChatRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20))
	if err := dec.Decode(&req); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "invalid JSON body: "+err.Error())
		return
	}
	if req.N > 1 {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", "n > 1 is not supported")
		return
	}

	model := s.mapModel(req.Model)
	bridge := newToolBridge(&req, s.cfg.ToolConvention)
	callerHasInstructions := hasCallerInstructions(req.Messages)
	// baseInstructions identifies the conversation and stays stable when the
	// tool list changes mid-thread; toolPrompt and calling notes are per-turn
	// and are not part of the reuse identity.
	baseInstructions := ""
	if callerHasInstructions {
		baseInstructions = systemPrompt(req.Messages)
	} else if bridge.Active {
		baseInstructions = upstreamPromptOverride
	}
	legacyInstructionsFor := func(toolPrompt string) string {
		if !callerHasInstructions && toolPrompt == "" {
			return ""
		}
		return systemPrompt(req.Messages, toolPrompt)
	}

	fullPrompt, err := formatPromptForBridge(&req, bridge, req.Messages)
	if err != nil {
		writeOpenAIError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	conv := s.sessions.acquire(conversationKey(r, &req, baseInstructions))
	defer s.sessions.release(conv)

	resume := false
	promptText := fullPrompt
	var deltaMessages []Message
	if s.cfg.SessionReuse && conv.systemPrompt == baseInstructions {
		if delta, ok := conv.delta(req.Messages); ok {
			if deltaPrompt, err := formatPromptForBridge(&req, bridge, delta); err == nil && hasVisibleText(deltaPrompt) {
				promptText = deltaPrompt
				deltaMessages = delta
				resume = true
			}
		}
	}
	deltaHadToolResults := false
	for _, m := range deltaMessages {
		switch canonMessageRole(m.Role) {
		case "tool", "function":
			deltaHadToolResults = true
		}
	}
	if resume {
		if prefix := conv.correctionPrefix(bridge.Convention, bridge); prefix != "" {
			promptText = prefix + promptText
		}
	}

	// Reference behavior:
	// - JSON convention: the full honest-JSON prompt rides custom_prompt on
	//   every turn so tool schemas never scroll out of context.
	// - Tag convention: the full preamble rides the first turn / re-anchor;
	//   reused threads carry only newly added tools plus a short reminder, and
	//   the preamble stays in the user text.
	// - Legacy instruction_channel=user_text keeps the old user-text framing.
	selectToolPrompt := func(resumeNow bool) (string, bool) {
		if !bridge.Active {
			return "", false
		}
		if bridge.Convention == "json" {
			return bridge.Prompt(), true
		}
		if !resumeNow || conv.toolNames == nil || (conv.toolConvention != "" && conv.toolConvention != "tag") {
			return bridge.Prompt(), true
		}
		reanchorAt := s.cfg.ToolSpecReanchorTurns
		if reanchorAt > 0 && conv.specTurns+1 >= reanchorAt {
			return bridge.Prompt(), true
		}
		var added []toolDefinition
		for _, d := range bridge.Definitions {
			if !conv.toolNames[d.Name] {
				added = append(added, d)
			}
		}
		prompt := ""
		if len(added) > 0 {
			prompt = bridge.PromptFor(added)
		}
		if reminder := bridge.ReminderPrompt(); reminder != "" {
			prompt = joinNonEmpty(prompt, reminder)
		}
		return prompt, false
	}

	useCustomPrompt := strings.EqualFold(strings.TrimSpace(s.cfg.InstructionChannel), "custom_prompt")
	notes := buildCallingNotes(bridge)
	hints := extractContextHints(baseInstructions)
	prefs := extractReminderInstructions(req.Messages)
	prefsBlock := ""
	if strings.TrimSpace(prefs) != "" {
		prefsBlock = "User's personal instructions:\n" + prefs
	}

	// buildTurn assembles the per-turn wire fields. It returns:
	// toolPrompt, fullSpecSent, textPrefix (custom tag mode), instructions,
	// and whether the short system_prompt label should be set.
	buildTurn := func(resumeNow bool, transcript string) (string, bool, string, string, bool) {
		toolPrompt, fullSpec := selectToolPrompt(resumeNow)
		if !useCustomPrompt {
			return toolPrompt, fullSpec, "", legacyInstructionsFor(toolPrompt), false
		}
		callerBlock := baseInstructions
		switch {
		case bridge.Active && bridge.Convention == "json":
			instructions := joinNonEmpty(notes, hints, toolPrompt, callerBlock, prefsBlock)
			setSystem := strings.TrimSpace(callerBlock) != "" || strings.TrimSpace(toolPrompt) != ""
			return toolPrompt, fullSpec, "", instructions, setSystem
		case bridge.Active:
			instructions := joinNonEmpty(notes, callerBlock, prefsBlock)
			setSystem := strings.TrimSpace(callerBlock) != ""
			return toolPrompt, fullSpec, toolPrompt, instructions, setSystem
		default:
			instructions := joinNonEmpty(notes, callerBlock, prefsBlock)
			setSystem := strings.TrimSpace(callerBlock) != ""
			return toolPrompt, fullSpec, "", instructions, setSystem
		}
	}

	toolPrompt, fullSpecSent, textPrefix, instructionText, setSystemPrompt := buildTurn(resume, promptText)
	in := ChatInput{
		Prompt:          promptText,
		TextPrefix:      textPrefix,
		UseCustomPrompt: useCustomPrompt,
		SetSystemPrompt: setSystemPrompt,
		Model:           model,
		ThreadID:        strings.TrimSpace(r.Header.Get("X-Thread-Id")),
		Title:           titleFor(lastUserText(req.Messages)),
		SystemPrompt:    instructionText,
		ChatAgentID:     s.cfg.ChatAgentID,
		ThinkingEffort:  effortForRequest(r.Header.Get("X-Magpie-Effort"), &req, s.cfg.ThinkingEffort),
		CreateSession:   true,
		DeleteSession:   !s.cfg.SessionReuse && !s.cfg.KeepSessions,
	}
	if bridge.Active {
		in.ClientTools = bridge.ClientToolNames()
	}
	_ = toolPrompt
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout.Duration())
	defer cancel()

	threadID := in.ThreadID
	id := "chatcmpl-" + strings.ReplaceAll(uuid(), "-", "")
	created := time.Now().Unix()
	if resume {
		in.ThreadID = conv.threadID
		in.CreateSession = false
	}

	// resetToFresh abandons the cached thread and prepares a full-transcript
	// request on a new thread, including the full tool spec.
	resetToFresh := func() {
		conv.reset()
		resume = false
		in.ThreadID = ""
		in.CreateSession = true
		promptText = fullPrompt
		_, fs, prefix, inst, setSystem := buildTurn(false, fullPrompt)
		fullSpecSent = fs
		in.Prompt = fullPrompt
		in.TextPrefix = prefix
		in.SystemPrompt = inst
		in.SetSystemPrompt = setSystem
	}

	startedAt := time.Now()
	maxAttempts := s.maxAttempts(ctx)
	if resume {
		maxAttempts++
	}
	attempts := 0
	var usedAccount *store.Account
	requestedModel := strings.TrimSpace(req.Model)
	if requestedModel == "" {
		requestedModel = "(default)"
	}
	log.Printf("chat %s start model=%s upstream_model=%s stream=%t messages=%d prompt_chars=%d system_chars=%d reuse=%t thread=%q",
		id, requestedModel, model, req.Stream, len(req.Messages), len(promptText), len(in.SystemPrompt), resume, in.ThreadID)

	selectAccount := func(attempt int) (*store.Account, error) {
		if resume && attempt == 1 && conv.accountID != 0 {
			acct, err := s.accounts.NextPinned(ctx, conv.accountID)
			if err == nil {
				return acct, nil
			}
			log.Printf("chat %s pinned account %d unavailable: %v; starting a new session",
				id, conv.accountID, err)
			resetToFresh()
		}
		return s.accounts.Next(ctx)
	}

	if !req.Stream {
		var res ChatResult
		var lastErr error
		for attempt := 1; attempt <= maxAttempts; attempt++ {
			attempts = attempt
			acct, err := selectAccount(attempt)
			if err != nil {
				lastErr = err
				log.Printf("chat %s attempt=%d/%d account=none error=%v", id, attempt, maxAttempts, err)
				break
			}
			usedAccount = acct
			sess := SessionFromAccount(acct, s.cfg)
			if err := sess.validate(); err != nil {
				s.accounts.ReportFailure(ctx, acct.ID, err)
				lastErr = err
				log.Printf("chat %s attempt=%d/%d account=%s invalid_session error=%v",
					id, attempt, maxAttempts, accountLogLabel(acct), err)
				continue
			}
			log.Printf("chat %s attempt=%d/%d account=%s", id, attempt, maxAttempts, accountLogLabel(acct))
			res, err = s.upstream.Chat(ctx, sess, in, nil)
			if err == nil {
				lastErr = nil
				break
			}
			lastErr = err
			if !errors.Is(err, ErrUserMessageTooLarge) && ctx.Err() == nil {
				s.accounts.ReportFailure(ctx, acct.ID, err)
			}
			log.Printf("chat %s attempt=%d/%d account=%s failed error=%v",
				id, attempt, maxAttempts, accountLogLabel(acct), err)
			if errors.Is(err, ErrUserMessageTooLarge) {
				break
			}
			if resume {
				resetToFresh()
				log.Printf("chat %s session resume failed; retrying with full transcript", id)
				continue
			}
			if ctx.Err() != nil {
				log.Printf("chat %s request context ended: %v", id, ctx.Err())
				break
			}
		}
		if lastErr != nil {
			conv.reset()
			status, code := http.StatusBadGateway, "upstream_error"
			switch {
			case errors.Is(lastErr, accounts.ErrNoAccounts):
				status, code = http.StatusUnauthorized, "upstream_session_unavailable"
			case errors.Is(lastErr, ErrUserMessageTooLarge):
				status, code = http.StatusBadRequest, "request_too_large"
			}
			s.logChatDone(req.Stream, id, startedAt, in, usedAccount, attempts, "failed", "", res.Usage, 0, lastErr)
			writeOpenAIError(w, status, code, lastErr.Error())
			return
		}
		tr := resolveToolTurn(bridge, res)
		if !hasVisibleText(tr.OutText) && len(tr.OutTools) == 0 {
			conv.reset()
			errEmpty := fmt.Errorf("upstream returned no visible text or tool calls (completion_tokens=%d)", res.Usage.CompletionTokens)
			s.logChatDone(req.Stream, id, startedAt, in, usedAccount, attempts, "empty", "", res.Usage, 0, errEmpty)
			writeOpenAIError(w, http.StatusBadGateway, "upstream_error", errEmpty.Error())
			return
		}
		s.commitConversation(conv, req.Messages, res, usedAccount.ID, baseInstructions, bridge, tr, fullSpecSent, resume, deltaHadToolResults)
		message := map[string]any{"role": "assistant"}
		if !hasVisibleText(tr.OutText) {
			message["content"] = nil
		} else {
			message["content"] = tr.OutText
		}
		if len(tr.OutTools) > 0 {
			message["tool_calls"] = tr.OutTools
		}
		if strings.TrimSpace(res.Reasoning) != "" {
			message["reasoning_content"] = res.Reasoning
		}
		finish := "stop"
		if len(tr.OutTools) > 0 {
			finish = "tool_calls"
		}
		s.logChatDone(req.Stream, id, startedAt, in, usedAccount, attempts, "ok", finish, res.Usage, len(tr.OutTools), nil)
		writeJSON(w, http.StatusOK, map[string]any{
			"id":      id,
			"object":  "chat.completion",
			"created": created,
			"model":   model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       message,
				"finish_reason": finish,
			}},
			"usage": usageMap(res.Usage),
		})
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeOpenAIError(w, http.StatusInternalServerError, "streaming_unavailable", "response writer does not support flushing")
		return
	}
	started := false
	writeRaw := func(payload map[string]any) {
		body, _ := json.Marshal(payload)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", body)
		flusher.Flush()
	}
	ensureStarted := func() {
		if started {
			return
		}
		started = true
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		if threadID != "" {
			w.Header().Set("X-Thread-Id", threadID)
		}
		w.WriteHeader(http.StatusOK)
		writeRaw(map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         map[string]any{"role": "assistant"},
				"finish_reason": nil,
			}},
		})
	}
	writePayload := func(payload map[string]any) {
		ensureStarted()
		writeRaw(payload)
	}
	writeChunk := func(delta map[string]any, finish any) {
		writePayload(map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []map[string]any{{
				"index":         0,
				"delta":         delta,
				"finish_reason": finish,
			}},
		})
	}
	writeStreamError := func(message string) {
		writePayload(map[string]any{"error": map[string]any{
			"message": message,
			"type":    "upstream_error",
			"code":    "upstream_error",
		}})
	}

	var res ChatResult
	var lastErr error
	var stripper *sourcesStripper
	var parser *streamingToolParser
	var streamedReplies []ToolCallReply
	var streamedArgErrors []string
	var streamedText strings.Builder
	var streamedDropped, streamedDroppedName string
	emitToolCallChunk := func(idx int, tc ToolCallReply) {
		writeChunk(map[string]any{"tool_calls": []map[string]any{{
			"index": idx,
			"id":    tc.ID,
			"type":  "function",
			"function": map[string]any{
				"name":      tc.Name,
				"arguments": tc.Arguments,
			},
		}}}, nil)
	}
	acceptStreamCalls := func(calls []parsedToolCall) {
		for _, call := range calls {
			reply, errs, ok := bridge.prepareParsedCall(call)
			streamedArgErrors = append(streamedArgErrors, errs...)
			if !ok {
				continue
			}
			if !bridge.Parallel && len(streamedReplies) >= 1 {
				break
			}
			streamedReplies = append(streamedReplies, reply)
			emitToolCallChunk(len(streamedReplies)-1, reply)
		}
	}

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		attempts = attempt
		acct, err := selectAccount(attempt)
		if err != nil {
			lastErr = err
			log.Printf("chat %s attempt=%d/%d account=none error=%v", id, attempt, maxAttempts, err)
			break
		}
		usedAccount = acct
		sess := SessionFromAccount(acct, s.cfg)
		if err := sess.validate(); err != nil {
			s.accounts.ReportFailure(ctx, acct.ID, err)
			lastErr = err
			log.Printf("chat %s attempt=%d/%d account=%s invalid_session error=%v",
				id, attempt, maxAttempts, accountLogLabel(acct), err)
			continue
		}
		log.Printf("chat %s attempt=%d/%d account=%s", id, attempt, maxAttempts, accountLogLabel(acct))
		stripper = newSourcesStripper()
		if bridge.Active {
			parser = newStreamingToolParser(bridge)
			streamedReplies = nil
			streamedArgErrors = nil
			streamedText.Reset()
			streamedDropped, streamedDroppedName = "", ""
		} else {
			parser = nil
		}
		res, err = s.upstream.Chat(ctx, sess, in, func(ev StreamEvent) error {
			switch ev.Type {
			case "reasoning":
				if ev.Text == "" {
					return nil
				}
				writeChunk(map[string]any{"reasoning_content": ev.Text}, nil)
			case "text":
				if ev.Text == "" {
					return nil
				}
				if bridge.Active {
					if parser == nil {
						parser = newStreamingToolParser(bridge)
					}
					pr := parser.Push(ev.Text)
					if pr.Text != "" {
						visible := stripper.Push(pr.Text)
						if visible != "" {
							streamedText.WriteString(visible)
							writeChunk(map[string]any{"content": visible}, nil)
						}
					}
					if len(pr.Calls) > 0 {
						acceptStreamCalls(pr.Calls)
					}
					return nil
				}
				visible := ev.Text
				if stripper != nil {
					visible = stripper.Push(ev.Text)
				}
				if visible != "" {
					writeChunk(map[string]any{"content": visible}, nil)
				}
			}
			return nil
		})
		if err == nil {
			lastErr = nil
			break
		}
		lastErr = err
		if !errors.Is(err, ErrUserMessageTooLarge) && ctx.Err() == nil {
			s.accounts.ReportFailure(ctx, acct.ID, err)
		}
		log.Printf("chat %s attempt=%d/%d account=%s failed error=%v",
			id, attempt, maxAttempts, accountLogLabel(acct), err)
		if errors.Is(err, ErrUserMessageTooLarge) {
			break
		}
		if resume && !started {
			resetToFresh()
			log.Printf("chat %s session resume failed; retrying with full transcript", id)
			continue
		}
		if started || ctx.Err() != nil {
			if started {
				log.Printf("chat %s stream already started; not retrying", id)
			}
			break
		}
		// Nothing reached the client yet; try the next account in rotation.
	}
	if lastErr != nil {
		conv.reset()
		if !started {
			status, code := http.StatusBadGateway, "upstream_error"
			switch {
			case errors.Is(lastErr, accounts.ErrNoAccounts):
				status, code = http.StatusUnauthorized, "upstream_session_unavailable"
			case errors.Is(lastErr, ErrUserMessageTooLarge):
				status, code = http.StatusBadRequest, "request_too_large"
			}
			s.logChatDone(req.Stream, id, startedAt, in, usedAccount, attempts, "failed", "", res.Usage, 0, lastErr)
			writeOpenAIError(w, status, code, lastErr.Error())
			return
		}
		s.logChatDone(req.Stream, id, startedAt, in, usedAccount, attempts, "failed", "", res.Usage, 0, lastErr)
		writeStreamError(lastErr.Error())
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
		return
	}

	var tr toolTurnResult
	if bridge.Active {
		finishTurn := func(r streamParseResult) {
			if r.Text != "" {
				visible := stripper.Push(r.Text)
				if visible != "" {
					streamedText.WriteString(visible)
					writeChunk(map[string]any{"content": visible}, nil)
				}
			}
			if len(r.Calls) > 0 {
				acceptStreamCalls(r.Calls)
			}
			if r.Dropped != "" && streamedDropped == "" {
				streamedDropped, streamedDroppedName = r.Dropped, r.DroppedName
			}
		}
		if parser != nil {
			finishTurn(parser.End())
		}
		if tail := stripper.End(); tail != "" {
			streamedText.WriteString(tail)
			writeChunk(map[string]any{"content": tail}, nil)
		}
		nativeUsed := false
		if len(streamedReplies) == 0 {
			nativeReplies := bridge.repliesFromNative(res.ToolCalls)
			for _, reply := range nativeReplies {
				if !bridge.Parallel && len(streamedReplies) >= 1 {
					break
				}
				streamedReplies = append(streamedReplies, reply)
				emitToolCallChunk(len(streamedReplies)-1, reply)
			}
			nativeUsed = len(streamedReplies) > 0
		}
		if streamedDropped != "" && len(streamedReplies) == 0 && !hasVisibleText(streamedText.String()) {
			reply := ToolCallReply{
				ID:   "call_" + strings.ReplaceAll(uuid(), "-", ""),
				Name: invalidToolCallName,
				Arguments: argsJSONString(map[string]any{
					"tool":   streamedDroppedName,
					"reason": streamedDropped,
				}),
			}
			streamedReplies = append(streamedReplies, reply)
			emitToolCallChunk(len(streamedReplies)-1, reply)
		}
		if len(streamedArgErrors) > 3 {
			streamedArgErrors = streamedArgErrors[:3]
		}
		tr = toolTurnResult{
			OutText:     streamedText.String(),
			OutTools:    replyToolCalls(streamedReplies),
			Replies:     append([]ToolCallReply(nil), streamedReplies...),
			ArgErrors:   append([]string(nil), streamedArgErrors...),
			Dropped:     streamedDropped,
			DroppedName: streamedDroppedName,
			NativeUsed:  nativeUsed,
		}
	} else {
		if stripper != nil {
			if tail := stripper.End(); tail != "" {
				writeChunk(map[string]any{"content": tail}, nil)
			}
		}
		tr = resolveToolTurn(bridge, res)
	}
	if !hasVisibleText(tr.OutText) && len(tr.OutTools) == 0 {
		conv.reset()
		errEmpty := fmt.Errorf("upstream returned no visible text or tool calls (completion_tokens=%d)", res.Usage.CompletionTokens)
		s.logChatDone(req.Stream, id, startedAt, in, usedAccount, attempts, "empty", "", res.Usage, 0, errEmpty)
		writeStreamError(errEmpty.Error())
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		flusher.Flush()
		return
	}
	s.commitConversation(conv, req.Messages, res, usedAccount.ID, baseInstructions, bridge, tr, fullSpecSent, resume, deltaHadToolResults)
	finish := "stop"
	if len(tr.OutTools) > 0 {
		finish = "tool_calls"
	}
	writeChunk(map[string]any{}, finish)
	s.logChatDone(req.Stream, id, startedAt, in, usedAccount, attempts, "ok", finish, res.Usage, len(tr.OutTools), nil)
	if req.StreamOptions != nil && req.StreamOptions.IncludeUsage {
		writePayload(map[string]any{
			"id":      id,
			"object":  "chat.completion.chunk",
			"created": created,
			"model":   model,
			"choices": []any{},
			"usage":   usageMap(res.Usage),
		})
	}
	_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	flusher.Flush()
}

// commitConversation records the successful turn so the next request can
// reuse the upstream thread and its tool state.
func (s *Server) commitConversation(conv *conversation, msgs []Message, res ChatResult, accountID int64, baseInstructions string, bridge *ToolBridge, tr toolTurnResult, fullSpecSent, resume, deltaHadToolResults bool) {
	if !s.cfg.SessionReuse || res.ThreadID == "" {
		return
	}
	conv.threadID = res.ThreadID
	conv.accountID = accountID
	conv.messages = append([]Message(nil), msgs...)
	conv.systemPrompt = baseInstructions
	if bridge != nil && bridge.Active {
		known := conv.toolNames
		if known == nil {
			known = make(map[string]bool, len(bridge.Definitions))
		}
		for _, d := range bridge.Definitions {
			known[d.Name] = true
		}
		conv.toolNames = known
		conv.toolConvention = bridge.Convention
		if fullSpecSent {
			conv.specTurns = 0
		} else {
			conv.specTurns++
		}
		conv.argErrors = append([]string(nil), tr.ArgErrors...)
		if tr.Dropped != "" {
			conv.droppedReason = tr.Dropped
			conv.droppedName = tr.DroppedName
		} else {
			conv.droppedReason = ""
			conv.droppedName = ""
		}
		if tr.NativeUsed {
			conv.salvageCalls = append([]ToolCallReply(nil), tr.Replies...)
		} else {
			conv.salvageCalls = nil
		}
		// Reactive re-anchor: the client answered tool calls yet the model
		// responded in plain text (no new call), which is how smaller models
		// drift away from the convention as the spec scrolls out of context.
		if resume && deltaHadToolResults && len(tr.OutTools) == 0 && s.cfg.ToolSpecReanchorTurns > 0 {
			conv.specTurns = s.cfg.ToolSpecReanchorTurns
		}
	} else {
		conv.argErrors = nil
		conv.droppedReason = ""
		conv.droppedName = ""
		conv.salvageCalls = nil
	}
}

// effortForRequest resolves the per-turn thinking effort from
// X-Magpie-Effort, reasoning_effort or thinking_effort, mapping the common
// spellings to Quick's levels and falling back to the configured default.
func effortForRequest(header string, req *ChatRequest, fallback string) string {
	raw := strings.TrimSpace(header)
	if raw == "" {
		raw = strings.TrimSpace(req.ReasoningEffort)
	}
	if raw == "" {
		raw = strings.TrimSpace(req.ThinkingEffort)
	}
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "off", "low", "medium", "high", "max":
		return v
	case "none":
		return "off"
	case "minimal":
		return "low"
	case "med":
		return "medium"
	case "xhigh":
		return "max"
	case "enabled", "true":
		return "high"
	case "disabled", "false":
		return "off"
	case "":
		return strings.ToLower(strings.TrimSpace(fallback))
	default:
		return strings.ToLower(strings.TrimSpace(fallback))
	}
}

// accountLogLabel identifies an account in request logs without exposing
// tokens. Format: id:provider:email.
func accountLogLabel(a *store.Account) string {
	if a == nil {
		return "none"
	}
	name := strings.TrimSpace(a.Email)
	if name == "" {
		name = strings.TrimSpace(a.DisplayName)
	}
	if name == "" {
		name = "-"
	}
	return fmt.Sprintf("%d:%s:%s", a.ID, a.Provider, name)
}

// logChatDone emits one completion line per chat request with the outcome,
// selected account, mapped model, token usage, finish reason, and error, and
// keeps the same summary in memory for the management UI.
func (s *Server) logChatDone(stream bool, id string, startedAt time.Time, in ChatInput, acct *store.Account, attempts int, status, finish string, u Usage, toolCalls int, err error) {
	elapsed := time.Since(startedAt).Round(time.Millisecond)
	if finish == "" {
		finish = "-"
	}
	line := fmt.Sprintf("chat %s done status=%s account=%s model=%s attempts=%d elapsed=%s tokens{prompt=%d completion=%d total=%d cache_read=%d cache_write=%d} finish=%s tool_calls=%d",
		id, status, accountLogLabel(acct), in.Model, attempts, elapsed,
		u.PromptTokens, u.CompletionTokens, u.TotalTokens, u.CacheReadTokens, u.CacheWriteTokens, finish, toolCalls)
	errText := ""
	if err != nil {
		errText = err.Error()
		log.Printf("%s error=%v", line, err)
	} else {
		log.Print(line)
	}
	record := ChatRecord{
		ID:               id,
		Time:             startedAt,
		Model:            in.Model,
		Status:           status,
		Account:          accountLogLabel(acct),
		Attempts:         attempts,
		ElapsedMS:        elapsed.Milliseconds(),
		Stream:           stream,
		PromptChars:      len(in.Prompt),
		SystemChars:      len(in.SystemPrompt),
		PromptTokens:     u.PromptTokens,
		CompletionTokens: u.CompletionTokens,
		TotalTokens:      u.TotalTokens,
		CacheReadTokens:  u.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens,
		Finish:           finish,
		ToolCalls:        toolCalls,
		Error:            errText,
	}
	s.records.add(record)
}

func (s *Server) maxAttempts(ctx context.Context) int {
	n, err := s.accounts.EnabledCount(ctx)
	if err != nil || n < 1 {
		return 1
	}
	max := s.cfg.MaxAttempts
	if max < 1 {
		max = 1
	}
	if n < max {
		return n
	}
	return max
}

func (s *Server) mapModel(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	m = strings.TrimPrefix(m, "quickwork/")
	m = strings.TrimPrefix(m, "qw-")
	switch m {
	case "smart", "fast", "balanced", "auto":
		return m
	case "":
		return s.cfg.DefaultModel
	default:
		log.Printf("unknown model %q, using %s", model, s.cfg.DefaultModel)
		return s.cfg.DefaultModel
	}
}

func usageMap(u Usage) map[string]any {
	completion := u.CompletionTokens
	prompt := u.PromptTokens
	if prompt == 0 {
		if u.TotalTokens > 0 && u.TotalTokens >= completion {
			prompt = u.TotalTokens - completion
		} else {
			prompt = u.CacheReadTokens + u.CacheWriteTokens
		}
	}
	total := prompt + completion
	if total == 0 && u.TotalTokens > 0 {
		total = u.TotalTokens
	}
	m := map[string]any{
		"prompt_tokens":     prompt,
		"completion_tokens": completion,
		"total_tokens":      total,
	}
	if u.CacheReadTokens > 0 {
		m["prompt_tokens_details"] = map[string]any{"cached_tokens": u.CacheReadTokens}
	}
	if u.CostUSD > 0 {
		m["cost"] = u.CostUSD
	}
	if u.ContextWindow > 0 {
		m["context_window"] = u.ContextWindow
	}
	if u.ResolvedModel != "" {
		m["resolved_model_id"] = u.ResolvedModel
	}
	return m
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeOpenAIError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{
			"message": message,
			"type":    code,
			"code":    code,
		},
	})
}
