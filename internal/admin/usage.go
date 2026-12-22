package admin

import (
	"net/http"
	"time"

	"api-gateway/internal/store"
)

// usage handles GET /admin/customers/{id}/usage?period=2027-01. The period
// defaults to the current UTC month. "used" is the billing record in Postgres:
// the sum of every gateway's last written total.
func (a *api) usage(w http.ResponseWriter, r *http.Request) {
	period := r.URL.Query().Get("period")
	if period == "" {
		period = store.PeriodOf(a.clk.Now())
	} else if !validPeriod(period) {
		writeError(w, http.StatusBadRequest, "period must be a month such as 2027-01")
		return
	}
	c, err := a.store.Customer(r.Context(), r.PathValue("id"))
	if err != nil {
		a.storeError(w, err)
		return
	}
	used, err := a.store.Usage(r.Context(), c.ID, period)
	if err != nil {
		a.storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, struct {
		CustomerID string `json:"customer_id"`
		Period     string `json:"period"`
		Plan       string `json:"plan"`
		Used       int64  `json:"used"`
		Limit      int64  `json:"limit"`
	}{c.ID, period, c.Plan.ID, used, c.Plan.PerMonth})
}

// validPeriod accepts exactly YYYY-MM. Formatting back must give the same
// text, which rules out forms that parse but are not canonical.
func validPeriod(p string) bool {
	t, err := time.Parse("2006-01", p)
	return err == nil && t.Format("2006-01") == p
}
