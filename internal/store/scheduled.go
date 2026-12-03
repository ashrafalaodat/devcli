package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"devctx.local/devctx/internal/model"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

const liveSchedules = "state IN ('SCHEDULED','BLOCKED','ACTIVE')"

const scheduleColumns = `id,owner_id,identity,cluster_id,starts_at,ends_at,timezone,state,COALESCE(session_id,''),reason,created_at,ended_at`

type scheduleScanner interface{ Scan(...any) error }

func scanSchedule(row scheduleScanner) (model.ScheduledBooking, error) {
	var v model.ScheduledBooking
	var identity []byte
	err := row.Scan(&v.ID, &v.Owner, &identity, &v.Cluster, &v.StartsAt, &v.EndsAt, &v.Timezone, &v.State, &v.SessionID, &v.Reason, &v.CreatedAt, &v.EndedAt)
	if err != nil {
		return v, err
	}
	var u model.Identity
	if err = json.Unmarshal(identity, &u); err != nil {
		return v, err
	}
	v.Name, v.DisplayName, v.Email = u.Name, u.DisplayName, u.Email
	return v, nil
}
func (t *Tx) scheduledBookings(ctx context.Context) ([]model.ScheduledBooking, error) {
	return t.readScheduled(ctx, false)
}

func (t *Tx) readScheduled(ctx context.Context, onlyLive bool) ([]model.ScheduledBooking, error) {
	query := "SELECT " + scheduleColumns + " FROM scheduled_bookings"
	if onlyLive {
		query += " WHERE " + liveSchedules
	}
	rows, err := t.Query(ctx, query+" ORDER BY starts_at,id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.ScheduledBooking{}
	for rows.Next() {
		v, e := scanSchedule(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (s *Store) ScheduledBookings(ctx context.Context) ([]model.ScheduledBooking, error) {
	var out []model.ScheduledBooking
	err := s.update(ctx, func(t *Tx) error {
		if err := t.expire(ctx); err != nil {
			return err
		}
		var err error
		out, err = t.scheduledBookings(ctx)
		return err
	})
	return out, err
}

func scheduleHash(v model.ScheduleRequest) string {
	v.StartsAt, v.EndsAt = v.StartsAt.UTC().Truncate(time.Microsecond), v.EndsAt.UTC().Truncate(time.Microsecond)
	raw, _ := json.Marshal(v)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// CreateScheduledBooking resolves the selector now and reserves that physical
// registration's future window. Current occupancy/health is not a forecast of
// its future readiness; activation rechecks every required protection.
func (s *Store) CreateScheduledBooking(ctx context.Context, u model.Identity, v model.ScheduleRequest, key string) (model.ScheduledBooking, bool, error) {
	var out model.ScheduledBooking
	var created bool
	v.StartsAt, v.EndsAt = v.StartsAt.UTC().Truncate(time.Microsecond), v.EndsAt.UTC().Truncate(time.Microsecond)
	if err := model.ValidateScheduleRequest(v); err != nil {
		return out, false, fmt.Errorf("%w: %s", ErrConflict, err)
	}
	if strings.TrimSpace(key) == "" || len(key) > 128 {
		return out, false, fmt.Errorf("%w: an idempotency key of 1 through 128 bytes is required", ErrConflict)
	}
	hash := scheduleHash(v)
	var resultErr error
	err := s.update(ctx, func(t *Tx) error {
		if err := t.expire(ctx); err != nil {
			return err
		}
		var oldHash string
		err := t.QueryRow(ctx, "SELECT request_hash FROM scheduled_bookings WHERE owner_id=$1 AND idempotency_key=$2", u.Key(), key).Scan(&oldHash)
		if err == nil {
			if oldHash != hash {
				resultErr = ErrKey
				return nil
			}
			out, err = scanSchedule(t.QueryRow(ctx, "SELECT "+scheduleColumns+" FROM scheduled_bookings WHERE owner_id=$1 AND idempotency_key=$2", u.Key(), key))
			return err
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		now, err := t.now(ctx)
		if err != nil {
			return err
		}
		if !v.StartsAt.After(now) {
			resultErr = fmt.Errorf("%w: starts_at must be in the future", ErrConflict)
			return nil
		}
		if err = t.observeIdentity(ctx, u); err != nil {
			return err
		}
		var limit int
		if err = t.QueryRow(ctx, "SELECT COALESCE(d.max_bookings_override,a.default_max_bookings) FROM developers d CROSS JOIN application_settings a WHERE d.owner_id=$1", u.Key()).Scan(&limit); err != nil {
			return err
		}
		schedules, err := t.readScheduled(ctx, true)
		if err != nil {
			return err
		}
		if schedulePeak(schedules, u.Key(), v.StartsAt, v.EndsAt, true) > limit {
			resultErr = fmt.Errorf("%w: this window exceeds your limit of %d simultaneous scheduled clusters", ErrBookingLimit, limit)
			return nil
		}
		sessions, err := t.sessions(ctx)
		if err != nil {
			return err
		}
		clusters, err := t.clusters(ctx, sessions)
		if err != nil {
			return err
		}
		sort.Slice(clusters, func(i, j int) bool { return clusters[i].ID < clusters[j].ID })
		target := ""
		for _, c := range clusters {
			if c.Maintenance || !model.Match(c, model.Booking{Cluster: v.Cluster, Selector: v.Selector}) {
				continue
			}
			overlaps := false
			for _, other := range schedules {
				if other.Cluster == c.ID && scheduleLive(other.State) && other.StartsAt.Before(v.EndsAt) && v.StartsAt.Before(other.EndsAt) {
					overlaps = true
					break
				}
			}
			if !overlaps {
				target = c.ID
				break
			}
		}
		if target == "" {
			resultErr = fmt.Errorf("%w: no matching live cluster has an unreserved window; choose another cluster or time", ErrConflict)
			return nil
		}
		identity, err := json.Marshal(u)
		if err != nil {
			return err
		}
		out = model.ScheduledBooking{ID: "sb-" + uuid.NewString(), Owner: u.Key(), Name: u.Name, DisplayName: u.DisplayName, Email: u.Email, Cluster: target, StartsAt: v.StartsAt, EndsAt: v.EndsAt, Timezone: v.Timezone, State: "SCHEDULED", Reason: "exclusive scheduled window; workloads remain for the next developer", CreatedAt: now}
		if _, err = t.Exec(ctx, `INSERT INTO scheduled_bookings(id,owner_id,identity,cluster_id,starts_at,ends_at,timezone,state,reason,created_at,idempotency_key,request_hash)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)`, out.ID, out.Owner, identity, out.Cluster, out.StartsAt, out.EndsAt, out.Timezone, out.State, out.Reason, out.CreatedAt, key, hash); err != nil {
			return err
		}
		if err = t.refreshScheduledCutoffs(ctx); err != nil {
			return err
		}
		if err = t.audit(ctx, u.Key(), "schedule_create", out.ID, "exclusive scheduled window confirmed; workloads retained"); err != nil {
			return err
		}
		created = true
		return nil
	})
	if err == nil {
		err = resultErr
	}
	return out, created, err
}

func scheduleLive(state string) bool {
	return state == "SCHEDULED" || state == "BLOCKED" || state == "ACTIVE"
}

// schedulePeak counts half-open intervals. Adjacent windows never overlap.
func schedulePeak(schedules []model.ScheduledBooking, owner string, start, end time.Time, additional bool) int {
	type edge struct {
		at    time.Time
		delta int
	}
	edges := []edge{}
	if additional {
		edges = append(edges, edge{start, 1}, edge{end, -1})
	}
	for _, v := range schedules {
		if v.Owner != owner || !scheduleLive(v.State) || !v.StartsAt.Before(end) || !start.Before(v.EndsAt) {
			continue
		}
		a, b := v.StartsAt, v.EndsAt
		if a.Before(start) {
			a = start
		}
		if b.After(end) {
			b = end
		}
		edges = append(edges, edge{a, 1}, edge{b, -1})
	}
	sort.Slice(edges, func(i, j int) bool {
		if edges[i].at.Equal(edges[j].at) {
			return edges[i].delta < edges[j].delta
		}
		return edges[i].at.Before(edges[j].at)
	})
	current, peak := 0, 0
	for _, e := range edges {
		current += e.delta
		if current > peak {
			peak = current
		}
	}
	return peak
}
func (t *Tx) validateScheduledLimit(ctx context.Context, owner string, limit int) error {
	now, err := t.now(ctx)
	if err != nil {
		return err
	}
	schedules, err := t.readScheduled(ctx, true)
	if err != nil {
		return err
	}
	end := now
	for _, v := range schedules {
		if v.Owner == owner && scheduleLive(v.State) && v.EndsAt.After(end) {
			end = v.EndsAt
		}
	}
	if schedulePeak(schedules, owner, now, end, false) > limit {
		return fmt.Errorf("%w: confirmed scheduled windows exceed the proposed limit of %d; cancel overlapping windows before lowering the limit", ErrConflict, limit)
	}
	return nil
}

func (s *Store) CancelScheduledBooking(ctx context.Context, u model.Identity, id, reason string) error {
	return s.update(ctx, func(t *Tx) error {
		if err := t.expire(ctx); err != nil {
			return err
		}
		v, err := scanSchedule(t.QueryRow(ctx, "SELECT "+scheduleColumns+" FROM scheduled_bookings WHERE id=$1 FOR UPDATE", id))
		if err != nil {
			return err
		}
		if v.Owner != u.Key() && !u.Admin {
			return ErrForbidden
		}
		reason = strings.TrimSpace(reason)
		if v.Owner != u.Key() && (reason == "" || len(reason) > 1000) {
			return fmt.Errorf("%w: an administrator cancelling another developer's booking must provide an audit reason", ErrConflict)
		}
		if len(reason) > 1000 {
			return fmt.Errorf("%w: reason must be at most 1000 bytes", ErrConflict)
		}
		if !scheduleLive(v.State) {
			return nil
		}
		if reason == "" {
			reason = "owner cancelled scheduled booking; workloads retained"
		}
		if _, err = t.Exec(ctx, "UPDATE scheduled_bookings SET state='CANCELLED',ended_at=clock_timestamp(),reason=$2 WHERE id=$1", id, reason); err != nil {
			return err
		}
		if v.SessionID != "" {
			if err = t.stop(ctx, u, v.SessionID, reason, u.Admin); err != nil {
				return err
			}
		}
		if err = t.refreshScheduledCutoffs(ctx); err != nil {
			return err
		}
		return t.audit(ctx, u.Key(), "schedule_cancel", id, reason)
	})
}

// scheduledHardEnd computes a firm handover independently of the moving idle
// deadline. Primary-first ranking retains as many existing ad-hoc bookings as
// the owner's remaining concurrent scheduled capacity permits.
func (t *Tx) scheduledHardEnd(ctx context.Context, id, cluster, owner string) (*time.Time, error) {
	var fixed *time.Time
	err := t.QueryRow(ctx, "SELECT fixed_ends_at FROM sessions WHERE id=$1", id).Scan(&fixed)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if fixed != nil {
		return fixed, nil
	}
	now, err := t.now(ctx)
	if err != nil {
		return nil, err
	}
	schedules, err := t.readScheduled(ctx, true)
	if err != nil {
		return nil, err
	}
	var hard *time.Time
	capAt := func(at time.Time) {
		if hard == nil || at.Before(*hard) {
			copy := at
			hard = &copy
		}
	}
	boundaries := []time.Time{now}
	for _, v := range schedules {
		if !scheduleLive(v.State) || !v.EndsAt.After(now) {
			continue
		}
		if v.Cluster == cluster {
			capAt(v.StartsAt)
		}
		if v.Owner == owner && v.StartsAt.After(now) {
			boundaries = append(boundaries, v.StartsAt)
		}
	}
	var limit int
	if err = t.QueryRow(ctx, "SELECT COALESCE(d.max_bookings_override,a.default_max_bookings) FROM developers d CROSS JOIN application_settings a WHERE d.owner_id=$1", owner).Scan(&limit); err != nil {
		return nil, err
	}
	rows, err := t.Query(ctx, `SELECT s.id FROM sessions s LEFT JOIN developers d ON d.owner_id=s.owner_id
 CROSS JOIN application_settings a WHERE s.owner_id=$1 AND s.state='ACTIVE' AND s.expires_at>clock_timestamp() AND s.fixed_ends_at IS NULL
 AND GREATEST(s.created_at,s.idle_anchor_at,s.last_activity_at)+make_interval(secs=>a.inactivity_grace_seconds)>clock_timestamp()
 ORDER BY COALESCE(d.primary_session_id=s.id,false) DESC,s.created_at,s.id`, owner)
	if err != nil {
		return nil, err
	}
	rank, count := 0, 0
	for rows.Next() {
		var current string
		if err = rows.Scan(&current); err != nil {
			rows.Close()
			return nil, err
		}
		count++
		if current == id {
			rank = count
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	if rank == 0 {
		rank = count + 1
	} // A not-yet-inserted ad-hoc request ranks last.
	sort.Slice(boundaries, func(i, j int) bool { return boundaries[i].Before(boundaries[j]) })
	for _, at := range boundaries {
		scheduled := 0
		for _, v := range schedules {
			if v.Owner == owner && scheduleLive(v.State) && !v.StartsAt.After(at) && v.EndsAt.After(at) {
				scheduled++
			}
		}
		if scheduled > 0 && rank > limit-scheduled {
			capAt(at)
			break
		}
	}
	return hard, nil
}

func (t *Tx) scheduledSessionDeadline(ctx context.Context, id, cluster, owner string, desired time.Time) (time.Time, error) {
	var fixed *time.Time
	err := t.QueryRow(ctx, "SELECT fixed_ends_at FROM sessions WHERE id=$1", id).Scan(&fixed)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, err
	}
	if fixed != nil {
		return *fixed, nil
	}
	hard, err := t.scheduledHardEnd(ctx, id, cluster, owner)
	if err != nil {
		return time.Time{}, err
	}
	if hard != nil && hard.Before(desired) {
		return *hard, nil
	}
	return desired, nil
}

// refreshScheduledCutoffs applies calendar caps without treating reconciliation
// or status reads as activity. A lifted cap restores the true activity deadline
// only when that cap actually determined the previously committed expiry.
func (t *Tx) refreshScheduledCutoffs(ctx context.Context) error {
	rows, err := t.Query(ctx, `SELECT s.id,s.cluster_id,s.owner_id,s.fixed_ends_at,s.expires_at,s.hard_ends_at,
 GREATEST(s.created_at,s.idle_anchor_at,s.last_activity_at)+make_interval(secs=>a.inactivity_grace_seconds)
 FROM sessions s CROSS JOIN application_settings a WHERE s.state='ACTIVE' AND s.expires_at>clock_timestamp() ORDER BY s.created_at,s.id`)
	if err != nil {
		return err
	}
	type item struct {
		id, cluster, owner        string
		fixed, previousHard       *time.Time
		current, activityDeadline time.Time
	}
	items := []item{}
	for rows.Next() {
		var v item
		if err = rows.Scan(&v.id, &v.cluster, &v.owner, &v.fixed, &v.current, &v.previousHard, &v.activityDeadline); err != nil {
			rows.Close()
			return err
		}
		items = append(items, v)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	sameTime := func(a, b *time.Time) bool { return a == nil && b == nil || a != nil && b != nil && a.Equal(*b) }
	for _, v := range items {
		var hard *time.Time
		desired := v.current
		if v.fixed != nil {
			hard = v.fixed
			desired = *v.fixed
		} else {
			hard, err = t.scheduledHardEnd(ctx, v.id, v.cluster, v.owner)
			if err != nil {
				return err
			}
			if v.previousHard != nil && v.current.Equal(*v.previousHard) && !sameTime(hard, v.previousHard) {
				desired = v.activityDeadline
			}
			if hard != nil && hard.Before(desired) {
				desired = *hard
			}
		}
		if desired.Equal(v.current) && sameTime(hard, v.previousHard) {
			continue
		}
		if _, err = t.Exec(ctx, "UPDATE sessions SET expires_at=$2,hard_ends_at=$3 WHERE id=$1 AND state='ACTIVE'", v.id, desired, hard); err != nil {
			return err
		}
	}
	return nil
}

// reconcileScheduled runs under the common reservation lock, after normal
// expiry. It never calls expire recursively and performs no Kubernetes calls.
func (t *Tx) reconcileScheduled(ctx context.Context) error {
	now, err := t.now(ctx)
	if err != nil {
		return err
	}
	schedules, err := t.readScheduled(ctx, true)
	if err != nil {
		return err
	}
	for _, v := range schedules {
		if !scheduleLive(v.State) {
			continue
		}
		if !v.EndsAt.After(now) {
			if _, err = t.Exec(ctx, "UPDATE scheduled_bookings SET state='COMPLETED',ended_at=$2,reason='scheduled window ended; gateway access ends and workloads remain' WHERE id=$1", v.ID, now); err != nil {
				return err
			}
			if err = t.audit(ctx, "system", "schedule_complete", v.ID, "fixed scheduled window ended; workloads and personal tokens retained"); err != nil {
				return err
			}
			continue
		}
		if v.State == "ACTIVE" {
			var state string
			if err = t.QueryRow(ctx, "SELECT state FROM sessions WHERE id=$1", v.SessionID).Scan(&state); err != nil {
				return err
			}
			if state != "ACTIVE" {
				if _, err = t.Exec(ctx, "UPDATE scheduled_bookings SET state='CANCELLED',ended_at=$2,reason='linked booking was released; calendar window freed' WHERE id=$1", v.ID, now); err != nil {
					return err
				}
				if err = t.audit(ctx, "system", "schedule_cancel", v.ID, "linked booking ended early; scheduled window freed"); err != nil {
					return err
				}
			}
			continue
		}
		if v.StartsAt.After(now) {
			continue
		}
		cluster, err := t.cluster(ctx, v.Cluster)
		if err != nil {
			return err
		}
		reason := ""
		switch {
		case cluster.DeregisteredAt != nil:
			reason = "registered cluster was removed"
		case cluster.Maintenance:
			reason = "cluster is in maintenance"
		case cluster.LifecycleHolds > 0:
			reason = "waiting for configured lifecycle work to finish"
		case !cluster.HealthEligible(now):
			reason = "waiting for fresh passing cluster health checks"
		case len(cluster.Participants) > 0:
			reason = "waiting for previous booking access to end"
		}
		var limit, held int
		if err = t.QueryRow(ctx, "SELECT COALESCE(d.max_bookings_override,a.default_max_bookings),(SELECT count(*) FROM sessions WHERE owner_id=$1 AND state='ACTIVE') FROM developers d CROSS JOIN application_settings a WHERE d.owner_id=$1", v.Owner).Scan(&limit, &held); err != nil {
			return err
		}
		if reason == "" && held >= limit {
			reason = "waiting for the developer's concurrent booking capacity"
		}
		if reason != "" {
			if v.State != "BLOCKED" || v.Reason != reason {
				if _, err = t.Exec(ctx, "UPDATE scheduled_bookings SET state='BLOCKED',reason=$2 WHERE id=$1", v.ID, reason); err != nil {
					return err
				}
				if err = t.audit(ctx, "system", "schedule_blocked", v.ID, reason); err != nil {
					return err
				}
			}
			continue
		}
		var identity []byte
		if err = t.QueryRow(ctx, "SELECT identity FROM scheduled_bookings WHERE id=$1", v.ID).Scan(&identity); err != nil {
			return err
		}
		sessionID := "s-" + uuid.NewString()
		if _, err = t.Exec(ctx, `INSERT INTO sessions(id,owner_id,identity,cluster_id,state,created_at,idle_anchor_at,expires_at,fixed_ends_at,hard_ends_at,reason)
 VALUES($1,$2,$3,$4,'ACTIVE',$5,$5,$6,$6,$6,'exclusive scheduled booking; fixed end; workloads retained')`, sessionID, v.Owner, identity, v.Cluster, now, v.EndsAt); err != nil {
			return err
		}
		if _, err = t.Exec(ctx, "UPDATE clusters SET controller_session=$2,shareable=false WHERE id=$1", v.Cluster, sessionID); err != nil {
			return err
		}
		if _, err = t.Exec(ctx, "UPDATE scheduled_bookings SET state='ACTIVE',session_id=$2,reason='exclusive scheduled window active; fixed end regardless of inactivity' WHERE id=$1", v.ID, sessionID); err != nil {
			return err
		}
		if err = t.repairPrimary(ctx, v.Owner); err != nil {
			return err
		}
		if err = t.audit(ctx, "system", "schedule_activate", v.ID, "scheduled booking activated; original primary preserved if still valid; no Kubernetes mutation"); err != nil {
			return err
		}
		if err = t.audit(ctx, v.Owner, "book", sessionID, "exclusive scheduled booking; fixed end; workloads retained"); err != nil {
			return err
		}
	}
	return nil
}
