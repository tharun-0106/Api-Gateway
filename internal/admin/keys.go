package admin

import (
	"net/http"

	"api-gateway/internal/apikey"
)

// createKey handles POST /admin/customers/{id}/keys. The response is the only
// time the key is ever shown: only its hash is stored, and it is never logged.
func (a *api) createKey(w http.ResponseWriter, r *http.Request) {
	customerID := r.PathValue("id")
	key, hash := apikey.Generate()
	id, err := a.store.CreateKey(r.Context(), customerID, hash)
	if err != nil {
		a.storeError(w, err)
		return
	}
	a.log.Info("API key created", "customer_id", customerID, "key_id", id)
	writeJSON(w, http.StatusCreated, struct {
		ID         string `json:"id"`
		CustomerID string `json:"customer_id"`
		Key        string `json:"key"`
	}{id, customerID, key})
}

// revokeKey handles POST /admin/keys/{id}/revoke. Gateways stop accepting the
// key once their cached lookup expires, within AUTH_CACHE_TTL. Revoking twice
// is not an error.
func (a *api) revokeKey(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := a.store.RevokeKey(r.Context(), id); err != nil {
		a.storeError(w, err)
		return
	}
	a.log.Info("API key revoked", "key_id", id)
	w.WriteHeader(http.StatusNoContent)
}
