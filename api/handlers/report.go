package handlers

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/grishalr/courier-social/internal/reports"
)

// ReportHandlers take concerns sent from the app's "Report a concern"
// screen.
type ReportHandlers struct {
	store *reports.Store
	// onReport is told of each saved report (the admins get a push).
	onReport func(reports.Report)
}

func NewReportHandlers(store *reports.Store, onReport func(reports.Report)) *ReportHandlers {
	return &ReportHandlers{store: store, onReport: onReport}
}

// POST /report {category, subject, text}
func (h *ReportHandlers) Submit(w http.ResponseWriter, r *http.Request) {
	did := AuthedDID(r)
	if did == "" {
		httpError(w, http.StatusUnauthorized, "authentication required")
		return
	}
	var rep reports.Report
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&rep); err != nil {
		httpError(w, http.StatusBadRequest, "invalid report")
		return
	}
	rep.DID = did
	switch err := h.store.Save(r.Context(), &rep); {
	case err == nil:
	case errors.Is(err, reports.ErrLimit):
		httpError(w, http.StatusTooManyRequests, err.Error())
		return
	case errors.Is(err, reports.ErrCategory), errors.Is(err, reports.ErrEmpty), errors.Is(err, reports.ErrTooLong):
		httpError(w, http.StatusBadRequest, err.Error())
		return
	default:
		log.Printf("report from %s: %v", did, err)
		httpError(w, http.StatusInternalServerError, "failed to send report")
		return
	}
	log.Printf("report %s from %s: %s", rep.ID, did, rep.Category)
	if h.onReport != nil {
		h.onReport(rep)
	}
	jsonResp(w, http.StatusOK, map[string]string{"status": "received", "id": rep.ID})
}
