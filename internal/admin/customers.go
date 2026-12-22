package admin

import (
	"net/http"
	"strings"
	"unicode/utf8"

	"api-gateway/internal/store"
)

const maxNameLen = 200

type customerJSON struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Plan      string `json:"plan"`
	PerMinute int64  `json:"per_minute"`
	PerMonth  int64  `json:"per_month"`
}

func toJSON(c store.Customer) customerJSON {
	return customerJSON{ID: c.ID, Name: c.Name, Plan: c.Plan.ID, PerMinute: c.Plan.PerMinute, PerMonth: c.Plan.PerMonth}
}

// createCustomer handles POST /admin/customers {"name": "...", "plan": "free"}.
func (a *api) createCustomer(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
		Plan string `json:"plan"`
	}
	if !decode(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" || utf8.RuneCountInString(req.Name) > maxNameLen {
		writeError(w, http.StatusBadRequest, "name must be 1 to 200 characters")
		return
	}
	if req.Plan == "" {
		writeError(w, http.StatusBadRequest, "plan is required")
		return
	}
	c, err := a.store.CreateCustomer(r.Context(), req.Name, req.Plan)
	if err != nil {
		a.storeError(w, err)
		return
	}
	a.log.Info("customer created", "customer_id", c.ID, "plan", c.Plan.ID)
	writeJSON(w, http.StatusCreated, toJSON(c))
}
