package server

import (
	"github.com/dal-go/dalgo/access"
	json "github.com/openvaultdb/openvaultdb-go/internal/jsoncompat"
	"net/http"
	"time"

	"github.com/openvaultdb/openvaultdb-go/pkg/auth"
)

// tokenCreateRequest is the body for POST /v1/tokens.
type tokenCreateRequest struct {
	Subject      *access.PrincipalRef `json:"subject,omitempty"`
	Actor        *access.PrincipalRef `json:"actor,omitempty"`
	Label        string               `json:"label"`
	DatabaseID   string               `json:"databaseId"`
	Capabilities []string             `json:"capabilities"`
	ExpiresIn    string               `json:"expiresIn,omitempty"` // Go duration string; omit = never
}

// tokenResponse is the response for POST /v1/tokens (includes secret) and
// individual entries in GET /v1/tokens (secret omitted — Token field is empty).
type tokenResponse struct {
	Subject      *access.PrincipalRef `json:"subject,omitempty"`
	Actor        *access.PrincipalRef `json:"actor,omitempty"`
	ID           string               `json:"id"`
	Token        string               `json:"token,omitempty"` // only in create response
	Label        string               `json:"label,omitempty"`
	DatabaseID   string               `json:"databaseId,omitempty"` // "" = server-level grant
	Capabilities []string             `json:"capabilities"`
	IssuedAt     time.Time            `json:"issuedAt"`
	ExpiresAt    *time.Time           `json:"expiresAt,omitempty"`
	RevokedAt    *time.Time           `json:"revokedAt,omitempty"`
}

func grantToResponse(g *auth.Grant, secret string) tokenResponse {
	caps := make([]string, len(g.Capabilities))
	for i, c := range g.Capabilities {
		caps[i] = c.String()
	}
	r := tokenResponse{Subject: g.Subject, Actor: g.Actor,
		ID:           g.ID,
		Token:        secret,
		Label:        g.Label,
		DatabaseID:   g.DatabaseID,
		Capabilities: caps,
		IssuedAt:     g.IssuedAt,
		RevokedAt:    g.RevokedAt,
	}
	if !g.ExpiresAt.IsZero() {
		r.ExpiresAt = &g.ExpiresAt
	}
	return r
}

var newAuthToken = auth.NewToken

// handleTokensCreate handles POST /v1/tokens (owner only).
func (s *Server) handleTokensCreate(w http.ResponseWriter, r *http.Request) {
	if !s.isOwner(r) {
		writeError(w, http.StatusForbidden, "forbidden", "owner token required")
		return
	}
	var req tokenCreateRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid JSON body: "+err.Error())
		return
	}
	if len(req.Capabilities) == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "at least one capability is required")
		return
	}
	caps := make([]auth.Capability, 0, len(req.Capabilities))
	hasDatabasesCreate := false
	for _, cs := range req.Capabilities {
		c, err := auth.ParseCapability(cs)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		if c.Action == auth.CapDatabasesCreate {
			hasDatabasesCreate = true
		}
		caps = append(caps, c)
	}
	// An empty databaseId means a SERVER-LEVEL grant — allowed only for
	// tokens carrying databases:create (a create-db token cannot name a
	// database that does not exist yet).
	if req.DatabaseID == "" && !hasDatabasesCreate {
		writeError(w, http.StatusBadRequest, "bad_request",
			"databaseId is required unless capabilities include "+auth.CapDatabasesCreate)
		return
	}
	var expiresAt time.Time
	if req.ExpiresIn != "" {
		d, err := time.ParseDuration(req.ExpiresIn)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid expiresIn duration: "+err.Error())
			return
		}
		expiresAt = time.Now().UTC().Add(d)
	}

	token, err := newAuthToken()
	if err != nil {
		s.writeInternalError(w, r, "failed to generate token: "+err.Error(), err)
		return
	}
	g := &auth.Grant{Subject: req.Subject, Actor: req.Actor,
		Label:        req.Label,
		DatabaseID:   req.DatabaseID,
		Capabilities: caps,
		ExpiresAt:    expiresAt,
	}
	if err := g.ValidateIdentity(); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid subject or actor binding")
		return
	}
	if err = s.authCfg.Store.CreateGrant(g, token); err != nil {
		s.writeInternalError(w, r, "failed to persist grant: "+err.Error(), err)
		return
	}
	writeJSON(w, http.StatusCreated, grantToResponse(g, token))
}

// handleTokensList handles GET /v1/tokens (owner only).
func (s *Server) handleTokensList(w http.ResponseWriter, r *http.Request) {
	if !s.isOwner(r) {
		writeError(w, http.StatusForbidden, "forbidden", "owner token required")
		return
	}
	grants := s.authCfg.Store.ListGrants()
	tokens := make([]tokenResponse, len(grants))
	for i, g := range grants {
		tokens[i] = grantToResponse(g, "") // no secret
	}
	writeJSON(w, http.StatusOK, map[string]any{"tokens": tokens})
}

// handleTokensRevoke handles DELETE /v1/tokens/{id} (owner only).
func (s *Server) handleTokensRevoke(w http.ResponseWriter, r *http.Request) {
	if !s.isOwner(r) {
		writeError(w, http.StatusForbidden, "forbidden", "owner token required")
		return
	}
	id := r.PathValue("id")
	g, ok := s.authCfg.Store.RevokeGrant(id)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "token not found: "+id)
		return
	}
	writeJSON(w, http.StatusOK, grantToResponse(g, ""))
}
