package store

import (
	"testing"
	"time"

	"devctx.local/devctx/internal/model"
)

func TestScheduledPeakUsesHalfOpenConcurrentWindows(t *testing.T) {
	at := time.Date(2030, 1, 7, 9, 0, 0, 0, time.UTC)
	window := func(owner, state string, start, end time.Duration) model.ScheduledBooking {
		return model.ScheduledBooking{Owner: owner, State: state, StartsAt: at.Add(start), EndsAt: at.Add(end)}
	}
	rows := []model.ScheduledBooking{window("alice", "SCHEDULED", 0, 2*time.Hour), window("alice", "ACTIVE", time.Hour, 3*time.Hour), window("bob", "SCHEDULED", 0, 10*time.Hour), window("alice", "CANCELLED", 0, 10*time.Hour)}
	for _, tt := range []struct {
		name       string
		start, end time.Duration
		additional bool
		want       int
	}{
		{"existing peak", 0, 4 * time.Hour, false, 2},
		{"candidate overlap", 90 * time.Minute, 100 * time.Minute, true, 3},
		{"adjacent end", 3 * time.Hour, 4 * time.Hour, true, 1},
		{"boundary handoff", 2 * time.Hour, 3 * time.Hour, true, 2},
		{"past untouched", -2 * time.Hour, -time.Hour, false, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := schedulePeak(rows, "alice", at.Add(tt.start), at.Add(tt.end), tt.additional); got != tt.want {
				t.Fatal(got, tt.want)
			}
		})
	}
}

func TestScheduledHashCanonicalizesOffsetsAndDatabasePrecision(t *testing.T) {
	start := time.Date(2030, 1, 7, 9, 0, 0, 123456000, time.UTC)
	first := model.ScheduleRequest{Cluster: "a", StartsAt: start, EndsAt: start.Add(time.Hour), Timezone: "Europe/Stockholm"}
	same := first
	same.StartsAt = start.In(time.FixedZone("offset", 3600)).Add(100 * time.Nanosecond)
	same.EndsAt = first.EndsAt.In(time.FixedZone("offset", 3600)).Add(100 * time.Nanosecond)
	if scheduleHash(first) != scheduleHash(same) {
		t.Fatal("equivalent UTC/database instants produced different retry identities")
	}
	changed := first
	changed.EndsAt = changed.EndsAt.Add(time.Microsecond)
	if scheduleHash(first) == scheduleHash(changed) {
		t.Fatal("different fixed end reused retry identity")
	}
	changed = first
	changed.Timezone = "UTC"
	if scheduleHash(first) == scheduleHash(changed) {
		t.Fatal("changed display timezone reused retry identity")
	}
}
