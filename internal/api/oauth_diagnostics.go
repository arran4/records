package api

import (
	"log/slog"
	"net/http"
	"strings"
)

// logOAuthDiagnostics logs only fixed route enums, response status and the
// presence of protocol inputs. Never log request paths, values or bodies here.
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
	s.logStage(r, slog.LevelInfo, "oauth.diagnostics",
		"endpoint", endpoint,
		"method", r.Method,
		"status", status,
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
