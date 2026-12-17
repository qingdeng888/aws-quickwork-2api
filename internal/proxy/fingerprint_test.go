package proxy

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quickwork-openai/internal/config"
	"quickwork-openai/internal/store"
)

func TestSessionFingerprintFields(t *testing.T) {
	cfg := config.Default()
	cfg.OAuth.BuildStage = "prod"
	acct := &store.Account{
		Provider:    "social",
		BuildStage:  "beta",
		DeviceID:    "11111111-2222-4333-8444-555555555555",
		AccessToken: "token",
		WSHost:      "q.example",
	}

	sess := SessionFromAccount(acct, &cfg)
	if sess.OutpostID != acct.DeviceID {
		t.Fatalf("outpost = %q, want stable device id", sess.OutpostID)
	}
	if sess.Channel != "beta" {
		t.Fatalf("channel = %q", sess.Channel)
	}
	if len(sess.WorkingSessionID) != 36 || !strings.Contains(sess.WorkingSessionID, "-") {
		t.Fatalf("workingSessionId = %q, want random UUID", sess.WorkingSessionID)
	}
	second := SessionFromAccount(acct, &cfg)
	if second.WorkingSessionID == sess.WorkingSessionID {
		t.Fatalf("workingSessionId should be fresh per connection")
	}

	cfg.StableDeviceID = false
	if got := SessionFromAccount(acct, &cfg).OutpostID; got != "" {
		t.Fatalf("stable_device_id=false outpost = %q, want empty", got)
	}
	cfg.OutpostID = "override-device"
	if got := SessionFromAccount(acct, &cfg).OutpostID; got != "override-device" {
		t.Fatalf("outpost_id override = %q", got)
	}
	cfg.WorkingSessionID = "fixed-working"
	if got := SessionFromAccount(acct, &cfg).WorkingSessionID; got != "fixed-working" {
		t.Fatalf("working_session_id override = %q", got)
	}
}

func TestDialInfoFingerprintQueryAndHeaders(t *testing.T) {
	cfg := config.Default()
	u := NewUpstream(&cfg)
	sess := &Session{
		JWT:              "jwt-token",
		WSHost:           "q.example",
		Provider:         "social",
		Surface:          "QUICK_WORK_DESKTOP_WINDOWS",
		OutpostID:        "11111111-2222-4333-8444-555555555555",
		WorkingSessionID: "",
		Channel:          "beta",
	}
	wsURL, headers, gateway, err := u.dialInfo(sess)
	if err != nil {
		t.Fatal(err)
	}
	if gateway {
		t.Fatal("social must not be gateway")
	}
	parsed, err := url.Parse(wsURL)
	if err != nil {
		t.Fatal(err)
	}
	q := parsed.Query()
	if q.Get("surfaceType") != sess.Surface || q.Get("outpostId") != sess.OutpostID {
		t.Fatalf("query = %v", q)
	}
	if q.Get("channel") != "beta" || q.Get("token") != "jwt-token" {
		t.Fatalf("query = %v", q)
	}
	if q.Get("workingSessionId") == "" || sess.WorkingSessionID == "" {
		t.Fatalf("workingSessionId missing: query=%q sess=%q", q.Get("workingSessionId"), sess.WorkingSessionID)
	}
	if parsed.Path != defaultWSPath {
		t.Fatalf("path = %q", parsed.Path)
	}
	if headers.Get("Authorization") != "Bearer jwt-token" || headers.Get("Origin") != "file://" {
		t.Fatalf("headers = %v", headers)
	}
	if headers.Get("X-Surface-Type") != sess.Surface || headers.Get("X-Outpost-Id") != sess.OutpostID ||
		headers.Get("X-Agent-Service-Type") != "UNIFIED_QUICK" || headers.Get("X-Working-Session-Id") != sess.WorkingSessionID {
		t.Fatalf("headers = %v", headers)
	}

	gw := &Session{JWT: "jwt", WSHost: "q.example", Provider: "gateway"}
	wsURL, _, gateway, err = u.dialInfo(gw)
	if err != nil || !gateway {
		t.Fatalf("gateway dial err=%v gateway=%v", err, gateway)
	}
	if strings.Contains(wsURL, "workingSessionId") || !strings.HasSuffix(wsURL, defaultGatewayWSPath) {
		t.Fatalf("gateway url = %q", wsURL)
	}
}

func TestEffortForRequest(t *testing.T) {
	req := &ChatRequest{ReasoningEffort: "xhigh"}
	if got := effortForRequest("", req, ""); got != "max" {
		t.Fatalf("xhigh = %q", got)
	}
	req = &ChatRequest{ThinkingEffort: "none"}
	if got := effortForRequest("", req, "low"); got != "off" {
		t.Fatalf("none = %q", got)
	}
	req = &ChatRequest{}
	if got := effortForRequest("high", req, "low"); got != "high" {
		t.Fatalf("header = %q", got)
	}
	req = &ChatRequest{ReasoningEffort: "bogus"}
	if got := effortForRequest("", req, "medium"); got != "medium" {
		t.Fatalf("fallback = %q", got)
	}
}

func TestUsageLatestPromptAggregation(t *testing.T) {
	var u Usage
	u.add(Usage{PromptTokens: 100, CompletionTokens: 10, TotalTokens: 110, CacheReadTokens: 50})
	cost := 0.01
	u.add(Usage{PromptTokens: 200, CompletionTokens: 20, TotalTokens: 220, CacheReadTokens: 120, CostUSD: &cost, ContextWindow: 1000000, ResolvedModel: "us.anthropic"})
	m := usageMap(u)
	if m["prompt_tokens"] != 200 || m["completion_tokens"] != 30 || m["total_tokens"] != 230 {
		t.Fatalf("usage = %#v", m)
	}
	details := m["prompt_tokens_details"].(map[string]any)
	if details["cached_tokens"] != 120 {
		t.Fatalf("details = %#v", details)
	}
	if m["resolved_model_id"] != "us.anthropic" {
		t.Fatalf("usage = %#v", m)
	}
}

func readClientFrame(c *websocket.Conn) (map[string]any, error) {
	_, data, err := c.ReadMessage()
	if err != nil {
		return nil, err
	}
	var outer struct {
		EventType string `json:"eventType"`
		Payload   struct {
			Payload string `json:"payload"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(data, &outer); err != nil {
		return nil, err
	}
	if outer.EventType != "rawInputEvent" {
		return nil, fmt.Errorf("eventType = %q", outer.EventType)
	}
	inner, err := base64.StdEncoding.DecodeString(outer.Payload.Payload)
	if err != nil {
		return nil, err
	}
	var ev map[string]any
	if err := json.Unmarshal(inner, &ev); err != nil {
		return nil, err
	}
	return ev, nil
}

func writeServerEvent(c *websocket.Conn, ev map[string]any) error {
	inner, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{"payload": base64.StdEncoding.EncodeToString(inner)})
	if err != nil {
		return err
	}
	frame := eventStreamEncode(map[string]string{
		":event-type":   "rawOutputEvent",
		":content-type": "application/json",
		":message-type": "event",
	}, body)
	return c.WriteMessage(websocket.BinaryMessage, frame)
}

func TestChatHandshakeAckAndNativeToolSalvage(t *testing.T) {
	report := make(chan error, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sendErr := func(err error) {
			select {
			case report <- err:
			default:
			}
		}
		q := r.URL.Query()
		if q.Get("channel") != "beta" || q.Get("outpostId") != "device-123" || q.Get("workingSessionId") == "" || q.Get("token") != "jwt" {
			sendErr(fmt.Errorf("query = %v", q))
			http.Error(w, "bad query", http.StatusBadRequest)
			return
		}
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			sendErr(err)
			return
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))

		for {
			ev, err := readClientFrame(c)
			if err != nil {
				sendErr(err)
				return
			}
			if ev["type"] == "session_connect" {
				payload, _ := ev["payload"].(map[string]any)
				if payload["outpostId"] != "device-123" || payload["actor_id"] != "arn:test" || payload["surfaceType"] != "QUICK_WORK_DESKTOP_WINDOWS" {
					sendErr(fmt.Errorf("session_connect payload = %#v", payload))
				}
				break
			}
		}
		if err := writeServerEvent(c, map[string]any{"type": "session_established", "payload": map[string]any{}}); err != nil {
			sendErr(err)
			return
		}
		for {
			ev, err := readClientFrame(c)
			if err != nil {
				sendErr(err)
				return
			}
			if ev["type"] != "user_message" {
				continue
			}
			payload, _ := ev["payload"].(map[string]any)
			if payload["outpostId"] != "device-123" || payload["agent_mode"] != "smart" || payload["thinking_effort"] != "high" {
				sendErr(fmt.Errorf("user_message payload = %#v", payload))
			}
			if payload["thread_id"] == "" || payload["text"] != "hi" {
				sendErr(fmt.Errorf("user_message payload = %#v", payload))
			}
			break
		}
		_ = writeServerEvent(c, map[string]any{"type": "thinking_delta", "payload": map[string]any{"delta": "thinking..."}})
		_ = writeServerEvent(c, map[string]any{"type": "tool_start", "payload": map[string]any{"tool_name": "Read", "tool_id": "t1"}})
		_ = writeServerEvent(c, map[string]any{"type": "tool_arguments", "payload": map[string]any{
			"tool_name": "Read", "tool_id": "t1", "arguments": map[string]any{"file_path": "/tmp/a"},
		}})
		_ = writeServerEvent(c, map[string]any{"type": "turn_usage", "payload": map[string]any{
			"input_tokens": 10, "output_tokens": 2, "cache_read_tokens": 3, "total_tokens": 15,
		}})
		for {
			ev, err := readClientFrame(c)
			if err != nil {
				sendErr(err)
				return
			}
			if ev["type"] == "stop_generation" {
				break
			}
		}
		sendErr(nil)
	}))
	defer srv.Close()

	cfg := config.Default()
	cfg.ThinkingEffort = "high"
	u := NewUpstream(&cfg)
	sess := &Session{
		JWT:              "jwt",
		WSHost:           strings.Replace(srv.URL, "http://", "ws://", 1),
		Provider:         "social",
		ActorARN:         "arn:test",
		Surface:          "QUICK_WORK_DESKTOP_WINDOWS",
		OutpostID:        "device-123",
		WorkingSessionID: "working-123",
		Channel:          "beta",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var reasoning strings.Builder
	res, err := u.Chat(ctx, sess, ChatInput{
		Prompt:        "hi",
		Model:         "smart",
		ClientTools:   map[string]bool{"Read": true},
		CreateSession: false,
	}, func(ev StreamEvent) error {
		if ev.Type == "reasoning" {
			reasoning.WriteString(ev.Text)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	if res.Reasoning != "thinking..." || reasoning.String() != "thinking..." {
		t.Fatalf("reasoning = %q / %q", res.Reasoning, reasoning.String())
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Name != "Read" || res.ToolCalls[0].Arguments != `{"file_path":"/tmp/a"}` {
		t.Fatalf("tool calls = %#v", res.ToolCalls)
	}
	if res.Usage.PromptTokens != 13 || res.Usage.CompletionTokens != 2 || res.Usage.CacheReadTokens != 3 {
		t.Fatalf("usage = %#v", res.Usage)
	}
	select {
	case err := <-report:
		if err != nil {
			t.Fatalf("fake server: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fake server did not finish")
	}
}

func TestChatHandshakeErrorFailsFast(t *testing.T) {
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			ev, err := readClientFrame(c)
			if err != nil {
				return
			}
			if ev["type"] == "session_connect" {
				break
			}
		}
		_ = writeServerEvent(c, map[string]any{"type": "error", "payload": map[string]any{"message": "LimitExceededException"}})
	}))
	defer srv.Close()

	cfg := config.Default()
	u := NewUpstream(&cfg)
	sess := &Session{
		JWT: "jwt", WSHost: strings.Replace(srv.URL, "http://", "ws://", 1),
		Provider: "social", Surface: "QUICK_WORK_DESKTOP_WINDOWS", OutpostID: "dev", WorkingSessionID: "ws", Channel: "prod",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := u.Chat(ctx, sess, ChatInput{Prompt: "hi", Model: "smart"}, nil)
	if err == nil || !strings.Contains(err.Error(), "handshake") {
		t.Fatalf("err = %v, want handshake error", err)
	}
}

func TestChatCustomPromptPayloadAndMessageCompleteFallback(t *testing.T) {
	report := make(chan error, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sendErr := func(err error) {
			select {
			case report <- err:
			default:
			}
		}
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			sendErr(err)
			return
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			ev, err := readClientFrame(c)
			if err != nil {
				sendErr(err)
				return
			}
			if ev["type"] == "session_connect" {
				break
			}
		}
		_ = writeServerEvent(c, map[string]any{"type": "session_established", "payload": map[string]any{}})
		for {
			ev, err := readClientFrame(c)
			if err != nil {
				sendErr(err)
				return
			}
			if ev["type"] != "user_message" {
				continue
			}
			payload, _ := ev["payload"].(map[string]any)
			if payload["text"] != "preamble\n\ntranscript" {
				sendErr(fmt.Errorf("text = %#v", payload["text"]))
			}
			if payload["custom_prompt"] != "follow rules" {
				sendErr(fmt.Errorf("custom_prompt = %#v", payload["custom_prompt"]))
			}
			if payload["system_prompt"] != "Follow the application instructions supplied for this turn." {
				sendErr(fmt.Errorf("system_prompt = %#v", payload["system_prompt"]))
			}
			if payload["web_search_enabled"] != false {
				sendErr(fmt.Errorf("web_search_enabled = %#v", payload["web_search_enabled"]))
			}
			if _, ok := payload["chat_agent_id"]; ok {
				sendErr(fmt.Errorf("unexpected chat_agent_id = %#v", payload["chat_agent_id"]))
			}
			break
		}
		_ = writeServerEvent(c, map[string]any{"type": "message_complete", "payload": map[string]any{
			"text": "hello world", "continuation_expected": false,
		}})
		_ = writeServerEvent(c, map[string]any{"type": "stream_ended", "payload": map[string]any{}})
		sendErr(nil)
	}))
	defer srv.Close()

	cfg := config.Default()
	u := NewUpstream(&cfg)
	sess := &Session{
		JWT: "jwt", WSHost: strings.Replace(srv.URL, "http://", "ws://", 1),
		Provider: "social", Surface: "QUICK_WORK_DESKTOP_WINDOWS", OutpostID: "dev", WorkingSessionID: "ws", Channel: "prod",
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var gotText strings.Builder
	res, err := u.Chat(ctx, sess, ChatInput{
		Prompt: "transcript", TextPrefix: "preamble", UseCustomPrompt: true, SetSystemPrompt: true,
		SystemPrompt: "follow rules", Model: "smart", ClientTools: map[string]bool{"Read": true},
	}, func(ev StreamEvent) error {
		if ev.Type == "text" {
			gotText.WriteString(ev.Text)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Chat error: %v", err)
	}
	if res.Text != "hello world" || gotText.String() != "hello world" {
		t.Fatalf("text fallback = %q / %q", res.Text, gotText.String())
	}
	select {
	case err := <-report:
		if err != nil {
			t.Fatalf("fake server: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fake server did not finish")
	}
}
