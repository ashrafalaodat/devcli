package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"devctx.local/devctx/internal/model"
	"devctx.local/devctx/internal/scheduler"
	"devctx.local/devctx/internal/store"
)

func scheduledResponse(w http.ResponseWriter, err error, code int, value any) {
	switch {
	case err == nil:
		write(w, code, value)
	case errors.Is(err, store.ErrForbidden):
		fail(w, http.StatusForbidden, "only the booking owner or an administrator can cancel this reservation")
	case errors.Is(err, store.ErrNotFound):
		fail(w, http.StatusNotFound, "scheduled booking was not found")
	case errors.Is(err, store.ErrConflict), errors.Is(err, store.ErrKey), errors.Is(err, store.ErrBookingLimit), errors.Is(err, scheduler.ErrUnavailable):
		fail(w, http.StatusConflict, err.Error())
	default:
		fail(w, http.StatusServiceUnavailable, "scheduled booking service unavailable; try again")
	}
}

func (s *Server) scheduledBookings(w http.ResponseWriter, r *http.Request) {
	value, err := s.Store.ScheduledBookings(r.Context())
	scheduledResponse(w, err, http.StatusOK, value)
}

func (s *Server) createScheduledBooking(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Cluster  json.RawMessage `json:"cluster"`
		Selector json.RawMessage `json:"selector"`
		StartsAt time.Time       `json:"starts_at"`
		EndsAt   time.Time       `json:"ends_at"`
		Timezone string          `json:"timezone"`
	}
	if err := decode(w, r, &request); err != nil {
		fail(w, http.StatusBadRequest, "valid schedule JSON with offset-aware starts_at and ends_at timestamps is required")
		return
	}
	body := model.ScheduleRequest{StartsAt: request.StartsAt, EndsAt: request.EndsAt, Timezone: request.Timezone}
	if request.Cluster != nil && (bytes.Equal(bytes.TrimSpace(request.Cluster), []byte("null")) || json.Unmarshal(request.Cluster, &body.Cluster) != nil) {
		fail(w, http.StatusBadRequest, "cluster must be a string when provided")
		return
	}
	if request.Selector != nil {
		var err error
		body.Selector, err = decodeClusterLabels(request.Selector)
		if err != nil {
			fail(w, http.StatusBadRequest, "selector must be a JSON object with unique keys and string values")
			return
		}
	}
	body.Cluster = strings.TrimSpace(body.Cluster)
	if err := model.ValidateScheduleRequest(body); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if strings.TrimSpace(key) == "" || len(key) > 128 {
		fail(w, http.StatusBadRequest, "Idempotency-Key required (max 128 bytes)")
		return
	}
	value, created, err := s.Store.CreateScheduledBooking(r.Context(), user(r), body, key)
	code := http.StatusOK
	if created {
		code = http.StatusCreated
	}
	scheduledResponse(w, err, code, value)
}

func (s *Server) cancelScheduledBooking(w http.ResponseWriter, r *http.Request) {
	var body *struct {
		Reason string `json:"reason"`
	}
	if err := decode(w, r, &body); err != nil || body == nil || !safeID.MatchString(r.PathValue("id")) || len(body.Reason) > 1000 {
		fail(w, http.StatusBadRequest, "valid scheduled booking ID and cancellation JSON required; reason is at most 1000 bytes")
		return
	}
	reason := strings.TrimSpace(body.Reason)
	if user(r).Admin && reason == "" {
		fail(w, http.StatusBadRequest, "an audit reason is required for administrator cancellation")
		return
	}
	err := s.Store.CancelScheduledBooking(r.Context(), user(r), r.PathValue("id"), reason)
	scheduledResponse(w, err, http.StatusOK, map[string]string{"status": "scheduled booking cancelled; Kubernetes workloads remain"})
}
