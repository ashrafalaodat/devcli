package cli

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"devctx.local/devctx/internal/model"
)

func runScheduleCommand(t *testing.T, handler http.HandlerFunc, args ...string) (string, error) {
	t.Helper()
	c, out := testAccessClient(t, handler)
	saveAccessTestToken(t, c)
	command := newCommand(c)
	command.PersistentPreRunE = nil
	command.SetArgs(args)
	err := command.Execute()
	return out.String(), err
}

func TestScheduledCLIValidatesWithoutSendingInvalidRequests(t *testing.T) {
	begin, end := time.Now().Add(time.Hour).Format(time.RFC3339), time.Now().Add(2*time.Hour).Format(time.RFC3339)
	for _, args := range [][]string{
		{"schedule"},
		{"schedule", "--start", begin},
		{"schedule", "--start", "2026-12-07T09:00:00", "--end", end},
		{"schedule", "--start", begin, "--end", "invalid"},
		{"schedule", "--start", end, "--end", begin},
		{"schedule", "--start", begin, "--end", end, "--timezone", "Local"},
		{"schedule", "--start", begin, "--end", end, "--timezone", "Unknown/Zone"},
		{"schedule", "--start", begin, "--end", end, "--selector", "missing-equals"},
		{"schedule", "--start", begin, "--end", end, "--selector", "region=eu,region=us"},
		{"schedule", "--start", begin, "--end", end, "--selector", "bad key=value"},
		{"schedule", "--start", begin, "--end", end, "--idempotency-key", " "},
		{"cancel", "../foreign"},
		{"cancel", "scheduled-fixture", "--reason", strings.Repeat("r", 1001)},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			output, err := runScheduleCommand(t, func(http.ResponseWriter, *http.Request) { t.Error("invalid schedule contacted backend") }, args...)
			if err == nil || output != "" {
				t.Fatal("invalid command accepted", output, err)
			}
		})
	}
}

func TestScheduledCLICreatesOnlyCalendarRecordAndPreservesOffsets(t *testing.T) {
	begin := time.Now().Add(24 * time.Hour).In(time.FixedZone("fixture", 3600)).Truncate(time.Second)
	end := begin.Add(3 * time.Hour)
	var calls int
	output, err := runScheduleCommand(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Method != "POST" || r.URL.Path != "/v1/scheduled-bookings" || r.Header.Get("Idempotency-Key") != "stable-calendar-request" {
			t.Error("invalid calendar request", r.Method, r.URL.Path)
		}
		var body model.ScheduleRequest
		if json.NewDecoder(r.Body).Decode(&body) != nil || body.Cluster != "cluster-a" || !body.StartsAt.Equal(begin) || !body.EndsAt.Equal(end) || body.Timezone != "Europe/Stockholm" || body.Selector["region"] != "eu" || body.Selector["marker"] != "" {
			t.Error("schedule values changed")
		}
		json.NewEncoder(w).Encode(map[string]any{"id": "scheduled-fixture", "cluster": "cluster-a", "state": "SCHEDULED", "starts_at": begin, "ends_at": end, "timezone": "Europe/Stockholm"})
	}, "schedule", "--cluster", "cluster-a", "--selector", "region=eu,marker=", "--start", begin.Format(time.RFC3339), "--end", end.Format(time.RFC3339), "--timezone", "Europe/Stockholm", "--idempotency-key", "stable-calendar-request", "--json")
	if err != nil || calls != 1 || !json.Valid([]byte(output)) || !strings.Contains(output, `"SCHEDULED"`) {
		t.Fatal("calendar creation changed primary or generated credentials", calls, output, err)
	}
}

func TestScheduledCLIListsOwnAndAllAndKeepsTimezoneVisible(t *testing.T) {
	identity := testAccessIdentity()
	begin := time.Date(2026, 12, 7, 8, 0, 0, 0, time.UTC)
	for _, all := range []bool{false, true} {
		var calls []string
		args := []string{"schedules"}
		if all {
			args = append(args, "--all", "--json")
		}
		output, err := runScheduleCommand(t, func(w http.ResponseWriter, r *http.Request) {
			calls = append(calls, r.URL.Path)
			if r.Method != "GET" {
				t.Error("listing mutated backend")
			}
			if r.URL.Path == "/v1/whoami" {
				json.NewEncoder(w).Encode(identity)
				return
			}
			json.NewEncoder(w).Encode([]map[string]any{
				{"id": "own-schedule", "owner": identity.Key(), "name": "alice", "cluster": "a", "starts_at": begin, "ends_at": begin.Add(time.Hour), "timezone": "Europe/Stockholm", "state": "SCHEDULED"},
				{"id": "foreign-schedule", "owner": "another-owner", "name": "bob", "cluster": "b", "starts_at": begin, "ends_at": begin.Add(time.Hour), "timezone": "UTC", "state": "SCHEDULED"},
			})
		}, args...)
		if err != nil || !strings.Contains(output, "own-schedule") || strings.Contains(output, "foreign-schedule") != all {
			t.Fatal("listing ownership filter differs", output, err)
		}
		if !all && (!strings.Contains(output, "2026-12-07T09:00:00+01:00") || !strings.Contains(output, "Europe/Stockholm") || len(calls) != 2) {
			t.Fatal("listing lost explicit timezone or owner identity", output, calls)
		}
		if all && (!json.Valid([]byte(output)) || len(calls) != 1) {
			t.Fatal("team listing performed unrelated calls", output, calls)
		}
	}
}

func TestScheduledCLICancelCarriesAuditReasonAndPreservesConflict(t *testing.T) {
	for _, status := range []int{200, 403, 409} {
		output, err := runScheduleCommand(t, func(w http.ResponseWriter, r *http.Request) {
			var body map[string]string
			if r.Method != "POST" || r.URL.Path != "/v1/scheduled-bookings/scheduled-fixture/cancel" || json.NewDecoder(r.Body).Decode(&body) != nil || body["reason"] != "Admin reviewed cancellation" {
				t.Error("invalid cancellation request")
			}
			w.WriteHeader(status)
			if status != 200 {
				json.NewEncoder(w).Encode(map[string]string{"error": "calendar conflict"})
				return
			}
			json.NewEncoder(w).Encode(map[string]string{"status": "cancelled"})
		}, "cancel", "scheduled-fixture", "--reason", "  Admin reviewed cancellation  ", "--json")
		if status == 200 {
			if err != nil || !json.Valid([]byte(output)) {
				t.Fatal("cancel failed", output, err)
			}
			continue
		}
		var failure *ExitError
		want := 3
		if status == 409 {
			want = 4
		}
		if !errors.As(err, &failure) || failure.Code != want || output != "" {
			t.Fatal("cancellation authorization/conflict lost", output, err)
		}
	}
}

func TestScheduledCLIClusterListShowsCalendarBoundaries(t *testing.T) {
	begin := time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC)
	end := begin.Add(time.Hour)
	output, err := runScheduleCommand(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/clusters" {
			t.Error("calendar availability performed unrelated operation")
		}
		json.NewEncoder(w).Encode([]model.Cluster{{ID: "calendar", Name: "Calendar", NextScheduledAt: &begin, ScheduledUntil: &end}})
	}, "clusters")
	if err != nil || !strings.Contains(output, "RESERVED FROM") || !strings.Contains(output, "RESERVED UNTIL") || !strings.Contains(output, begin.Format(time.RFC3339)) || !strings.Contains(output, end.Format(time.RFC3339)) {
		t.Fatal("calendar boundaries hidden in cluster list", output, err)
	}
}

func TestScheduledCLIExplicitIdempotencyKeyCanReplayAfterStart(t *testing.T) {
	begin := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	var calls int
	output, err := runScheduleCommand(t, func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("Idempotency-Key") != "existing-calendar-request" {
			t.Error("replay key was changed")
		}
		json.NewEncoder(w).Encode(map[string]any{"id": "existing-reservation", "state": "ACTIVE"})
	}, "schedule", "--start", begin.Format(time.RFC3339), "--end", begin.Add(2*time.Hour).Format(time.RFC3339), "--idempotency-key", "existing-calendar-request", "--json")
	if err != nil || calls != 1 || !strings.Contains(output, "existing-reservation") {
		t.Fatal("past start prevented durable replay", output, err)
	}
}
