package web

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/eidonix-ai/autobot/internal/store"
)

func (s *Server) mcpEndpointURL(r *http.Request) string {
	if base := strings.TrimRight(s.siteAddress(), "/"); base != "" {
		return base + "/mcp"
	}
	scheme := "https"
	if r.TLS == nil && !strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "http"
	}
	if r.Host != "" {
		return scheme + "://" + r.Host + "/mcp"
	}
	return "/mcp"
}

func mcpConfigSnippet(endpoint, rawToken string) string {
	return fmt.Sprintf(`{
  "mcpServers": {
    "autobot": {
      "url": %q,
      "headers": {
        "Authorization": "Bearer %s"
      }
    }
  }
}`, endpoint, rawToken)
}

func (s *Server) createAPIToken(w http.ResponseWriter, r *http.Request) {
	f := r.PostForm
	scope := strings.TrimSpace(f.Get("scope"))
	if scope == "" {
		scope = store.TokenScopeDraft
	}
	var wsID int64
	if raw := strings.TrimSpace(f.Get("workspace_id")); raw != "" && raw != "0" {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			s.accountPage(w, r, http.StatusBadRequest, map[string]any{"Error": "Choose a valid workspace.", "Form": f})
			return
		}
		wsID = id
	}
	var ttlDays int
	if raw := strings.TrimSpace(f.Get("ttl_days")); raw != "" && raw != "0" {
		d, err := strconv.Atoi(raw)
		if err != nil {
			s.accountPage(w, r, http.StatusBadRequest, map[string]any{"Error": "Expiration must be a whole number of days.", "Form": f})
			return
		}
		ttlDays = d
	}
	tok, raw, err := s.st.CreateAPIToken(me(r), f.Get("name"), scope, wsID, ttlDays)
	if msg, ok := inputError(err); ok {
		s.accountPage(w, r, http.StatusBadRequest, map[string]any{"Error": msg, "Form": f})
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	s.accountPage(w, r, http.StatusOK, map[string]any{
		"Notice":         "Token created. Copy it now — it will not be shown again.",
		"CreatedToken":   raw,
		"CreatedMeta":    tok,
		"CreatedSnippet": mcpConfigSnippet(s.mcpEndpointURL(r), raw),
	})
}

func (s *Server) revokeAPIToken(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	if err := s.st.RevokeAPIToken(me(r).ID, id); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(w, err)
		return
	}
	http.Redirect(w, r, "/account?revoked=1", http.StatusSeeOther)
}
