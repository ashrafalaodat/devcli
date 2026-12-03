package model

import (
	"fmt"
	"strings"
	"time"
	_ "time/tzdata"
)

// ScheduleRequest describes one fixed, exclusive calendar window. The timezone
// is retained for presentation; all instants are normalized to server UTC.
type ScheduleRequest struct {
	Cluster  string            `json:"cluster,omitempty"`
	Selector map[string]string `json:"selector,omitempty"`
	StartsAt time.Time         `json:"starts_at"`
	EndsAt   time.Time         `json:"ends_at"`
	Timezone string            `json:"timezone"`
}

type ScheduledBooking struct {
	ID          string     `json:"id"`
	Owner       string     `json:"owner"`
	Name        string     `json:"name"`
	DisplayName string     `json:"display_name"`
	Email       string     `json:"email,omitempty"`
	Cluster     string     `json:"cluster"`
	StartsAt    time.Time  `json:"starts_at"`
	EndsAt      time.Time  `json:"ends_at"`
	Timezone    string     `json:"timezone"`
	State       string     `json:"state"`
	SessionID   string     `json:"session_id,omitempty"`
	Reason      string     `json:"reason"`
	CreatedAt   time.Time  `json:"created_at"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`
}

// ValidateScheduleRequest checks shape only. New requests are additionally
// checked against the database clock, after durable idempotency replay.
func ValidateScheduleRequest(v ScheduleRequest) error {
	if len(v.Cluster) > 128 || strings.TrimSpace(v.Cluster) != v.Cluster {
		return fmt.Errorf("cluster must be an ID or display name of at most 128 bytes")
	}
	if err := ValidateLabels(v.Selector); err != nil {
		return err
	}
	if v.StartsAt.IsZero() || v.EndsAt.IsZero() || !v.EndsAt.After(v.StartsAt) {
		return fmt.Errorf("starts_at and ends_at must describe a positive fixed window")
	}
	if v.Timezone == "" || v.Timezone == "Local" || len(v.Timezone) > 100 {
		return fmt.Errorf("an explicit IANA timezone is required")
	}
	if _, err := time.LoadLocation(v.Timezone); err != nil {
		return fmt.Errorf("timezone must be a supported IANA name, for example Europe/Stockholm")
	}
	return nil
}
