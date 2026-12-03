package integration

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"devctl.local/devctl/internal/model"
	"devctl.local/devctl/internal/store"
	"devctl.local/devctl/internal/testutil"
	"k8s.io/client-go/tools/clientcmd"
)

// Real local Keycloak and PostgreSQL exercise calendar/CSRF boundaries. The
// Kubernetes endpoint is an owned TLS protocol fixture; no real cluster changes.
func TestBrowserScheduledBookings(t *testing.T) {
	api, issuer := os.Getenv("DEVCTL_TEST_WEB_URL"), os.Getenv("DEVCTL_TEST_ISSUER")
	if api == "" || issuer == "" {
		t.Skip("set disposable browser integration configuration")
	}
	db, dsn := testutil.Database(t)
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	e := &environment{t: t, root: root, api: api, issuer: issuer, dsn: dsn, key: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{74}, 32))}
	configureGatewayTLS(t, e)
	e.start()
	defer e.stop()
	admin, alice, bob := e.browserLogin("admin", true), e.browserLogin("alice", true), e.browserLogin("bob", true)
	streamEnded := make(chan struct{})
	var writes atomic.Int64
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			writes.Add(1)
			http.Error(w, "fixture is read-only", 405)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+upstreamToken {
			http.Error(w, "identity differs", 403)
			return
		}
		if r.URL.Path == "/watch" {
			fmt.Fprintln(w, "previous holder stream")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			close(streamEnded)
			return
		}
		if r.URL.Path == "/version" {
			fmt.Fprint(w, `{"gitVersion":"v1.35.1-scheduled-fixture"}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer upstream.Close()
	fixture := &kubernetesFixture{Server: upstream}
	e.browserRequest(admin, "POST", "/v1/admin/clusters", map[string]any{"id": "calendar", "name": "Calendar fixture", "kubeconfig": fixture.kubeconfig()}, 200)
	// This test isolates gateway/calendar transport. Probe correctness is covered
	// by TestBrowserClusterHealth, which uses the real worker and discovery API.
	testutil.MarkHealthy(t, db, "calendar")
	old := session(t, e.browserRequest(alice, "POST", "/v1/sessions", model.Booking{Cluster: "calendar"}, 201))
	issue := func(user *browserSession) (string, string) {
		t.Helper()
		var issued struct {
			PAT        store.PAT `json:"pat"`
			Kubeconfig string    `json:"kubeconfig"`
		}
		if json.Unmarshal(e.browserRequest(user, "POST", "/v1/pats", map[string]any{"name": "Stable scheduled gateway", "ttl": "1h"}, 201), &issued) != nil {
			t.Fatal("could not issue fixture PAT")
		}
		config, err := clientcmd.Load([]byte(issued.Kubeconfig))
		if err != nil {
			t.Fatal("invalid fixture gateway config")
		}
		path := filepath.Join(t.TempDir(), "gateway.yaml")
		if os.WriteFile(path, []byte(issued.Kubeconfig), 0600) != nil {
			t.Fatal("could not write private fixture config")
		}
		return path, config.AuthInfos["devctl-personal-access"].Token
	}
	alicePath, alicePAT := issue(alice)
	bobPath, _ := issue(bob)
	bobConfig, err := os.ReadFile(bobPath)
	if err != nil {
		t.Fatal(err)
	}
	stock := func(path string, allowed bool) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, "kubectl", "--kubeconfig", path, "--request-timeout=5s", "get", "--raw=/version")
		output, err := command.CombinedOutput()
		if allowed {
			if err != nil || !bytes.Contains(output, []byte("v1.35.1-scheduled-fixture")) {
				t.Fatal("native kubectl did not reach expected calendar primary")
			}
		} else if err == nil {
			t.Fatal("native kubectl retained unauthorized calendar access")
		}
	}
	stock(alicePath, true)
	stock(bobPath, false)
	path := "/v1/scheduled-bookings"
	future := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	request := model.ScheduleRequest{Cluster: "calendar", StartsAt: future, EndsAt: future.Add(time.Hour), Timezone: "Europe/Stockholm"}
	for _, origin := range []string{e.api, "https://unapproved.example.test"} {
		raw, _ := json.Marshal(request)
		req, _ := http.NewRequest("POST", e.api+path, bytes.NewReader(raw))
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", "csrf-calendar")
		if origin != e.api {
			req.Header.Set("X-CSRF-Token", bob.csrf)
		}
		response, err := bob.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 403 {
			t.Fatal("calendar mutation bypassed Origin/CSRF")
		}
	}
	var cancelled model.ScheduledBooking
	if json.Unmarshal(e.browserRequest(bob, "POST", path, request, 201), &cancelled) != nil {
		t.Fatal("future calendar booking missing")
	}
	// The default one-cluster limit concerns overlaps, not all future windows.
	request.StartsAt = future.Add(2 * time.Hour)
	request.EndsAt = request.StartsAt.Add(time.Hour)
	var later model.ScheduledBooking
	if json.Unmarshal(e.browserRequest(bob, "POST", path, request, 201), &later) != nil {
		t.Fatal("non-overlapping future reservation missing")
	}
	e.browserRequest(alice, "POST", path+"/"+cancelled.ID+"/cancel", map[string]string{}, 403)
	e.browserRequest(admin, "POST", path+"/"+cancelled.ID+"/cancel", map[string]string{}, 400)
	e.browserRequest(admin, "POST", path+"/"+cancelled.ID+"/cancel", map[string]string{"reason": "Owner requested fixture cancellation"}, 200)
	e.browserRequest(bob, "POST", path+"/"+later.ID+"/cancel", map[string]string{}, 200)

	// Use a real short wall-clock start to prove active old access cannot extend
	// through handover. Calendar reads reconcile in addition to the worker tick.
	start := time.Now().UTC().Add(5 * time.Second).Truncate(time.Millisecond)
	end := start.Add(time.Hour)
	request.StartsAt = start
	request.EndsAt = end
	var scheduled model.ScheduledBooking
	if json.Unmarshal(e.browserRequest(bob, "POST", path, request, 201), &scheduled) != nil {
		t.Fatal("handover reservation missing")
	}
	var deadline time.Time
	if err = db.Pool.QueryRow(t.Context(), "SELECT expires_at FROM sessions WHERE id=$1", old.ID).Scan(&deadline); err != nil || !deadline.Equal(start) {
		t.Fatal("previous holder's active access was not capped at start", err)
	}
	e.browserRequest(admin, "PATCH", "/v1/admin/clusters/calendar", map[string]any{"maintenance": true, "reason": "Fixture handover readiness check"}, 200)
	client := e.gatewayClient()
	client.Timeout = 0
	watchContext, stopWatch := context.WithTimeout(t.Context(), 20*time.Second)
	defer stopWatch()
	watch, _ := http.NewRequestWithContext(watchContext, "GET", e.api+"/k8s/watch", nil)
	watch.Header.Set("Authorization", "Bearer "+alicePAT)
	response, err := client.Do(watch)
	if err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(response.Body)
	if _, err = reader.ReadString('\n'); err != nil {
		response.Body.Close()
		t.Fatal("previous holder stream did not start")
	}
	streamDone := make(chan struct{})
	go func() { io.Copy(io.Discard, reader); response.Body.Close(); close(streamDone) }()
	readState := func() model.ScheduledBooking {
		t.Helper()
		var all []model.ScheduledBooking
		if json.Unmarshal(e.browserRequest(bob, "GET", path, nil, 200), &all) != nil {
			t.Fatal("invalid calendar summary")
		}
		for _, v := range all {
			if v.ID == scheduled.ID {
				return v
			}
		}
		t.Fatal("scheduled reservation disappeared")
		return model.ScheduledBooking{}
	}
	until := time.Now().Add(12 * time.Second)
	for time.Now().Before(until) {
		if readState().State == "BLOCKED" {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if readState().State != "BLOCKED" {
		t.Fatal("due reservation bypassed maintenance")
	}
	select {
	case <-streamDone:
	case <-time.After(4 * time.Second):
		t.Fatal("previous holder's stream survived hard handover")
	}
	select {
	case <-streamEnded:
	case <-time.After(time.Second):
		t.Fatal("old upstream stream remained connected")
	}
	stock(alicePath, false)
	stock(bobPath, false)
	e.stop()
	e.start()
	if readState().State != "BLOCKED" {
		t.Fatal("restart lost blocked scheduled reservation")
	}
	e.browserRequest(admin, "PATCH", "/v1/admin/clusters/calendar", map[string]any{"maintenance": false, "reason": "Fixture ready after handover"}, 200)
	active := readState()
	if active.State != "ACTIVE" || active.SessionID == "" {
		t.Fatal("ready reservation did not activate")
	}
	stock(bobPath, true)
	stock(alicePath, false)
	// Advance only this owned schema's inactivity baseline. Fixed reservations
	// remain held even without activity; actual activity must not move their end.
	if _, err = db.Pool.Exec(t.Context(), "UPDATE sessions SET created_at=clock_timestamp()-interval '1 day',idle_anchor_at=clock_timestamp()-interval '1 day',last_activity_at=clock_timestamp()-interval '1 day' WHERE id=$1", active.SessionID); err != nil {
		t.Fatal(err)
	}
	e.browserRequest(admin, "PATCH", "/v1/admin/settings", map[string]any{"inactivity_grace_period": "1m", "reason": "Prove fixed-window independence from activity"}, 200)
	if readState().State != "ACTIVE" {
		t.Fatal("inactivity freed a fixed reservation")
	}
	stock(bobPath, true)
	if err = db.Pool.QueryRow(t.Context(), "SELECT expires_at FROM sessions WHERE id=$1", active.SessionID).Scan(&deadline); err != nil || !deadline.Equal(end) {
		t.Fatal("activity or policy changed fixed end", err)
	}
	e.browserRequest(bob, "POST", "/v1/sessions/"+active.SessionID+"/share", map[string]bool{"shareable": true}, 409)
	e.stop()
	e.start()
	stock(bobPath, true)
	if current, err := os.ReadFile(bobPath); err != nil || !bytes.Equal(current, bobConfig) {
		t.Fatal("handover/restart changed downloaded PAT config")
	}
	// Advance the fixed end in this isolated schema, without waiting one hour.
	if _, err = db.Pool.Exec(t.Context(), `WITH ended AS (UPDATE scheduled_bookings SET ends_at=clock_timestamp()-interval '1 microsecond' WHERE id=$1 RETURNING ends_at)
 UPDATE sessions SET expires_at=ended.ends_at,fixed_ends_at=ended.ends_at,hard_ends_at=ended.ends_at FROM ended WHERE id=$2`, scheduled.ID, active.SessionID); err != nil {
		t.Fatal(err)
	}
	if readState().State != "COMPLETED" {
		t.Fatal("fixed window did not complete")
	}
	stock(bobPath, false)
	if writes.Load() != 0 {
		t.Fatal("calendar handover changed Kubernetes workloads")
	}
	t.Log("real Keycloak/CSRF, calendar ownership/cancellation, short wall-clock hard handover, stream revocation, maintenance/restart recovery, fixed inactive window and unchanged native PAT kubeconfig passed; no real cluster contacted")
}
