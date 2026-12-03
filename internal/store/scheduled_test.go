package store_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"devctl.local/devctl/internal/model"
	"devctl.local/devctl/internal/store"
	"devctl.local/devctl/internal/testutil"
)

func planned(t *testing.T, s *store.Store, cluster string, offset, duration time.Duration) model.ScheduleRequest {
	t.Helper()
	var now time.Time
	if err := s.Pool.QueryRow(t.Context(), "SELECT clock_timestamp()").Scan(&now); err != nil {
		t.Fatal(err)
	}
	return model.ScheduleRequest{Cluster: cluster, StartsAt: now.Add(offset).UTC(), EndsAt: now.Add(offset + duration).UTC(), Timezone: "Europe/Stockholm"}
}

func TestScheduledLogoutPreservesFutureReservations(t *testing.T) {
	s, _ := testutil.Database(t)
	register(t, s, "a")
	register(t, s, "b")
	alice := identity("alice")
	active := schedule(t, s, alice, planned(t, s, "a", time.Hour, time.Hour), "logout-active")
	future := schedule(t, s, alice, planned(t, s, "b", 4*time.Hour, time.Hour), "logout-future")
	dueSchedule(t, s, active.ID)
	if err := s.Logout(t.Context(), alice); err != nil {
		t.Fatal(err)
	}
	if ended := scheduledRow(t, s, active.ID); ended.State != "CANCELLED" {
		t.Fatal("logout retained active calendar window", ended.State)
	}
	if kept := scheduledRow(t, s, future.ID); kept.State != "SCHEDULED" {
		t.Fatal("logout cancelled future reservation", kept.State)
	}
	for _, session := range ownedSessions(t, s, alice) {
		if session.State == "ACTIVE" {
			t.Fatal("logout retained active access")
		}
	}
}
func schedule(t *testing.T, s *store.Store, u model.Identity, v model.ScheduleRequest, key string) model.ScheduledBooking {
	t.Helper()
	out, created, err := s.CreateScheduledBooking(t.Context(), u, v, key)
	if err != nil || !created {
		t.Fatal("schedule create", created, err)
	}
	return out
}
func dueSchedule(t *testing.T, s *store.Store, id string) {
	t.Helper()
	if _, err := s.Pool.Exec(t.Context(), "UPDATE scheduled_bookings SET starts_at=clock_timestamp()-interval '1 minute',ends_at=clock_timestamp()+interval '2 hours' WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	if err := s.Expire(t.Context()); err != nil {
		t.Fatal(err)
	}
}
func scheduledRow(t *testing.T, s *store.Store, id string) model.ScheduledBooking {
	t.Helper()
	rows, err := s.ScheduledBookings(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range rows {
		if v.ID == id {
			return v
		}
	}
	t.Fatal("missing schedule")
	return model.ScheduledBooking{}
}
func ownedSessions(t *testing.T, s *store.Store, u model.Identity) []model.Session {
	t.Helper()
	_, all, err := s.Snapshot(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out := []model.Session{}
	for _, v := range all {
		if v.Owner == u.Key() {
			out = append(out, v)
		}
	}
	return out
}

func TestScheduledWindowsOverlapLimitsAndStableSelection(t *testing.T) {
	s, _ := testutil.Database(t)
	register(t, s, "a")
	register(t, s, "b")
	register(t, s, "c")
	alice, bob := identity("alice"), identity("bob")
	firstReq := planned(t, s, "a", time.Hour, time.Hour)
	first := schedule(t, s, alice, firstReq, "first")
	secondReq := firstReq
	secondReq.Cluster = "b"
	secondReq.StartsAt = firstReq.EndsAt
	secondReq.EndsAt = secondReq.StartsAt.Add(time.Hour)
	second := schedule(t, s, alice, secondReq, "adjacent")
	if first.Cluster != "a" || second.Cluster != "b" {
		t.Fatal("cluster selection changed")
	}
	conflict := firstReq
	conflict.Cluster = "b"
	if _, _, err := s.CreateScheduledBooking(t.Context(), alice, conflict, "own-overlap"); !errors.Is(err, store.ErrBookingLimit) {
		t.Fatal("concurrent owner limit bypassed", err)
	}
	if _, _, err := s.CreateScheduledBooking(t.Context(), bob, firstReq, "cluster-overlap"); !errors.Is(err, store.ErrConflict) {
		t.Fatal("exclusive slot overlap accepted", err)
	}
	adjacent := firstReq
	adjacent.StartsAt = firstReq.EndsAt
	adjacent.EndsAt = adjacent.StartsAt.Add(time.Hour)
	schedule(t, s, bob, adjacent, "cluster-adjacent")
	if len(ownedSessions(t, s, alice)) != 0 {
		t.Fatal("future calendar booking created access early")
	}
	profile, err := s.Profile(t.Context(), alice)
	if err != nil || profile.ActiveBookings != 0 || profile.PrimarySession != nil {
		t.Fatal("future slot consumed current primary", err)
	}
	admin := identity("admin")
	admin.Admin = true
	if err = s.UpdateSettings(t.Context(), admin, 2, "allow two concurrent windows"); err != nil {
		t.Fatal(err)
	}
	schedule(t, s, alice, conflict, "allowed-overlap")
	if err = s.UpdateSettings(t.Context(), admin, 1, "would invalidate confirmed slots"); !errors.Is(err, store.ErrConflict) {
		t.Fatal("lower limit invalidated confirmed windows", err)
	}
}

func TestScheduledSelectorIgnoresCurrentHealthAndOccupancy(t *testing.T) {
	s, _ := testutil.Database(t)
	register(t, s, "a")
	registerUnobserved(t, s, "b")
	admin := identity("admin")
	admin.Admin = true
	if err := s.Maintain(t.Context(), admin, "a", true, "planned work"); err != nil {
		t.Fatal(err)
	}
	req := planned(t, s, "", time.Hour, time.Hour)
	req.Selector = map[string]string{"type": "test"}
	out := schedule(t, s, identity("alice"), req, "choose-future")
	if out.Cluster != "b" {
		t.Fatal("future allocation incorrectly required current passing health", out.Cluster)
	}
}

func TestScheduledConcurrentIdempotencyAndRecovery(t *testing.T) {
	s, dsn := testutil.Database(t)
	register(t, s, "a")
	other, err := store.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Pool.Close()
	req := planned(t, s, "a", time.Hour, time.Hour)
	alice := identity("alice")
	var created, success atomic.Int64
	ids := make(chan string, 24)
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			db := s
			if i%2 == 1 {
				db = other
			}
			out, new, err := db.CreateScheduledBooking(context.Background(), alice, req, "same-request")
			if err == nil {
				success.Add(1)
				ids <- out.ID
			}
			if new {
				created.Add(1)
			}
		}(i)
	}
	wg.Wait()
	close(ids)
	if success.Load() != 24 || created.Load() != 1 {
		t.Fatal("schedule retry race", success.Load(), created.Load())
	}
	id := ""
	for next := range ids {
		if id != "" && id != next {
			t.Fatal("retries produced distinct slots")
		}
		id = next
	}
	altered := req
	altered.EndsAt = altered.EndsAt.Add(time.Minute)
	if _, _, err := s.CreateScheduledBooking(t.Context(), alice, altered, "same-request"); !errors.Is(err, store.ErrKey) {
		t.Fatal("mismatched retry accepted", err)
	}
	dueSchedule(t, s, id)
	replay, new, err := other.CreateScheduledBooking(t.Context(), alice, req, "same-request")
	if err != nil || new || replay.State != "ACTIVE" || replay.ID != id {
		t.Fatal("durable replay after start failed", new, err)
	}
	var count int
	if err = s.Pool.QueryRow(t.Context(), "SELECT count(*) FROM sessions WHERE cluster_id='a'").Scan(&count); err != nil || count != 1 {
		t.Fatal("reconciliation duplicated access", count, err)
	}
}

func TestScheduledHandoverEndsSharedAccessAndKeepsFullWindow(t *testing.T) {
	s, _ := testutil.Database(t)
	register(t, s, "a")
	alice, bob, charlie := identity("alice"), identity("bob"), identity("charlie")
	original, _, err := s.Book(t.Context(), alice, model.Booking{Cluster: "a"}, "now")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Share(t.Context(), alice, original.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.Book(t.Context(), bob, model.Booking{Cluster: "a"}, "join"); err != nil {
		t.Fatal(err)
	}
	future := schedule(t, s, charlie, planned(t, s, "a", time.Hour, time.Hour), "handover")
	before := ownedSessions(t, s, alice)[0]
	if before.HardEndsAt == nil || !before.HardEndsAt.Equal(future.StartsAt) || before.ExpiresAt.After(future.StartsAt) {
		t.Fatal("current holder has no visible hard cutoff")
	}
	dueSchedule(t, s, future.ID)
	active := scheduledRow(t, s, future.ID)
	if active.State != "ACTIVE" || active.SessionID == "" {
		t.Fatal("due slot did not activate", active.State, active.Reason)
	}
	for _, u := range []model.Identity{alice, bob} {
		for _, v := range ownedSessions(t, s, u) {
			if v.State == "ACTIVE" {
				t.Fatal("old shared participant retained gateway access")
			}
		}
	}
	mine := ownedSessions(t, s, charlie)
	if len(mine) != 1 || mine[0].FixedEndsAt == nil || !mine[0].ExpiresAt.Equal(active.EndsAt) {
		t.Fatal("fixed access deadline missing")
	}
	if _, err = s.Pool.Exec(t.Context(), "UPDATE sessions SET created_at=clock_timestamp()-interval '8 hours',idle_anchor_at=clock_timestamp()-interval '8 hours',last_activity_at=clock_timestamp()-interval '8 hours' WHERE id=$1", active.SessionID); err != nil {
		t.Fatal(err)
	}
	if err = s.Expire(t.Context()); err != nil {
		t.Fatal(err)
	}
	if scheduledRow(t, s, future.ID).State != "ACTIVE" || ownedSessions(t, s, charlie)[0].State != "ACTIVE" {
		t.Fatal("inactivity ended a full-window reservation")
	}
	if err = s.Share(t.Context(), charlie, active.SessionID, true); !errors.Is(err, store.ErrConflict) {
		t.Fatal("scheduled exclusive slot allowed sharing", err)
	}
	profile, err := s.Profile(t.Context(), charlie)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.RecordPrimaryActivity(t.Context(), charlie, active.SessionID, profile.SelectionVersion); err != nil {
		t.Fatal(err)
	}
	mine = ownedSessions(t, s, charlie)
	if !mine[0].ExpiresAt.Equal(active.EndsAt) {
		t.Fatal("activity extended fixed end")
	}
}

func TestScheduledCancellationRestoresCutoffAndStopsActiveAccess(t *testing.T) {
	s, _ := testutil.Database(t)
	register(t, s, "a")
	alice, bob := identity("alice"), identity("bob")
	current, _, err := s.Book(t.Context(), alice, model.Booking{Cluster: "a"}, "now")
	if err != nil {
		t.Fatal(err)
	}
	future := schedule(t, s, bob, planned(t, s, "a", time.Hour, time.Hour), "later")
	if err = s.CancelScheduledBooking(t.Context(), alice, future.ID, ""); !errors.Is(err, store.ErrForbidden) {
		t.Fatal("foreign cancel accepted", err)
	}
	if err = s.CancelScheduledBooking(t.Context(), bob, future.ID, ""); err != nil {
		t.Fatal(err)
	}
	restored := ownedSessions(t, s, alice)[0]
	if restored.HardEndsAt != nil || !restored.ExpiresAt.Equal(*current.ExpiresAt) {
		t.Fatal("cancelled future cutoff not restored")
	}
	if restored.LastActivityAt != nil {
		t.Fatal("cancellation fabricated developer activity")
	}
	if err = s.CancelScheduledBooking(t.Context(), bob, future.ID, ""); err != nil {
		t.Fatal("duplicate cancel failed", err)
	}
	var audits int
	if err = s.Pool.QueryRow(t.Context(), "SELECT count(*) FROM audit WHERE action='schedule_cancel' AND object_id=$1", future.ID).Scan(&audits); err != nil || audits != 1 {
		t.Fatal("cancel retry duplicated audit", audits, err)
	}
	active := schedule(t, s, bob, planned(t, s, "a", time.Hour, time.Hour), "active-later")
	dueSchedule(t, s, active.ID)
	linked := scheduledRow(t, s, active.ID)
	if err = s.CancelScheduledBooking(t.Context(), bob, active.ID, "finished early"); err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err = s.PrimaryConfig(t.Context(), bob); !errors.Is(err, store.ErrNoPrimary) {
		t.Fatal("cancelled fixed booking still accessible", err)
	}
	for _, v := range ownedSessions(t, s, bob) {
		if v.ID == linked.SessionID && v.State == "ACTIVE" {
			t.Fatal("linked session retained access")
		}
	}
	if err = s.Expire(t.Context()); err != nil {
		t.Fatal(err)
	}
	if scheduledRow(t, s, active.ID).State != "CANCELLED" {
		t.Fatal("cancelled window resurrected")
	}
}

func TestScheduledBlockedWindowRetainsCapacityAndMissedWindowCompletes(t *testing.T) {
	s, _ := testutil.Database(t)
	registerUnobserved(t, s, "a")
	register(t, s, "b")
	alice := identity("alice")
	future := schedule(t, s, alice, planned(t, s, "a", time.Hour, time.Hour), "wait-health")
	dueSchedule(t, s, future.ID)
	blocked := scheduledRow(t, s, future.ID)
	if blocked.State != "BLOCKED" || !strings.Contains(blocked.Reason, "health") {
		t.Fatal("unready slot did not explain block", blocked.State, blocked.Reason)
	}
	if _, _, err := s.Book(t.Context(), identity("bob"), model.Booking{Cluster: "a"}, "steal-cluster"); err == nil {
		t.Fatal("blocked scheduled cluster was stolen")
	}
	if _, _, err := s.Book(t.Context(), alice, model.Booking{Cluster: "b"}, "over-owner-limit"); err == nil {
		t.Fatal("blocked scheduled slot did not count toward concurrent limit")
	}
	testutil.MarkHealthy(t, s, "a")
	if err := s.Expire(t.Context()); err != nil {
		t.Fatal(err)
	}
	if scheduledRow(t, s, future.ID).State != "ACTIVE" {
		t.Fatal("recovered slot failed to activate")
	}
	if _, err := s.Pool.Exec(t.Context(), "UPDATE scheduled_bookings SET starts_at=clock_timestamp()-interval '2 hours',ends_at=clock_timestamp()-interval '1 hour' WHERE id=$1", future.ID); err != nil {
		t.Fatal(err)
	}
	// The test changes the calendar clock boundary; update its fixed session as
	// well rather than pretending an admin can edit a running window in the API.
	if _, err := s.Pool.Exec(t.Context(), "UPDATE sessions SET expires_at=clock_timestamp()-interval '1 hour',fixed_ends_at=clock_timestamp()-interval '1 hour' WHERE id=$1", scheduledRow(t, s, future.ID).SessionID); err != nil {
		t.Fatal(err)
	}
	if err := s.Expire(t.Context()); err != nil {
		t.Fatal(err)
	}
	if scheduledRow(t, s, future.ID).State != "COMPLETED" {
		t.Fatal("ended calendar row retained capacity")
	}
}

func TestScheduledOwnerCapacityPreservesValidPrimary(t *testing.T) {
	s, _ := testutil.Database(t)
	for _, id := range []string{"a", "b", "c"} {
		register(t, s, id)
	}
	admin := identity("admin")
	admin.Admin = true
	if err := s.UpdateSettings(t.Context(), admin, 2, "two at a time"); err != nil {
		t.Fatal(err)
	}
	alice := identity("alice")
	primary, _, err := s.Book(t.Context(), alice, model.Booking{Cluster: "a"}, "first")
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := s.Book(t.Context(), alice, model.Booking{Cluster: "b"}, "second")
	if err != nil {
		t.Fatal(err)
	}
	before, err := s.Profile(t.Context(), alice)
	if err != nil {
		t.Fatal(err)
	}
	future := schedule(t, s, alice, planned(t, s, "c", time.Hour, time.Hour), "scheduled-third")
	dueSchedule(t, s, future.ID)
	after, err := s.Profile(t.Context(), alice)
	if err != nil || after.PrimarySession == nil || after.PrimarySession.ID != primary.ID || after.SelectionVersion != before.SelectionVersion || after.ActiveBookings != 2 {
		t.Fatal("handover replaced valid primary or violated concurrency", err)
	}
	for _, v := range ownedSessions(t, s, alice) {
		if v.ID == second.ID && v.State != "EXPIRED" {
			t.Fatal("excess adhoc booking was not handed over")
		}
	}
}

func TestScheduledAdminReasonAndNoReservationMetadataMutation(t *testing.T) {
	s, _ := testutil.Database(t)
	register(t, s, "a")
	alice := identity("alice")
	future := schedule(t, s, alice, planned(t, s, "a", time.Hour, time.Hour), "future")
	before, err := s.Cluster(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	admin := identity("admin")
	admin.Admin = true
	if err = s.CancelScheduledBooking(t.Context(), admin, future.ID, ""); !errors.Is(err, store.ErrConflict) {
		t.Fatal("foreign administrator cancel lacked reason", err)
	}
	if err = s.CancelScheduledBooking(t.Context(), admin, future.ID, "approved cancellation"); err != nil {
		t.Fatal(err)
	}
	after, err := s.Cluster(t.Context(), "a")
	if err != nil {
		t.Fatal(err)
	}
	if before.Name != after.Name || before.RegistryVersion != after.RegistryVersion || !reflect.DeepEqual(before.Labels, after.Labels) {
		t.Fatal("calendar mutation edited cluster registration")
	}
}

func TestScheduledInvalidInputAndMissedUnactivatedWindow(t *testing.T) {
	s, _ := testutil.Database(t)
	register(t, s, "a")
	alice := identity("alice")
	for _, offset := range []time.Duration{-time.Hour, -time.Second} {
		v := planned(t, s, "a", offset, time.Minute)
		if _, _, err := s.CreateScheduledBooking(t.Context(), alice, v, fmt.Sprint(offset)); !errors.Is(err, store.ErrConflict) {
			t.Fatal("past calendar request accepted", err)
		}
	}
	future := schedule(t, s, alice, planned(t, s, "a", time.Hour, time.Hour), "missed")
	if _, err := s.Pool.Exec(t.Context(), "UPDATE scheduled_bookings SET starts_at=clock_timestamp()-interval '2 hours',ends_at=clock_timestamp()-interval '1 hour' WHERE id=$1", future.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Expire(t.Context()); err != nil {
		t.Fatal(err)
	}
	missed := scheduledRow(t, s, future.ID)
	if missed.State != "COMPLETED" || missed.SessionID != "" || len(ownedSessions(t, s, alice)) != 0 {
		t.Fatal("backend restart gap created expired access")
	}
}

func TestScheduledDistinctConcurrentRequestsNeverDoubleBook(t *testing.T) {
	s, dsn := testutil.Database(t)
	register(t, s, "a")
	other, err := store.Open(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Pool.Close()
	req := planned(t, s, "a", time.Hour, time.Hour)
	var successes atomic.Int64
	var wg sync.WaitGroup
	for i := range 24 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			db := s
			if i%2 == 1 {
				db = other
			}
			if _, _, err := db.CreateScheduledBooking(context.Background(), identity(fmt.Sprintf("dev-%d", i)), req, fmt.Sprintf("request-%d", i)); err == nil {
				successes.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if successes.Load() != 1 {
		t.Fatal("calendar concurrent exclusive window double-booked", successes.Load())
	}
}

func TestScheduledPolicyChangesAndActivityRespectFixedEnds(t *testing.T) {
	s, _ := testutil.Database(t)
	register(t, s, "a")
	alice, bob := identity("alice"), identity("bob")
	current, _, err := s.Book(t.Context(), alice, model.Booking{Cluster: "a"}, "now")
	if err != nil {
		t.Fatal(err)
	}
	future := schedule(t, s, bob, planned(t, s, "a", time.Hour, time.Hour), "later")
	admin := identity("admin")
	admin.Admin = true
	grace := 8 * time.Hour
	if err = s.UpdateReservationPolicy(t.Context(), admin, nil, &grace, "longer idle allowance"); err != nil {
		t.Fatal(err)
	}
	profile, err := s.Profile(t.Context(), alice)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := s.RecordPrimaryActivity(t.Context(), alice, current.ID, profile.SelectionVersion)
	if err != nil || !updated.ExpiresAt.Equal(future.StartsAt) {
		t.Fatal("activity or grace policy extended scheduled handover", err)
	}
	dueSchedule(t, s, future.ID)
	active := scheduledRow(t, s, future.ID)
	if _, err = s.Pool.Exec(t.Context(), "UPDATE sessions SET created_at=clock_timestamp()-interval '8 hours',idle_anchor_at=clock_timestamp()-interval '8 hours',last_activity_at=clock_timestamp()-interval '8 hours' WHERE id=$1", active.SessionID); err != nil {
		t.Fatal(err)
	}
	grace = time.Minute
	if err = s.UpdateReservationPolicy(t.Context(), admin, nil, &grace, "shorter idle allowance"); err != nil {
		t.Fatal(err)
	}
	if scheduledRow(t, s, future.ID).State != "ACTIVE" || !ownedSessions(t, s, bob)[0].ExpiresAt.Equal(active.EndsAt) {
		t.Fatal("idle policy shortened a committed fixed window")
	}
}

func TestScheduledCalendarRefreshNeverRevivesExpiredAdhocLease(t *testing.T) {
	s, _ := testutil.Database(t)
	register(t, s, "a")
	alice := identity("alice")
	current, _, err := s.Book(t.Context(), alice, model.Booking{Cluster: "a"}, "now")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Pool.Exec(t.Context(), "UPDATE sessions SET expires_at=clock_timestamp()-interval '1 second' WHERE id=$1", current.ID); err != nil {
		t.Fatal(err)
	}
	schedule(t, s, identity("bob"), planned(t, s, "a", time.Hour, time.Hour), "later")
	if got := ownedSessions(t, s, alice)[0]; got.State != "EXPIRED" {
		t.Fatal("calendar refreshed an already-expired access lease")
	}
}

func TestScheduledActivationHonorsMaintenanceAndExistingLifecycleHold(t *testing.T) {
	s, _ := testutil.Database(t)
	register(t, s, "a")
	alice, bob := identity("alice"), identity("bob")
	current, _, err := s.Book(t.Context(), alice, model.Booking{Cluster: "a"}, "now")
	if err != nil {
		t.Fatal(err)
	}
	webhookRule(t, s, "existing-reset", true, "cluster_idle")
	future := schedule(t, s, bob, planned(t, s, "a", time.Hour, time.Hour), "later")
	admin := identity("admin")
	admin.Admin = true
	if err = s.Maintain(t.Context(), admin, "a", true, "planned pause"); err != nil {
		t.Fatal(err)
	}
	dueSchedule(t, s, future.ID)
	if row := scheduledRow(t, s, future.ID); row.State != "BLOCKED" || !strings.Contains(row.Reason, "maintenance") {
		t.Fatal("maintenance did not block activation", row.State, row.Reason)
	}
	if err = s.Maintain(t.Context(), admin, "a", false, "pause complete"); err != nil {
		t.Fatal(err)
	}
	if row := scheduledRow(t, s, future.ID); row.State != "BLOCKED" || !strings.Contains(row.Reason, "lifecycle") {
		t.Fatal("scheduled start bypassed existing lifecycle hold", row.State, row.Reason)
	}
	jobs := webhookJobs(t, s)
	if len(jobs) != 1 || jobs[0].ClusterID != "a" {
		t.Fatal("normal old-holder release lifecycle not preserved")
	}
	if _, err = s.ResolveWebhook(t.Context(), admin, jobs[0].ID, jobs[0].State, "verified external work stopped"); err != nil {
		t.Fatal(err)
	}
	if err = s.Expire(t.Context()); err != nil {
		t.Fatal(err)
	}
	if scheduledRow(t, s, future.ID).State != "ACTIVE" {
		t.Fatal("resolved lifecycle did not unblock scheduled start")
	}
	for _, row := range ownedSessions(t, s, alice) {
		if row.ID == current.ID && row.State == "ACTIVE" {
			t.Fatal("old access survived fixed handover")
		}
	}
}

func TestScheduledPrimaryChangesImmediatelyRefreshSiblingCutoffs(t *testing.T) {
	for _, operation := range []string{"switch", "stop-primary"} {
		t.Run(operation, func(t *testing.T) {
			s, _ := testutil.Database(t)
			for _, id := range []string{"a", "b", "c"} {
				register(t, s, id)
			}
			admin := identity("admin")
			admin.Admin = true
			if err := s.UpdateSettings(t.Context(), admin, 2, "two at a time"); err != nil {
				t.Fatal(err)
			}
			alice := identity("alice")
			a, _, err := s.Book(t.Context(), alice, model.Booking{Cluster: "a"}, "a")
			if err != nil {
				t.Fatal(err)
			}
			b, _, err := s.Book(t.Context(), alice, model.Booking{Cluster: "b"}, "b")
			if err != nil {
				t.Fatal(err)
			}
			future := schedule(t, s, alice, planned(t, s, "c", time.Hour, time.Hour), "c-later")
			if operation == "switch" {
				if _, err = s.SelectPrimary(t.Context(), alice, b.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				if err = s.Stop(t.Context(), alice, a.ID, "done", false); err != nil {
					t.Fatal(err)
				}
			}
			// Read directly: a later Snapshot/reconciliation must not be needed to
			// remove a stale deadline from the newly selected/promoted primary.
			var hardB *time.Time
			if err = s.Pool.QueryRow(t.Context(), "SELECT hard_ends_at FROM sessions WHERE id=$1", b.ID).Scan(&hardB); err != nil || hardB != nil {
				t.Fatal("new primary retained stale scheduled cutoff", err)
			}
			if operation == "switch" {
				var hardA *time.Time
				if err = s.Pool.QueryRow(t.Context(), "SELECT hard_ends_at FROM sessions WHERE id=$1", a.ID).Scan(&hardA); err != nil || hardA == nil || !hardA.Equal(future.StartsAt) {
					t.Fatal("old primary did not acquire its handover cutoff", err)
				}
			}
		})
	}
}

func TestScheduledRefreshPreservesUnrelatedCommittedIdleDeadlines(t *testing.T) {
	s, _ := testutil.Database(t)
	register(t, s, "a")
	register(t, s, "b")
	admin := identity("admin")
	admin.Admin = true
	if err := s.UpdateSettings(t.Context(), admin, 2, "two at a time"); err != nil {
		t.Fatal(err)
	}
	alice := identity("alice")
	a, _, err := s.Book(t.Context(), alice, model.Booking{Cluster: "a"}, "a")
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := s.Book(t.Context(), alice, model.Booking{Cluster: "b"}, "b")
	if err != nil {
		t.Fatal(err)
	}
	var shortened time.Time
	if err = s.Pool.QueryRow(t.Context(), "UPDATE sessions SET expires_at=clock_timestamp()+interval '30 minutes' WHERE id=$1 RETURNING expires_at", b.ID).Scan(&shortened); err != nil {
		t.Fatal(err)
	}
	assertUntouched := func() {
		t.Helper()
		var after time.Time
		if err := s.Pool.QueryRow(t.Context(), "SELECT expires_at FROM sessions WHERE id=$1", b.ID).Scan(&after); err != nil || !after.Equal(shortened) {
			t.Fatal("calendar reconciliation extended an unrelated committed deadline", err)
		}
	}
	if err = s.Expire(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertUntouched()
	if _, err = s.ScheduledBookings(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertUntouched()
	if _, _, err = s.Snapshot(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertUntouched()
	profile, err := s.Profile(t.Context(), alice)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.RecordPrimaryActivity(t.Context(), alice, a.ID, profile.SelectionVersion); err != nil {
		t.Fatal(err)
	}
	assertUntouched()
}

func TestScheduledCancellingInformationalHardEndPreservesIdleDeadline(t *testing.T) {
	s, _ := testutil.Database(t)
	register(t, s, "a")
	alice, bob := identity("alice"), identity("bob")
	a, _, err := s.Book(t.Context(), alice, model.Booking{Cluster: "a"}, "a")
	if err != nil {
		t.Fatal(err)
	}
	var shortened time.Time
	if err = s.Pool.QueryRow(t.Context(), "UPDATE sessions SET expires_at=clock_timestamp()+interval '30 minutes' WHERE id=$1 RETURNING expires_at", a.ID).Scan(&shortened); err != nil {
		t.Fatal(err)
	}
	future := schedule(t, s, bob, planned(t, s, "a", time.Hour, time.Hour), "later")
	var before time.Time
	var hard *time.Time
	if err = s.Pool.QueryRow(t.Context(), "SELECT expires_at,hard_ends_at FROM sessions WHERE id=$1", a.ID).Scan(&before, &hard); err != nil || !before.Equal(shortened) || hard == nil || !hard.Equal(future.StartsAt) {
		t.Fatal("informational hard end changed idle expiry", err)
	}
	if err = s.CancelScheduledBooking(t.Context(), bob, future.ID, ""); err != nil {
		t.Fatal(err)
	}
	var after time.Time
	if err = s.Pool.QueryRow(t.Context(), "SELECT expires_at,hard_ends_at FROM sessions WHERE id=$1", a.ID).Scan(&after, &hard); err != nil || !after.Equal(shortened) || hard != nil {
		t.Fatal("cancelling an informational cutoff extended idle expiry", err)
	}
}
