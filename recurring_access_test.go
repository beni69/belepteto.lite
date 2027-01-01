package main

import (
	"errors"
	"testing"
	"time"
)

func TestRecurringAccessScheduleBoundariesAndWeekdays(t *testing.T) {
	schedule := RecurringAccessSchedule{
		WeekdayMask: 1 << uint(time.Monday),
		StartMinute: 9 * 60,
		EndMinute:   17 * 60,
		FromDate:    "2026-01-05",
		ToDate:      "2026-01-11",
		TimeZone:    "UTC",
	}
	checks := []struct {
		at   time.Time
		want bool
	}{
		{at: time.Date(2026, 1, 5, 8, 59, 0, 0, time.UTC), want: false},
		{at: time.Date(2026, 1, 5, 9, 0, 0, 0, time.UTC), want: true},
		{at: time.Date(2026, 1, 5, 16, 59, 0, 0, time.UTC), want: true},
		{at: time.Date(2026, 1, 5, 17, 0, 0, 0, time.UTC), want: false},
		{at: time.Date(2026, 1, 6, 10, 0, 0, 0, time.UTC), want: false},
		{at: time.Date(2026, 1, 12, 10, 0, 0, 0, time.UTC), want: false},
	}
	for _, check := range checks {
		got, err := schedule.ActiveAt(check.at)
		if err != nil {
			t.Fatalf("ActiveAt(%s): %v", check.at, err)
		}
		if got != check.want {
			t.Errorf("ActiveAt(%s) = %v, want %v", check.at, got, check.want)
		}
	}
}

func TestRecurringAccessScheduleOvernightEndsAfterFinalStartDate(t *testing.T) {
	schedule := RecurringAccessSchedule{
		WeekdayMask: 1 << uint(time.Sunday),
		StartMinute: 22 * 60,
		EndMinute:   2 * 60,
		FromDate:    "2026-01-04",
		ToDate:      "2026-01-04",
		TimeZone:    "UTC",
	}
	checks := []struct {
		at   time.Time
		want bool
	}{
		{at: time.Date(2026, 1, 4, 21, 59, 0, 0, time.UTC), want: false},
		{at: time.Date(2026, 1, 4, 22, 0, 0, 0, time.UTC), want: true},
		{at: time.Date(2026, 1, 5, 1, 59, 0, 0, time.UTC), want: true},
		{at: time.Date(2026, 1, 5, 2, 0, 0, 0, time.UTC), want: false},
		{at: time.Date(2026, 1, 11, 22, 0, 0, 0, time.UTC), want: false},
	}
	for _, check := range checks {
		got, err := schedule.ActiveAt(check.at)
		if err != nil {
			t.Fatalf("ActiveAt(%s): %v", check.at, err)
		}
		if got != check.want {
			t.Errorf("ActiveAt(%s) = %v, want %v", check.at, got, check.want)
		}
	}
}

func TestRecurringAccessScheduleUsesLocalWallClockAcrossDST(t *testing.T) {
	schedule := RecurringAccessSchedule{
		WeekdayMask: 1 << uint(time.Sunday),
		StartMinute: 2*60 + 30,
		EndMinute:   4 * 60,
		FromDate:    "2026-03-29",
		ToDate:      "2026-03-29",
		TimeZone:    "Europe/Budapest",
	}
	checks := []struct {
		at   time.Time
		want bool
	}{
		// Budapest jumps from 01:59 to 03:00 local on this date. The window
		// starts at the first valid wall-clock time after the gap.
		{at: time.Date(2026, 3, 29, 0, 59, 0, 0, time.UTC), want: false},
		{at: time.Date(2026, 3, 29, 1, 0, 0, 0, time.UTC), want: true},
		{at: time.Date(2026, 3, 29, 2, 0, 0, 0, time.UTC), want: false},

		// On the autumn transition, the repeated 02:30-03:30 wall-clock range
		// is active in both occurrences of the local hour.
		{at: time.Date(2026, 10, 25, 0, 45, 0, 0, time.UTC), want: true},
	}
	for _, check := range checks {
		if check.at.Month() == time.October {
			schedule.FromDate = "2026-10-25"
			schedule.ToDate = "2026-10-25"
			schedule.EndMinute = 3*60 + 30
		}
		got, err := schedule.ActiveAt(check.at)
		if err != nil {
			t.Fatalf("ActiveAt(%s): %v", check.at, err)
		}
		if got != check.want {
			t.Errorf("ActiveAt(%s) = %v, want %v", check.at, got, check.want)
		}
	}
	schedule.StartMinute = 2*60 + 30
	schedule.EndMinute = 3*60 + 30
	for _, check := range []struct {
		at   time.Time
		want bool
	}{
		{at: time.Date(2026, 10, 25, 1, 15, 0, 0, time.UTC), want: false},
		{at: time.Date(2026, 10, 25, 1, 45, 0, 0, time.UTC), want: true},
		{at: time.Date(2026, 10, 25, 2, 30, 0, 0, time.UTC), want: false},
	} {
		got, err := schedule.ActiveAt(check.at)
		if err != nil {
			t.Fatalf("ActiveAt(%s): %v", check.at, err)
		}
		if got != check.want {
			t.Errorf("ActiveAt(%s) = %v, want %v", check.at, got, check.want)
		}
	}
}

func TestCreateAndRevokeManualRecurringAccessSchedule(t *testing.T) {
	store := newTestStore(t)
	user := &User{Email: "recurring@example.com", PasswordHash: "hash", Active: true}
	if err := store.CreateUser(user); err != nil {
		t.Fatalf("create user: %v", err)
	}
	if err := store.SetUserPermanentAccess(user.ID, false); err != nil {
		t.Fatalf("set scheduled-only access: %v", err)
	}
	schedule, err := recurringAccessScheduleFromSpec(ExternalRecurringAccessSchedule{
		DaysOfWeek: []string{"monday"},
		StartTime:  "09:00",
		EndTime:    "17:00",
		FromDate:   "2026-01-05",
		ToDate:     "2026-01-11",
		TimeZone:   "UTC",
	})
	if err != nil {
		t.Fatalf("parse schedule: %v", err)
	}
	if _, err := store.CreateManualRecurringAccessSchedule(user.ID, schedule); err != nil {
		t.Fatalf("create recurring schedule: %v", err)
	}
	activeAt := time.Date(2026, 1, 5, 10, 0, 0, 0, time.UTC)
	if got, err := store.HasActiveAccessGrant(user.ID, activeAt); err != nil || !got {
		t.Fatalf("access at active schedule time = %v, err = %v; want true", got, err)
	}
	if got, err := store.HasActiveAccessGrant(user.ID, activeAt.Add(-2*time.Hour)); err != nil || got {
		t.Fatalf("access before schedule = %v, err = %v; want false", got, err)
	}

	var stored RecurringAccessSchedule
	if err := store.db.Where("user_id = ?", user.ID).First(&stored).Error; err != nil {
		t.Fatalf("load recurring schedule: %v", err)
	}
	if err := store.RevokeRecurringAccessSchedule(stored.ID, activeAt); err != nil {
		t.Fatalf("revoke recurring schedule: %v", err)
	}
	if got, err := store.HasActiveAccessGrant(user.ID, activeAt); err != nil || got {
		t.Fatalf("access after revocation = %v, err = %v; want false", got, err)
	}
	if err := store.RevokeRecurringAccessSchedule(stored.ID, activeAt); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second revoke error = %v, want ErrNotFound", err)
	}
}

func TestInvalidRecurringAccessSchedule(t *testing.T) {
	_, err := recurringAccessScheduleFromSpec(ExternalRecurringAccessSchedule{
		DaysOfWeek: []string{"monday"},
		StartTime:  "09:00",
		EndTime:    "09:00",
		FromDate:   "2026-01-05",
		ToDate:     "2026-01-11",
		TimeZone:   "UTC",
	})
	if !errors.Is(err, ErrInvalidRecurringAccessSchedule) {
		t.Fatalf("same start/end error = %v, want ErrInvalidRecurringAccessSchedule", err)
	}
	_, err = recurringAccessScheduleFromSpec(ExternalRecurringAccessSchedule{
		DaysOfWeek: []string{"monday"},
		StartTime:  "09:00",
		EndTime:    "17:00",
		FromDate:   "2026-01-05",
		ToDate:     "2026-01-11",
		TimeZone:   "Local",
	})
	if !errors.Is(err, ErrInvalidRecurringAccessSchedule) {
		t.Fatalf("implicit local time zone error = %v, want ErrInvalidRecurringAccessSchedule", err)
	}
}
