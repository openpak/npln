// SPDX-License-Identifier: AGPL-3.0-only
package connectivity

import (
	"crypto/subtle"
	"encoding/json"
	"net/http"
	"os"
	"sync/atomic"
)

// The per-title process can confirm credential issuance, not TURN usage.
var issued, local, failed atomic.Uint64

func RecordICE(shared, success bool) {
	if !success {
		failed.Add(1)
	} else if shared {
		issued.Add(1)
	} else {
		local.Add(1)
	}
}
func Diagnostics(title string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := os.Getenv("NPLN_DIAGNOSTICS_KEY")
		if len(key) < 32 || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+key)) != 1 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(map[string]any{"title": title, "transport": "ice", "counters": map[string]uint64{"ice_shared": issued.Load(), "ice_local": local.Load(), "ice_failed": failed.Load()}})
	}
}
