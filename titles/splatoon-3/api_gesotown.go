package splatoon3

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strconv"
	"strings"

	"github.com/openpak/npln/titles/splatoon-3/npln"
)

func gesoTownAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		nxKey := strings.TrimSpace(os.Getenv("NX_INTERNAL_KEY"))
		adminKey := strings.TrimSpace(os.Getenv("NPLN_FEST_ADMIN_KEY"))
		if nxKey == "" && adminKey == "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return
		}
		got := r.Header.Get("X-Internal-Key")
		ok := (nxKey != "" && keyEqual(got, nxKey)) || (adminKey != "" && keyEqual(got, adminKey))
		if !ok {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

func parseGesoTownPID(w http.ResponseWriter, r *http.Request) (uint64, bool) {
	raw := strings.TrimSpace(r.PathValue("pid"))
	pid, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || pid == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid pid"})
		return 0, false
	}
	return pid, true
}

func writeGesoTownErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, npln.ErrBadGesoTownOrder):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	case errors.Is(err, npln.ErrGesoTownIdentity):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
	}
}

func getGesoTown(w http.ResponseWriter, r *http.Request) {
	pid, ok := parseGesoTownPID(w, r)
	if !ok {
		return
	}
	st, err := npln.GetGesoTownOrder(pid)
	if err != nil {
		writeGesoTownErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func putGesoTown(w http.ResponseWriter, r *http.Request) {
	pid, ok := parseGesoTownPID(w, r)
	if !ok {
		return
	}
	var ord npln.GesoTownOrder
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	if err := dec.Decode(&ord); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "bad json: " + err.Error()})
		return
	}
	st, err := npln.PutGesoTownOrder(pid, ord)
	if err != nil {
		writeGesoTownErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func deleteGesoTown(w http.ResponseWriter, r *http.Request) {
	pid, ok := parseGesoTownPID(w, r)
	if !ok {
		return
	}
	st, err := npln.DeleteGesoTownOrder(pid)
	if err != nil {
		writeGesoTownErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, st)
}
