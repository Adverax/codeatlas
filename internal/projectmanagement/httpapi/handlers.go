// Package httpapi exposes the CTX-001 command endpoints over HTTP, mounted on the
// auth-gated /api/ subtree (ADR-0012). The verified principal is read from the
// request context (auth.FromContext) and the FR-019 ownership/role filter is
// applied per endpoint before the application service is invoked.
//
// The contract is defined first in api/openapi.yaml; these handlers implement it.
package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/adverax/codeatlas/internal/platform/auth"
	pm "github.com/adverax/codeatlas/internal/projectmanagement"
)

// Mount registers the CTX-001 routes on mux. It is mounted under the gateway, so
// every request already carries a verified principal.
func Mount(mux *http.ServeMux, svc *pm.Service) {
	h := &handlers{svc: svc}
	mux.HandleFunc("POST /api/projects", h.createProject)
	mux.HandleFunc("POST /api/projects/{id}/repository", h.connectRepository)
	mux.HandleFunc("POST /api/projects/{id}/exclusions", h.configureExclusions)
	mux.HandleFunc("PUT /api/projects/{id}/llm-policy", h.configureLLMPolicy)
	mux.HandleFunc("POST /api/projects/{id}/reindex", h.triggerReindex)
}

type handlers struct {
	svc *pm.Service
}

// --- request/response bodies ---

type createProjectRequest struct {
	Name           string `json:"name"`
	OrganizationID string `json:"organization_id"`
}

type createProjectResponse struct {
	ProjectID string `json:"project_id"`
	Status    string `json:"status"`
}

type connectRepositoryRequest struct {
	RepositoryURL string `json:"repository_url"`
	Token         string `json:"token"`
	Branch        string `json:"branch"`
}

type configureExclusionsRequest struct {
	Patterns []string `json:"patterns"`
}

type configureLLMPolicyRequest struct {
	PolicyValue string `json:"policy_value"`
}

type statusResponse struct {
	Status string `json:"status"`
}

type errorResponse struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// --- handlers ---

// createProject handles CMD-001. Creation is not project-scoped, so the
// permission gate is the principal's role: a viewer cannot create a project
// (AC-004). The owner and organization come from the verified principal.
func (h *handlers) createProject(w http.ResponseWriter, r *http.Request) {
	p, ok := auth.FromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !p.Role.AtLeast(auth.RoleMember) {
		writeError(w, http.StatusForbidden, "forbidden", "project-creation permission required")
		return
	}
	var req createProjectRequest
	if !decode(w, r, &req) {
		return
	}
	org := req.OrganizationID
	if org == "" {
		org = p.OrganizationID
	}
	out, err := h.svc.CreateProject(r.Context(), pm.CreateProjectInput{
		Name:           req.Name,
		OrganizationID: org,
		OwnerUserID:    p.UserID,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, createProjectResponse{ProjectID: out.ID, Status: string(out.Status)})
}

// connectRepository handles CMD-002. Returns 202 Accepted: ingestion starts
// asynchronously off the RepositoryConnected event (ADR-0006, POL-001).
func (h *handlers) connectRepository(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if !authorize(w, r, projectID, auth.RoleMember) {
		return
	}
	var req connectRepositoryRequest
	if !decode(w, r, &req) {
		return
	}
	err := h.svc.ConnectRepository(r.Context(), pm.ConnectRepositoryInput{
		ProjectID:     projectID,
		RepositoryURL: req.RepositoryURL,
		Token:         req.Token,
		Branch:        req.Branch,
	})
	if err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, statusResponse{Status: "accepted"})
}

// configureExclusions handles CMD-003.
func (h *handlers) configureExclusions(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if !authorize(w, r, projectID, auth.RoleMember) {
		return
	}
	var req configureExclusionsRequest
	if !decode(w, r, &req) {
		return
	}
	if err := h.svc.ConfigureExclusionRules(r.Context(), projectID, req.Patterns); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, statusResponse{Status: "configured"})
}

// configureLLMPolicy handles CMD-005. Changing the LLM data policy requires admin
// (owner) role (AC-060).
func (h *handlers) configureLLMPolicy(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if !authorize(w, r, projectID, auth.RoleOwner) {
		return
	}
	var req configureLLMPolicyRequest
	if !decode(w, r, &req) {
		return
	}
	if err := h.svc.ConfigureLLMDataPolicy(r.Context(), projectID, req.PolicyValue); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, statusResponse{Status: "configured"})
}

// triggerReindex handles CMD-004. Returns 202 Accepted (POL-002).
func (h *handlers) triggerReindex(w http.ResponseWriter, r *http.Request) {
	projectID := r.PathValue("id")
	if !authorize(w, r, projectID, auth.RoleMember) {
		return
	}
	p, _ := auth.FromContext(r.Context())
	if err := h.svc.TriggerReindex(r.Context(), projectID, p.UserID); err != nil {
		writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, statusResponse{Status: "accepted"})
}

// --- helpers ---

// authorize enforces the FR-019 project ownership/role filter. It writes the
// appropriate 401/403 response and returns false when access is denied.
func authorize(w http.ResponseWriter, r *http.Request, projectID string, min auth.Role) bool {
	p, ok := auth.FromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return false
	}
	if err := auth.Authorize(*p, projectID, min); err != nil {
		writeError(w, http.StatusForbidden, "forbidden", "insufficient permission for this project")
		return false
	}
	return true
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "malformed request body")
		return false
	}
	return true
}

func writeServiceError(w http.ResponseWriter, err error) {
	if errors.Is(err, auth.ErrForbidden) {
		writeError(w, http.StatusForbidden, "forbidden", "insufficient permission")
		return
	}
	if e, ok := pm.AsError(err); ok {
		writeError(w, e.Status, e.Code, e.Message)
		return
	}
	writeError(w, http.StatusInternalServerError, "internal_error", "internal error")
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorResponse{Code: code, Message: message})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
