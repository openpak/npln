package splatoon3

import (
	"net/http"

	"github.com/openpak/npln/titles/splatoon-3/npln"
	stardew "github.com/openpak/npln/titles/stardew-valley/npln"
)

func festParticipants(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id := r.PathValue("id")
	parts, unlinked, ok := npln.Fests.Participants(id, stardew.BaasOf)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "fest not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"game":         "s3",
		"fest_id":      id,
		"namespace":    "switch",
		"participants": parts,
		"unlinked":     unlinked,
	})
}
