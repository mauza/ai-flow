package server

import (
	"net/http"
	"time"

	"github.com/mauza/ai-flow/internal/app"
)

// fleetEvidence is what a fleet-evidence schedule appends to its task, for people.
func (s *Server) fleetEvidence(w http.ResponseWriter, r *http.Request) {
	window := 7 * 24 * time.Hour
	if q := r.URL.Query().Get("window"); q != "" {
		var err error
		if window, err = app.ParseWindow(q); err != nil {
			writeErr(w, 400, err.Error())
			return
		}
	}
	md, err := s.app.FleetEvidence(r.Context(), window)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
	w.Write([]byte(md))
}
