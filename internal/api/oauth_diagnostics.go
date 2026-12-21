package api

import (
	"log/slog"
	"mime"
	"net/http"
	"strings"
)

func classifyContentType(raw string) (mediaType string, hasParams bool) {
	if strings.TrimSpace(raw) == "" {
		return "none", false
	}
	mt, params, err := mime.ParseMediaType(raw)
	if err != nil {
		return "invalid", strings.Contains(raw, ";")
	}
	hasParams = len(params) > 0
	switch mt {
	case "application/json", "application/x-www-form-urlencoded", "multipart/form-data", "text/plain":
		return mt, hasParams
	default:
		return "other", hasParams
	}
}

func classifyAccept(values []string) (acceptJSON, acceptSSE bool) {
	for _, value := range values {
		for _, raw := range strings.Split(value, ",") {
			token := strings.TrimSpace(raw)
			base, _, _ := strings.Cut(token, ";")
			switch strings.ToLower(strings.TrimSpace(base)) {
			case "application/json", "application/*":
				acceptJSON = true
			case "text/event-stream", "text/*":
				acceptSSE = true
			case "*/*":
				acceptJSON = true
				acceptSSE = true
			}
		}
	}
	return acceptJSON, acceptSSE
}

func classifyMCPProtocolVersion(raw string) string {
	switch strings.TrimSpace(raw) {
	case "":
		return "none"
	case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25", "2026-07-28":
		return strings.TrimSpace(raw)
	default:
		return "other"
	}
}

func classifyTransportRejection(r *http.Request, endpoint string, status int, acceptJSON, acceptSSE bool) string {
	switch {
	case status < 400:
		return "ok"
	case status == http.StatusUnauthorized:
		return "unauthenticated"
	case status == http.StatusForbidden:
		return "forbidden_or_cross_origin"
	case status == http.StatusNotFound:
		return "not_found"
	case status == http.StatusMethodNotAllowed:
		return "method_not_allowed"
	case status == http.StatusRequestEntityTooLarge:
		return "payload_too_large"
	case status == http.StatusUnsupportedMediaType:
		return "unsupported_media_type"
	case status == http.StatusTooManyRequests:
		return "rate_limited"
	case status >= 500:
		return "server_error"
	case status == http.StatusBadRequest && endpoint == "mcp":
		if (r.Method == http.MethodGet || r.Method == http.MethodDelete) && r.Header.Get("Mcp-Session-Id") == "" {
			return "bad_request_missing_session"
		}
		if (r.Method == http.MethodPost && (!acceptJSON || !acceptSSE)) || (r.Method == http.MethodGet && !acceptSSE) {
			return "bad_request_accept"
		}
		return "bad_request"
	default:
		return "bad_request"
	}
}

// logOAuthDiagnostics logs only fixed route enums, bounded transport classifications,
// response status, and the presence of protocol inputs. Never log request paths, values,
// untrusted header parameters, or bodies here.
func (s *Server) logOAuthDiagnostics(r *http.Request, response http.Header, status int) {
	if !s.cfg.OAuthDiagnostics {
		return
	}
	var endpoint string
	switch r.URL.Path {
	case "/mcp":
		endpoint = "mcp"
	case "/.well-known/oauth-authorization-server":
		endpoint = "authorization_server_metadata"
	case "/.well-known/openid-configuration":
		endpoint = "openid_configuration"
	case "/.well-known/oauth-protected-resource", "/.well-known/oauth-protected-resource/mcp":
		endpoint = "protected_resource_metadata"
	case "/oauth/login":
		endpoint = "login"
	case "/oauth/authorize":
		endpoint = "authorize"
	case "/oauth/token":
		endpoint = "token"
	case "/oauth/register":
		endpoint = "registration"
	case "/oauth/revoke":
		endpoint = "revoke"
	default:
		return
	}

	query := r.URL.Query()
	form := r.PostForm // Only if the handler already parsed it; don't consume the body.
	ctMedia, ctHasParams := classifyContentType(r.Header.Get("Content-Type"))
	acceptJSON, acceptSSE := classifyAccept(r.Header.Values("Accept"))
	protoVer := classifyMCPProtocolVersion(r.Header.Get("MCP-Protocol-Version"))
	rejection := classifyTransportRejection(r, endpoint, status, acceptJSON, acceptSSE)

	s.logStage(r, slog.LevelInfo, "oauth.diagnostics",
		"endpoint", endpoint,
		"method", r.Method,
		"status", status,
		"rejection_reason", rejection,
		"content_type_media", ctMedia,
		"content_type_has_params", ctHasParams,
		"accept_json", acceptJSON,
		"accept_sse", acceptSSE,
		"mcp_protocol_version", protoVer,
		"oauth_configured", s.cfg.PublicURL != "",
		"dcr_allowed", s.cfg.PublicURL != "" && s.cfg.OAuthAllowDCR,
		"authorization_present", r.Header.Get("Authorization") != "",
		"redirect_uri_present", query.Has("redirect_uri") || form.Has("redirect_uri"),
		"pkce_challenge_present", query.Has("code_challenge") || form.Has("code_challenge"),
		"pkce_verifier_present", form.Has("code_verifier"),
		"scope_present", query.Has("scope") || form.Has("scope"),
		"resource_present", query.Has("resource") || form.Has("resource"),
		"resource_in_query", query.Has("resource"),
		"resource_in_form", form.Has("resource"),
		"has_mcp_session_header", r.Header.Get("Mcp-Session-Id") != "",
		"has_mcp_protocol_header", r.Header.Get("MCP-Protocol-Version") != "",
		"metadata_challenge", strings.Contains(response.Get("WWW-Authenticate"), "resource_metadata="))
}
