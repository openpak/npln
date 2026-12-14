package splatoon3

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/openpak/npln/titles/splatoon-3/npln"
	stardew "github.com/openpak/npln/titles/stardew-valley/npln"
)

func serveEvents(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "public, max-age=30")
	_ = json.NewEncoder(w).Encode(npln.Events.View(time.Now().UTC()))
}

func decodeEventEnvelope(w http.ResponseWriter, r *http.Request) (npln.EventEnvelope, bool) {
	var env npln.EventEnvelope
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	if err := dec.Decode(&env); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json: " + err.Error()})
		return env, false
	}
	return env, true
}

func validateEvent(w http.ResponseWriter, r *http.Request) {
	env, ok := decodeEventEnvelope(w, r)
	if !ok {
		return
	}
	if err := npln.Events.ValidateEnvelope(env); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "event": env})
}

func upsertEvent(w http.ResponseWriter, r *http.Request) {
	env, ok := decodeEventEnvelope(w, r)
	if !ok {
		return
	}
	view, err := npln.Events.Upsert(env)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, npln.ErrBadEvent) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "event": view})
}

func deleteEvent(w http.ResponseWriter, r *http.Request) {
	kind := r.PathValue("kind")
	id := r.PathValue("id")
	removed, err := npln.Events.Delete(kind, id)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, npln.ErrBadEvent) {
			status = http.StatusBadRequest
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	if !removed {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"deleted": true})
}

func eventParticipants(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	kind := r.PathValue("kind")
	id := r.PathValue("id")
	parts, unlinked, ok := npln.Events.Participants(kind, id, stardew.BaasOf)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "event not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"game":         "s3",
		"kind":         kind,
		"event_id":     id,
		"namespace":    "switch",
		"participants": parts,
		"unlinked":     unlinked,
	})
}
