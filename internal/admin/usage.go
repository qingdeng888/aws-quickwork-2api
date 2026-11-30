package admin

import (
	"context"
	"net/http"
	"strconv"

	"quickwork-openai/internal/accounts"
)

// Usage endpoints expose the optional per-account usage and quota snapshots.
// The data is display-only; it never influences routing.

func (s *Server) handleAccountUsageRefresh(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid_request", "account id must be a positive integer")
		return
	}
	quota, err := s.accounts.RefreshUsage(r.Context(), id)
	if err != nil {
		writeUsageError(w, err)
		return
	}
	s.logger.Printf("account %d usage refreshed", id)
	writeJSON(w, http.StatusOK, map[string]any{"quota": quota})
}

func (s *Server) handleAccountsUsageRefresh(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), s.cfg.RequestTimeout.Duration())
	defer cancel()
	results, err := s.accounts.RefreshAllUsage(ctx)
	if err != nil {
		writeUsageError(w, err)
		return
	}
	okCount := 0
	for _, result := range results {
		if result.OK {
			okCount++
		}
	}
	s.logger.Printf("usage sync: %d ok, %d failed", okCount, len(results)-okCount)
	writeJSON(w, http.StatusOK, map[string]any{
		"results": results,
		"ok":      okCount,
		"failed":  len(results) - okCount,
	})
}

func writeUsageError(w http.ResponseWriter, err error) {
	code := accounts.UsageErrorCode(err)
	status := http.StatusBadGateway
	message := "could not synchronize official account usage; the last successful snapshot is preserved"
	switch code {
	case "usage_busy":
		status = http.StatusConflict
		message = "account usage synchronization is already running"
	case "usage_unavailable":
		status = http.StatusServiceUnavailable
		message = "official account usage is not available for this account or provider"
	case "usage_unauthorized":
		message = "official account usage authorization failed; sign in to this account again"
	}
	writeError(w, status, code, message)
}
