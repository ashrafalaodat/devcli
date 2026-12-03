package api_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"devctl.local/devctl/internal/model"
)

func calendarRequest(t *testing.T, g *gatewayTest, method, path, token, body, key string, want int) string {
	t.Helper()
	req, err := http.NewRequest(method, g.frontend.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw := readResponse(t, response)
	if response.StatusCode != want {
		t.Fatalf("calendar %s %s: got%d want%d: %s", method, path, response.StatusCode, want, raw)
	}
	return raw
}

func calendarBody(t *testing.T, cluster string, start, end time.Time) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"cluster": cluster, "starts_at": start, "ends_at": end, "timezone": "Europe/Stockholm"})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestScheduledAPIAuthenticationAndStrictCalendarInput(t *testing.T) {
	var upstream atomic.Int64
	g := newGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { upstream.Add(1) }), false)
	path := "/v1/scheduled-bookings"
	start := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	end := start.Add(time.Hour)
	valid := calendarBody(t, "cluster", start, end)
	for _, token := range []string{"", "invalid"} {
		calendarRequest(t, g, "GET", path, token, "", "", 401)
		calendarRequest(t, g, "POST", path, token, valid, "calendar-key", 401)
		calendarRequest(t, g, "POST", path+"/scheduled-fixture/cancel", token, `{}`, "", 401)
	}
	pat := createPersonal(t, g, "alice")
	calendarRequest(t, g, "GET", path, personalSecret(t, pat), "", "", 401)
	for _, body := range []string{
		``, `{}`, `null`, `{"starts_at":null,"ends_at":null,"timezone":"UTC"}`,
		`{"starts_at":"2026-12-07T09:00:00","ends_at":"2026-12-07T13:00:00","timezone":"Europe/Stockholm"}`,
		`{"starts_at":"broken","ends_at":"2026-12-07T13:00:00Z","timezone":"UTC"}`,
		`{"starts_at":"2026-12-07T13:00:00Z","ends_at":"2026-12-07T09:00:00Z","timezone":"UTC"}`,
		strings.Replace(valid, `"Europe/Stockholm"`, `"Local"`, 1),
		strings.Replace(valid, `"Europe/Stockholm"`, `"Unknown/Zone"`, 1),
		strings.Replace(valid, `"Europe/Stockholm"`, `""`, 1),
		strings.TrimSuffix(valid, "}") + `,"admin":true}`,
		strings.TrimSuffix(valid, "}") + `,"selector":{"bad key":"value"}}`,
		strings.Replace(valid, `"cluster":"cluster"`, `"cluster":null`, 1),
		strings.TrimSuffix(valid, "}") + `,"selector":null}`,
		strings.TrimSuffix(valid, "}") + `,"selector":{"marker":null}}`,
		strings.TrimSuffix(valid, "}") + `,"selector":{"region":"eu","region":"us"}}`,
	} {
		calendarRequest(t, g, "POST", path, "alice", body, "calendar-key", 400)
	}
	calendarRequest(t, g, "POST", path, "alice", valid, "", 400)
	calendarRequest(t, g, "POST", path, "alice", valid, strings.Repeat("k", 129), 400)
	for _, body := range []string{``, `null`, `{"reason":1}`, `{"reason":"valid","admin":true}`} {
		calendarRequest(t, g, "POST", path+"/scheduled-fixture/cancel", "alice", body, "", 400)
	}
	if upstream.Load() != 0 {
		t.Fatal("calendar validation contacted Kubernetes")
	}
}

func TestScheduledAPICreatesListsReplaysAndCancelsOwnedSlots(t *testing.T) {
	var upstream atomic.Int64
	g := newGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { upstream.Add(1) }), false)
	path := "/v1/scheduled-bookings"
	start := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	end := start.Add(time.Hour)
	body := calendarBody(t, "cluster", start, end)
	var scheduled model.ScheduledBooking
	if err := json.Unmarshal([]byte(calendarRequest(t, g, "POST", path, "alice", body, "calendar-key", 201)), &scheduled); err != nil || scheduled.ID == "" || scheduled.Owner != g.alice.Key() || scheduled.State != "SCHEDULED" || scheduled.Cluster != "cluster" || !scheduled.StartsAt.Equal(start) || !scheduled.EndsAt.Equal(end) || scheduled.Timezone != "Europe/Stockholm" {
		t.Fatal("scheduled slot differs", err)
	}
	var replay model.ScheduledBooking
	if err := json.Unmarshal([]byte(calendarRequest(t, g, "POST", path, "alice", body, "calendar-key", 200)), &replay); err != nil || replay.ID != scheduled.ID {
		t.Fatal("retry duplicated scheduled reservation", err)
	}
	calendarRequest(t, g, "POST", path, "alice", calendarBody(t, "cluster", start.Add(time.Hour), end.Add(time.Hour)), "calendar-key", 409)
	calendarRequest(t, g, "POST", path, "bob", body, "bob-overlap", 409)
	var team []model.ScheduledBooking
	raw := calendarRequest(t, g, "GET", path, "bob", "", "", 200)
	if json.Unmarshal([]byte(raw), &team) != nil || len(team) != 1 || team[0].ID != scheduled.ID || strings.Contains(raw, "upstream-secret") {
		t.Fatal("team calendar summary differs or leaks credentials")
	}
	cancel := path + "/" + scheduled.ID + "/cancel"
	calendarRequest(t, g, "POST", cancel, "bob", `{}`, "", 403)
	calendarRequest(t, g, "POST", cancel, "alice", `{}`, "", 200)
	calendarRequest(t, g, "POST", cancel, "alice", `{}`, "", 200)
	calendarRequest(t, g, "POST", path, "bob", body, "bob-after-cancel", 201)
	if json.Unmarshal([]byte(calendarRequest(t, g, "POST", path, "alice", body, "calendar-key", 200)), &replay) != nil || replay.ID != scheduled.ID || replay.State != "CANCELLED" {
		t.Fatal("idempotent retry recreated cancelled slot")
	}
	if upstream.Load() != 0 {
		t.Fatal("calendar administration contacted Kubernetes")
	}
}

func TestScheduledAPIAdministratorCancellationRequiresAuditedReason(t *testing.T) {
	g := newGateway(t, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unexpected Kubernetes request") }), false)
	path := "/v1/scheduled-bookings"
	start := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	var booked model.ScheduledBooking
	if json.Unmarshal([]byte(calendarRequest(t, g, "POST", path, "alice", calendarBody(t, "cluster", start, start.Add(time.Hour)), "calendar-key", 201)), &booked) != nil {
		t.Fatal("create failed")
	}
	cancel := path + "/" + booked.ID + "/cancel"
	calendarRequest(t, g, "POST", cancel, "admin", `{}`, "", 400)
	calendarRequest(t, g, "POST", cancel, "admin", `{"reason":" "}`, "", 400)
	calendarRequest(t, g, "POST", cancel, "admin", `{"reason":"Owner asked to release this window"}`, "", 200)
	var audited int
	if err := g.db.Pool.QueryRow(t.Context(), "SELECT count(*) FROM audit WHERE object_id=$1 AND actor=$2 AND detail LIKE '%Owner asked to release this window%'", booked.ID, (model.Identity{Issuer: g.alice.Issuer, Subject: "admin"}).Key()).Scan(&audited); err != nil || audited != 1 {
		t.Fatal("administrator cancellation reason/identity not audited", audited, err)
	}
}
