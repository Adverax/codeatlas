package auth

import (
	"encoding/json"
	"net/http"
)

// Stable machine-readable error codes returned in the JSON error envelope. They
// are part of the API error contract so clients can branch on them without
// parsing human-readable messages.
const (
	codeUnauthorized = "unauthorized"
	codeForbidden    = "forbidden"
)

// errorEnvelope is the structured JSON error body returned on the 401/403 paths.
// Shape: {"error":{"code":"unauthorized","message":"..."}}.
type errorEnvelope struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// writeError emits a structured JSON error. The message is a fixed, generic
// string per status — it never includes token contents or the underlying
// validation reason, so failures cannot leak secret material (NFR-005).
func writeError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	// Signal to clients/proxies that authentication is required at the perimeter.
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", "Bearer")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorEnvelope{Error: errorDetail{Code: code, Message: message}})
}

// WriteUnauthorized writes a 401 with the standard envelope. Exported so context
// handlers can reuse the same contract for their own authentication failures.
func WriteUnauthorized(w http.ResponseWriter) {
	writeError(w, http.StatusUnauthorized, codeUnauthorized, "authentication required")
}

// WriteForbidden writes a 403 with the standard envelope. Exported so context
// handlers can reuse the same contract when the FR-019 filter denies access.
func WriteForbidden(w http.ResponseWriter) {
	writeError(w, http.StatusForbidden, codeForbidden, "insufficient permission")
}
