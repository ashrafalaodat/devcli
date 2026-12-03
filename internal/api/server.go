package api

import (
	"context"
	"devctl.local/devctl/internal/kube"
	"devctl.local/devctl/internal/model"
	"devctl.local/devctl/internal/scheduler"
	"devctl.local/devctl/internal/store"
	"devctl.local/devctl/internal/webhook"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
)

type Authenticator interface {
	Verify(context.Context, string) (model.Identity, error)
}
type Server struct {
	Store                  *store.Store
	Auth                   Authenticator
	Vault                  *kube.Vault
	PublicURL              string
	GatewayCAData          []byte
	GatewayRecheckInterval time.Duration
	WebhookPolicy          webhook.Policy
}
type identityKey struct{}

func user(r *http.Request) model.Identity { return r.Context().Value(identityKey{}).(model.Identity) }
func write(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, code int, msg string) {
	write(w, code, map[string]string{"error": msg})
}
func decode(w http.ResponseWriter, r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if e := d.Decode(v); e != nil {
		return e
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("one JSON document required")
	}
	return nil
}
func respond(w http.ResponseWriter, e error, v any) {
	if e != nil {
		switch {
		case errors.Is(e, store.ErrNotFound):
			fail(w, 404, "not found")
		case errors.Is(e, store.ErrForbidden):
			fail(w, 403, "not permitted for this identity")
		case errors.Is(e, scheduler.ErrUnavailable), errors.Is(e, store.ErrKey), errors.Is(e, store.ErrConflict), errors.Is(e, store.ErrBookingLimit), errors.Is(e, store.ErrNoPrimary):
			fail(w, 409, e.Error())
		default:
			fail(w, 409, e.Error())
		}
		return
	}
	write(w, 200, v)
}
func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { write(w, 200, map[string]string{"status": "ok"}) })
	m.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if e := s.Store.Pool.Ping(r.Context()); e != nil {
			fail(w, 503, "database unavailable")
			return
		}
		write(w, 200, map[string]string{"status": "ready"})
	})
	m.HandleFunc("GET /v1/whoami", func(w http.ResponseWriter, r *http.Request) {
		u := user(r)
		if e := s.Store.Audit(r.Context(), u.Key(), "identity", u.Key(), "authenticated application identity"); e != nil {
			fail(w, 503, "audit unavailable")
			return
		}
		write(w, 200, u)
	})
	m.HandleFunc("GET /v1/profile", s.profile)
	m.HandleFunc("GET /v1/connection", s.connection)
	m.HandleFunc("POST /v1/primary", s.selectPrimary)
	m.HandleFunc("GET /v1/access", s.access)
	m.HandleFunc("POST /v1/access/heartbeat", s.heartbeat)
	m.HandleFunc("POST /v1/activity", s.activity)
	m.HandleFunc("/v1/auto/", func(w http.ResponseWriter, r *http.Request) {
		fail(w, http.StatusGone, "automatic booking bindings were removed; book explicitly and use your primary cluster")
	})
	m.HandleFunc("GET /v1/clusters", func(w http.ResponseWriter, r *http.Request) {
		cs, _, e := s.Store.Snapshot(r.Context())
		respond(w, e, cs)
	})
	m.HandleFunc("GET /v1/sessions", func(w http.ResponseWriter, r *http.Request) {
		_, ss, e := s.Store.Snapshot(r.Context())
		respond(w, e, ss)
	})
	m.HandleFunc("GET /v1/sessions/{id}", s.get)
	m.HandleFunc("POST /v1/sessions", s.book)
	m.HandleFunc("GET /v1/scheduled-bookings", s.scheduledBookings)
	m.HandleFunc("POST /v1/scheduled-bookings", s.createScheduledBooking)
	m.HandleFunc("POST /v1/scheduled-bookings/{id}/cancel", s.cancelScheduledBooking)
	m.HandleFunc("POST /v1/sessions/{id}/stop", func(w http.ResponseWriter, r *http.Request) {
		e := s.Store.Stop(r.Context(), user(r), r.PathValue("id"), "holder ended booking; gateway requests denied; workloads retained", false)
		if errors.Is(e, store.ErrForbidden) {
			fail(w, http.StatusForbidden, "only the original session owner can stop this booking; check devctl whoami and your profile, or ask an administrator to release it")
			return
		}
		respond(w, e, map[string]string{"status": "released"})
	})
	m.HandleFunc("POST /v1/sessions/{id}/share", s.share)
	m.HandleFunc("POST /v1/sessions/{id}/renew", func(w http.ResponseWriter, r *http.Request) {
		fail(w, http.StatusGone, "manual renewal was removed; cluster activity extends the administrator-configured inactivity deadline")
	})
	m.HandleFunc("GET /v1/sessions/{id}/connection", func(w http.ResponseWriter, r *http.Request) {
		fail(w, http.StatusGone, "per-booking connection metadata was removed; use /v1/connection")
	})
	m.HandleFunc("GET /v1/sessions/{id}/kubeconfig", func(w http.ResponseWriter, r *http.Request) {
		fail(w, http.StatusGone, "raw kubeconfig delivery removed; use devctl kubeconfig for gateway configuration")
	})
	m.HandleFunc("POST /v1/logout", func(w http.ResponseWriter, r *http.Request) {
		e := s.Store.Logout(r.Context(), user(r))
		respond(w, e, map[string]string{"status": "all your active bookings released; future scheduled reservations and personal access tokens preserved"})
	})
	m.HandleFunc("POST /v1/pats", s.createPAT)
	m.HandleFunc("GET /v1/pats", s.listPATs)
	m.HandleFunc("GET /v1/pats/{id}", s.getPAT)
	m.HandleFunc("PATCH /v1/pats/{id}", s.updatePAT)
	m.HandleFunc("DELETE /v1/pats/{id}", s.revokePAT)
	m.HandleFunc("GET /v1/admin/audit", s.auditEvents)
	m.HandleFunc("GET /v1/admin/webhooks", s.webhooks)
	m.HandleFunc("POST /v1/admin/webhooks", s.saveWebhook)
	m.HandleFunc("PATCH /v1/admin/webhooks/{id}", s.saveWebhook)
	m.HandleFunc("GET /v1/admin/webhook-deliveries", s.webhookDeliveries)
	m.HandleFunc("POST /v1/admin/webhook-deliveries/{id}/retry", s.webhookRecovery)
	m.HandleFunc("POST /v1/admin/webhook-deliveries/{id}/resolve", s.webhookRecovery)
	m.HandleFunc("POST /v1/webhooks/deliveries/{id}/complete", s.completeWebhook)
	m.HandleFunc("GET /v1/admin/settings", s.settings)
	m.HandleFunc("GET /v1/clusters/{id}/health", s.clusterHealth)
	m.HandleFunc("POST /v1/admin/clusters/{id}/health-check", s.requestHealthCheck)
	m.HandleFunc("PATCH /v1/admin/clusters/{id}/health-profile", s.healthProfile)
	m.HandleFunc("PATCH /v1/admin/settings", s.updateSettings)
	m.HandleFunc("GET /v1/admin/developers", s.developers)
	m.HandleFunc("PATCH /v1/admin/developers/{owner}", s.updateDeveloper)
	m.HandleFunc("POST /v1/admin/clusters", s.register)
	m.HandleFunc("GET /v1/admin/clusters/{id}", s.adminCluster)
	m.HandleFunc("POST /v1/admin/clusters/{id}/kubeconfig", s.adminKubeconfig)
	m.HandleFunc("PATCH /v1/admin/clusters/{id}", s.maintain)
	m.HandleFunc("DELETE /v1/admin/clusters/{id}", s.deregister)
	m.HandleFunc("POST /v1/admin/sessions/{id}/release", s.force)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/k8s/sessions/") || strings.HasPrefix(r.URL.Path, "/k8s/auto/") {
			gatewayStatus(w, http.StatusGone, "Gone", "per-booking gateway URLs were removed; generate one new primary-cluster kubeconfig")
			return
		}
		if r.URL.Path == "/k8s" || strings.HasPrefix(r.URL.Path, "/k8s/") {
			s.gateway(w, r)
			return
		}
		// Bound control-plane body reads/writes; gateway streams bypass these deadlines.
		controller := http.NewResponseController(w)
		_ = controller.SetReadDeadline(time.Now().Add(20 * time.Second))
		_ = controller.SetWriteDeadline(time.Now().Add(20 * time.Second))
		defer func() { _ = controller.SetReadDeadline(time.Time{}); _ = controller.SetWriteDeadline(time.Time{}) }()
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		r = r.WithContext(ctx)
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			m.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/webhooks/deliveries/") && strings.HasSuffix(r.URL.Path, "/complete") {
			m.ServeHTTP(w, r)
			return
		}
		header := r.Header.Get("Authorization")
		if !strings.HasPrefix(header, "Bearer ") {
			fail(w, 401, "Bearer access token required")
			return
		}
		u, e := s.Auth.Verify(r.Context(), strings.TrimPrefix(header, "Bearer "))
		if e != nil {
			slog.Warn("authentication rejected", "reason", e.Error())
			fail(w, 401, "invalid token or user not approved")
			return
		}
		if e = s.Store.ObserveIdentity(r.Context(), u); e != nil {
			fail(w, http.StatusServiceUnavailable, "developer profile unavailable")
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/admin/") && !u.Admin {
			fail(w, 403, "administrator required")
			return
		}
		m.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identityKey{}, u)))
	})
}
func (s *Server) get(w http.ResponseWriter, r *http.Request) {
	cs, ss, e := s.Store.Snapshot(r.Context())
	if e != nil {
		respond(w, e, nil)
		return
	}
	for _, v := range ss {
		if v.ID == r.PathValue("id") {
			for _, c := range cs {
				if c.ID == v.Cluster {
					write(w, 200, map[string]any{"session": v, "cluster": c})
					return
				}
			}
			// Deregistration removes credentials and active registry visibility,
			// while the archived metadata keeps historical bookings readable.
			c, err := s.Store.Cluster(r.Context(), v.Cluster)
			respond(w, err, map[string]any{"session": v, "cluster": c})
			return
		}
	}
	fail(w, 404, "session not found")
}
func (s *Server) book(w http.ResponseWriter, r *http.Request) {
	var b model.Booking
	if e := decode(w, r, &b); e != nil {
		fail(w, 400, "invalid booking JSON")
		return
	}
	key := r.Header.Get("Idempotency-Key")
	if key == "" || len(key) > 128 {
		fail(w, 400, "Idempotency-Key required (max 128 bytes)")
		return
	}
	v, created, e := s.Store.Book(r.Context(), user(r), b, key)
	if e != nil {
		respond(w, e, nil)
		return
	}
	code := 200
	if created {
		code = 201
	}
	write(w, code, v)
}
func (s *Server) share(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Shareable *bool `json:"shareable"`
	}
	if e := decode(w, r, &b); e != nil || b.Shareable == nil {
		fail(w, 400, "shareable boolean required")
		return
	}
	e := s.Store.Share(r.Context(), user(r), r.PathValue("id"), *b.Shareable)
	respond(w, e, map[string]any{"shareable": *b.Shareable})
}

var safeID = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}$`)

func (s *Server) register(w http.ResponseWriter, r *http.Request) {
	var b struct {
		ID              string            `json:"id"`
		Name            string            `json:"name"`
		Labels          map[string]string `json:"labels"`
		Kubeconfig      string            `json:"kubeconfig"`
		MaxParticipants int               `json:"max_participants"`
	}
	if e := decode(w, r, &b); e != nil {
		fail(w, 400, "invalid registration JSON")
		return
	}
	if !safeID.MatchString(b.ID) || b.Name == "" || len(b.Name) > 128 {
		fail(w, 400, "safe cluster ID and display name required")
		return
	}
	if b.MaxParticipants == 0 {
		b.MaxParticipants = 2
	}
	if b.MaxParticipants < 2 || b.MaxParticipants > 10 {
		fail(w, 400, "max_participants must be 2 through 10")
		return
	}
	if err := model.ValidateLabels(b.Labels); err != nil {
		fail(w, http.StatusBadRequest, err.Error())
		return
	}
	if e := kube.Validate([]byte(b.Kubeconfig)); e != nil {
		fail(w, 400, e.Error())
		return
	}
	ciphertext, e := s.Vault.Seal(b.ID, []byte(b.Kubeconfig))
	if e != nil {
		fail(w, 503, "encryption unavailable")
		return
	}
	c := model.Cluster{ID: b.ID, Name: b.Name, Labels: b.Labels, MaxParticipants: b.MaxParticipants}
	e = s.Store.Register(r.Context(), user(r), c, ciphertext)
	respond(w, e, map[string]string{"id": c.ID, "status": "registered"})
}

func (s *Server) deregister(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Reason string `json:"reason"`
	}
	if e := decode(w, r, &b); e != nil || !safeID.MatchString(r.PathValue("id")) || strings.TrimSpace(b.Reason) == "" || len(b.Reason) > 1000 {
		fail(w, http.StatusBadRequest, "a valid cluster ID and an audit reason of 1 through 1000 bytes are required")
		return
	}
	e := s.Store.Deregister(r.Context(), user(r), r.PathValue("id"), strings.TrimSpace(b.Reason))
	respond(w, e, map[string]string{"status": "deregistered; stored kubeconfig removed; booking history and Kubernetes workloads retained"})
}

func (s *Server) force(w http.ResponseWriter, r *http.Request) {
	var b struct {
		Reason string `json:"reason"`
	}
	if e := decode(w, r, &b); e != nil || b.Reason == "" {
		fail(w, 400, "audit reason required")
		return
	}
	e := s.Store.Stop(r.Context(), user(r), r.PathValue("id"), b.Reason, true)
	respond(w, e, map[string]string{"status": "released"})
}
