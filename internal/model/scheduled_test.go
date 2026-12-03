package model

import (
	"testing"
	"time"
)

func TestValidateScheduleRequest(t *testing.T) {
	now := time.Now().UTC()
	valid := ScheduleRequest{Cluster: "a", StartsAt: now.Add(time.Hour), EndsAt: now.Add(2 * time.Hour), Timezone: "Europe/Stockholm"}
	if err := ValidateScheduleRequest(valid); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*ScheduleRequest){
		func(v *ScheduleRequest) { v.StartsAt = time.Time{} }, func(v *ScheduleRequest) { v.EndsAt = v.StartsAt },
		func(v *ScheduleRequest) { v.Timezone = "" }, func(v *ScheduleRequest) { v.Timezone = "Local" }, func(v *ScheduleRequest) { v.Timezone = "Unknown/Place" },
		func(v *ScheduleRequest) { v.Cluster = " a " }, func(v *ScheduleRequest) { v.Selector = map[string]string{"bad key": "value"} },
	} {
		invalid := valid
		change(&invalid)
		if ValidateScheduleRequest(invalid) == nil {
			t.Fatal("invalid schedule accepted")
		}
	}
}
