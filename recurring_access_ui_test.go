package main

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestAdminCanCreateAndRevokeRecurringAccessSchedule(t *testing.T) {
	srv, store := authTestServer(t)
	seedUser(t, store, "admin@example.com", "pw", true)
	person := seedUser(t, store, "person@example.com", "pw", false)
	admin := login(t, srv, "admin@example.com", "pw")

	resp, err := admin.Get(srv.URL + "/admin")
	if err != nil {
		t.Fatalf("get admin page: %v", err)
	}
	page, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin page status = %d, want 200", resp.StatusCode)
	}
	for _, text := range []string{"Weekly recurring access", "Repeats on", "From date", "Through date", "Time zone (IANA)"} {
		if !strings.Contains(string(page), text) {
			t.Errorf("admin page missing %q", text)
		}
	}

	loc, err := time.LoadLocation("Europe/Budapest")
	if err != nil {
		t.Fatalf("load test time zone: %v", err)
	}
	from := time.Now().In(loc).Format(recurringDateLayout)
	to := time.Now().In(loc).AddDate(0, 0, 14).Format(recurringDateLayout)
	resp, err = admin.PostForm(srv.URL+"/htmx/admin/recurring-schedules", url.Values{
		"user_id":      {stringID(person.ID)},
		"days_of_week": {"monday", "wednesday"},
		"start_time":   {"09:00"},
		"end_time":     {"17:00"},
		"from_date":    {from},
		"to_date":      {to},
		"time_zone":    {"Europe/Budapest"},
	})
	if err != nil {
		t.Fatalf("create recurring schedule: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("create schedule status = %d, want 200: %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get("HX-Trigger"); got != "recurring-schedule-created" {
		t.Errorf("create schedule HX-Trigger = %q, want recurring-schedule-created", got)
	}
	for _, text := range []string{person.Email, "monday, wednesday", "Europe/Budapest", from, to} {
		if !strings.Contains(string(body), text) {
			t.Errorf("schedule list missing %q: %s", text, body)
		}
	}

	var schedule RecurringAccessSchedule
	if err := store.db.Where("user_id = ?", person.ID).First(&schedule).Error; err != nil {
		t.Fatalf("load saved schedule: %v", err)
	}
	if schedule.WeekdayMask != (1<<uint(time.Monday))+(1<<uint(time.Wednesday)) ||
		schedule.StartMinute != 9*60 || schedule.EndMinute != 17*60 || schedule.TimeZone != "Europe/Budapest" {
		t.Fatalf("unexpected saved schedule: %+v", schedule)
	}

	resp, err = admin.Post(srv.URL+"/htmx/admin/recurring-schedules/"+stringID(schedule.ID)+"/revoke", "", nil)
	if err != nil {
		t.Fatalf("revoke recurring schedule: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "No recurring schedules") {
		t.Fatalf("revoke schedule response = %d/%s", resp.StatusCode, body)
	}
}
