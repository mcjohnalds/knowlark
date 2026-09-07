package knowlark

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/google/uuid"
)

type startEvent struct {
	ID string `json:"id"`
	At int64  `json:"at"`
}

func (s *siteServer) handleStartEvent(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Origin") != s.baseURL {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	var event startEvent
	r.Body = http.MaxBytesReader(w, r.Body, 1024)
	if err := json.NewDecoder(r.Body).Decode(&event); err != nil {
		http.Error(w, "invalid event", http.StatusBadRequest)
		return
	}
	if _, err := uuid.Parse(event.ID); err != nil {
		http.Error(w, "invalid event", http.StatusBadRequest)
		return
	}
	at := time.UnixMilli(event.At)
	now := s.clock.Now()
	if at.Before(now.Add(-24*time.Hour)) || at.After(now.Add(time.Minute)) {
		http.Error(w, "invalid event", http.StatusBadRequest)
		return
	}
	addLog(r.Context(), "start_event_id", event.ID)
	if err := s.sendStartEvent(r, event); err != nil {
		addLog(r.Context(), "error", err.Error())
		http.Error(w, "event failed", http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
