package cli

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"text/tabwriter"
	"time"

	"devctl.local/devctl/internal/model"
	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

func scheduleSelector(fields []string) (map[string]string, error) {
	labels := map[string]string{}
	for _, field := range fields {
		key, value, ok := strings.Cut(strings.TrimSpace(field), "=")
		if !ok || key == "" {
			return nil, errors.New("schedule selectors must be key=value pairs")
		}
		if _, found := labels[key]; found {
			return nil, errors.New("schedule selector contains a duplicate label key")
		}
		labels[key] = value
	}
	return labels, model.ValidateLabels(labels)
}

func (c *Client) addScheduledCommands(root *cobra.Command) {
	var cluster, starts, ends, timezone, idempotency string
	var selectors []string
	create := &cobra.Command{
		Use: "schedule", Short: "Reserve an exclusive cluster for a future fixed time window", Args: cobra.NoArgs,
		Long: "Reserve a cluster in advance. Use RFC3339 timestamps with an explicit UTC offset and an IANA display timezone. The fixed window stays reserved despite inactivity and ends at the selected time. Kubernetes workloads remain for the next developer.",
		RunE: func(cmd *cobra.Command, args []string) error {
			begin, err := time.Parse(time.RFC3339, starts)
			if err != nil {
				return errors.New("--start must be an RFC3339 timestamp with an offset, for example 2026-12-07T09:00:00+01:00")
			}
			finish, err := time.Parse(time.RFC3339, ends)
			if err != nil || !finish.After(begin) {
				return errors.New("--end must be an RFC3339 timestamp after --start")
			}
			if begin.IsZero() || idempotency == "" && !begin.After(time.Now()) {
				return errors.New("--start must be in the future")
			}
			cluster = strings.TrimSpace(cluster)
			labels, err := scheduleSelector(selectors)
			if err != nil {
				return err
			}
			request := model.ScheduleRequest{Cluster: cluster, Selector: labels, StartsAt: begin, EndsAt: finish, Timezone: timezone}
			if err = model.ValidateScheduleRequest(request); err != nil {
				return err
			}
			key := idempotency
			if key == "" {
				key = uuid.NewString()
			}
			if strings.TrimSpace(key) == "" || len(key) > 128 {
				return errors.New("--idempotency-key must contain 1 through 128 bytes")
			}
			fmt.Fprintln(c.Err, "Request idempotency key:", key)
			var booking model.ScheduledBooking
			if err = c.request(cmd.Context(), "POST", "/v1/scheduled-bookings", request, key, &booking); err != nil {
				return err
			}
			fmt.Fprintln(c.Err, "Time window reserved. Your current primary and kubeconfig are unchanged.")
			return c.print(booking)
		},
	}
	create.Flags().StringVar(&cluster, "cluster", "", "Cluster ID or display name; otherwise choose automatically")
	create.Flags().StringSliceVarP(&selectors, "selector", "l", nil, "Required equality labels, e.g. region=eu,type=test")
	create.Flags().StringVar(&starts, "start", "", "Start timestamp with UTC offset (RFC3339)")
	create.Flags().StringVar(&ends, "end", "", "End timestamp with UTC offset (RFC3339)")
	create.Flags().StringVar(&timezone, "timezone", "UTC", "IANA timezone used to display the reservation")
	create.Flags().StringVar(&idempotency, "idempotency-key", "", "Reuse this key when retrying the same scheduled reservation")
	create.MarkFlagRequired("start")
	create.MarkFlagRequired("end")
	root.AddCommand(create)

	var all bool
	list := &cobra.Command{Use: "schedules", Short: "List your scheduled reservations", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		var bookings []model.ScheduledBooking
		if err := c.request(cmd.Context(), "GET", "/v1/scheduled-bookings", nil, "", &bookings); err != nil {
			return err
		}
		if !all {
			var identity model.Identity
			if err := c.request(cmd.Context(), "GET", "/v1/whoami", nil, "", &identity); err != nil {
				return err
			}
			own := []model.ScheduledBooking{}
			for _, booking := range bookings {
				if booking.Owner == identity.Key() {
					own = append(own, booking)
				}
			}
			bookings = own
		}
		if c.JSON {
			return c.print(bookings)
		}
		out := tabwriter.NewWriter(c.Out, 0, 4, 2, ' ', 0)
		fmt.Fprintln(out, "ID\tCLUSTER\tOWNER\tSTART\tEND\tTIMEZONE\tSTATE\tREASON")
		for _, booking := range bookings {
			location, err := time.LoadLocation(booking.Timezone)
			if err != nil {
				location = time.UTC
			}
			name := booking.DisplayName
			if name == "" {
				name = booking.Name
			}
			fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", booking.ID, booking.Cluster, name, booking.StartsAt.In(location).Format(time.RFC3339), booking.EndsAt.In(location).Format(time.RFC3339), booking.Timezone, booking.State, booking.Reason)
		}
		return out.Flush()
	}}
	list.Flags().BoolVar(&all, "all", false, "Include the team's scheduled reservations")
	root.AddCommand(list)

	var reason string
	cancel := &cobra.Command{Use: "cancel SCHEDULE_ID", Short: "Cancel a scheduled reservation without deleting workloads", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if !healthClusterID.MatchString(args[0]) {
			return errors.New("a valid scheduled booking ID is required")
		}
		reason = strings.TrimSpace(reason)
		if len(reason) > 1000 {
			return errors.New("--reason must contain at most 1000 bytes")
		}
		var result any
		if err := c.request(cmd.Context(), "POST", "/v1/scheduled-bookings/"+url.PathEscape(args[0])+"/cancel", map[string]string{"reason": reason}, "", &result); err != nil {
			return err
		}
		return c.print(result)
	}}
	cancel.Flags().StringVar(&reason, "reason", "", "Audit reason (required for administrator cancellation)")
	root.AddCommand(cancel)
}
