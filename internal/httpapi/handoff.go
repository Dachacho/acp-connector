package httpapi

import (
	"net/http"

	"github.com/Dachacho/acp-connector/internal/store"
)

// handleHandoffPreview serves GET /api/threads/{id}/handoff?provider=p: the
// exact <context_handoff> block p would receive if a prompt were sent now,
// plus kept/dropped counts. It is read-only.
func (s *Server) handleHandoffPreview(w http.ResponseWriter, r *http.Request) {
	thread, err := s.store.GetThread(r.PathValue("id"))
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	providerName := firstNonEmpty(r.URL.Query().Get("provider"), thread.ActiveProvider)
	if !s.knownProvider(providerName) {
		writeError(w, http.StatusBadRequest, "unknown provider: "+providerName)
		return
	}
	report, err := s.store.PreviewDeltaHandoff(thread.ID, providerName, store.DefaultHandoffChars)
	if err != nil {
		writeStoreError(w, err, "thread not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"provider":       providerName,
		"activeProvider": thread.ActiveProvider,
		"handoff":        report,
	})
}
