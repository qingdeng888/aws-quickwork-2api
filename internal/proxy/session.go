package proxy

import (
	"fmt"
	"net/url"
	"strings"

	"quickwork-openai/internal/config"
	"quickwork-openai/internal/store"
)

// Session is the runtime view of one upstream account used by the WebSocket
// transport.
type Session struct {
	JWT              string
	WSHost           string
	WSPath           string
	TenantURL        string
	Provider         string
	ActorARN         string
	Surface          string
	OutpostID        string
	WorkingSessionID string
	Channel          string
	// Proxy is the outbound proxy for this account; nil connects directly.
	Proxy *url.URL
}

func (s *Session) jwt() string {
	if s == nil {
		return ""
	}
	return s.JWT
}

// SessionFromAccount merges an account with server-side handshake defaults.
func SessionFromAccount(a *store.Account, cfg *config.Config) *Session {
	surface := cfg.Surface
	if surface == "" {
		surface = "QUICK_WORK_DESKTOP_WINDOWS"
	}
	outpost := strings.TrimSpace(cfg.OutpostID)
	if outpost == "" && cfg.StableDeviceID {
		outpost = strings.TrimSpace(a.DeviceID)
	}
	working := strings.TrimSpace(cfg.WorkingSessionID)
	if working == "" {
		// The desktop opens each WebSocket with its own working session id.
		working = uuid()
	}
	channel := strings.ToLower(strings.TrimSpace(a.BuildStage))
	if channel == "" {
		channel = strings.ToLower(strings.TrimSpace(cfg.OAuth.BuildStage))
	}
	if channel == "" {
		channel = "prod"
	}
	return &Session{
		JWT:              a.JWT(),
		WSHost:           a.WSHost,
		WSPath:           a.WSPath,
		TenantURL:        a.TenantURL,
		Provider:         a.Provider,
		ActorARN:         a.ActorARN,
		Surface:          surface,
		OutpostID:        outpost,
		WorkingSessionID: working,
		Channel:          channel,
	}
}

func (s *Session) validate() error {
	if strings.TrimSpace(s.JWT) == "" {
		return fmt.Errorf("account has no jwt/id_token")
	}
	if strings.TrimSpace(s.WSHost) == "" {
		return fmt.Errorf("account has no ws_host")
	}
	return nil
}
