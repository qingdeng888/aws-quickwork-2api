package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"quickwork-openai/internal/accounts"
	"quickwork-openai/internal/config"
	"quickwork-openai/internal/store"
)

func TestStreamingToolCallEndToEnd(t *testing.T) {
	report := make(chan error, 1)
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
			if payload["text"] != "hello" {
				sendErr(fmt.Errorf("text = %#v, want plain transcript", payload["text"]))
			}
			cp, _ := payload["custom_prompt"].(string)
			if !strings.Contains(cp, "need_tool") {
				sendErr(fmt.Errorf("custom_prompt missing honest JSON convention: %q", cp))
			}
			if payload["system_prompt"] != "Follow the application instructions supplied for this turn." {
				sendErr(fmt.Errorf("system_prompt = %#v", payload["system_prompt"]))
			}
			break
		}
		reply := "Hello\n```json\n{\"status\":\"need_tool\",\"calls\":[{\"name\":\"Read\",\"input\":{\"file_path\":\"/a\"}}]}\n```"
		for i := 0; i < len(reply); i += 11 {
			end := i + 11
			if end > len(reply) {
				end = len(reply)
			}
			if err := writeServerEvent(c, map[string]any{"type": "text_delta", "payload": map[string]any{"delta": reply[i:end]}}); err != nil {
				sendErr(err)
				return
			}
		}
		_ = writeServerEvent(c, map[string]any{"type": "stream_ended", "payload": map[string]any{}})
		sendErr(nil)
	}))
	defer fake.Close()

	cfg := config.Default()
	cfg.SessionReuse = true
	cfg.RequestTimeout = config.Duration(10 * time.Second)
	cfg.InstructionChannel = "custom_prompt"
	cfg.ToolConvention = "json"
	st, err := store.Open(filepath.Join(t.TempDir(), "quickwork.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	acct := &store.Account{
		Email: "e2e@example.com", Provider: "social", BuildStage: "prod",
		TenantURL: "https://tenant.example", WSHost: strings.Replace(fake.URL, "http://", "ws://", 1),
		AccessToken: "token", DeviceID: "device-e2e", ExpiresAt: time.Now().Add(time.Hour).Unix(),
	}
	if err := st.Save(context.Background(), acct); err != nil {
		t.Fatal(err)
	}
	srv := NewServer(&cfg, accounts.New(st, &cfg))
	proxySrv := httptest.NewServer(srv.Handler())
	defer proxySrv.Close()

	body := map[string]any{
		"model":    "smart",
		"stream":   true,
		"tools":    []any{map[string]any{"type": "function", "function": map[string]any{"name": "Read", "parameters": map[string]any{"type": "object", "properties": map[string]any{"file_path": map[string]any{"type": "string"}}, "required": []any{"file_path"}}}}},
		"messages": []any{map[string]any{"role": "user", "content": "hello"}},
	}
	raw, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(resp.Body)
		t.Fatalf("status %d: %s", resp.StatusCode, data)
	}
	sse, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	out := string(sse)
	for _, want := range []string{`"content":"Hello`, `"name":"Read"`, `"arguments":"{\"file_path\":\"/a\"}"`, `"finish_reason":"tool_calls"`, "data: [DONE]"} {
		if !strings.Contains(out, want) {
			t.Fatalf("SSE missing %q:\n%s", want, out)
		}
	}
	select {
	case err := <-report:
		if err != nil {
			t.Fatalf("fake upstream: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("fake upstream did not finish")
	}
}
