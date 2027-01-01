package main

import (
	"errors"
	"net/http"
	"time"
)

type apiAccessGrant struct {
	ID         uint        `json:"id"`
	UserID     uint        `json:"user_id"`
	Email      string      `json:"email"`
	ValidFrom  time.Time   `json:"valid_from"`
	ValidUntil time.Time   `json:"valid_until"`
	State      accessState `json:"state"`
	External   bool        `json:"external"`
}

type apiRecurringSchedule struct {
	ID         uint        `json:"id"`
	UserID     uint        `json:"user_id"`
	Email      string      `json:"email"`
	DaysOfWeek []string    `json:"days_of_week"`
	StartTime  string      `json:"start_time"`
	EndTime    string      `json:"end_time"`
	FromDate   string      `json:"from_date"`
	ToDate     string      `json:"to_date"`
	TimeZone   string      `json:"time_zone"`
	State      accessState `json:"state"`
	External   bool        `json:"external"`
}

func presentAccessGrant(view AccessGrantView) apiAccessGrant {
	return apiAccessGrant{
		ID:         view.ID,
		UserID:     view.UserID,
		Email:      view.Email,
		ValidFrom:  view.ValidFrom.UTC(),
		ValidUntil: view.ValidUntil.UTC(),
		State:      view.State,
		External:   view.External,
	}
}

func presentRecurringSchedule(view RecurringAccessScheduleView) apiRecurringSchedule {
	return apiRecurringSchedule{
		ID:         view.ID,
		UserID:     view.UserID,
		Email:      view.Email,
		DaysOfWeek: view.DaysOfWeek,
		StartTime:  view.StartTime,
		EndTime:    view.EndTime,
		FromDate:   view.FromDate,
		ToDate:     view.ToDate,
		TimeZone:   view.TimeZone,
		State:      view.State,
		External:   view.External,
	}
}

func (s *server) handleAPIAccessGrants(w http.ResponseWriter, r *http.Request) {
	serveAPIAccessList(s, w, r, s.store.ListVisibleAccessGrants, presentAccessGrant)
}

func (s *server) handleAPIRecurringSchedules(w http.ResponseWriter, r *http.Request) {
	serveAPIAccessList(s, w, r, s.store.ListVisibleRecurringAccessSchedules, presentRecurringSchedule)
}

func serveAPIAccessList[Row, T any](s *server, w http.ResponseWriter, r *http.Request, list func(time.Time) ([]Row, error), present func(Row) T) {
	query, ok := apiQuery(w, r, "page", "per_page")
	if !ok {
		return
	}
	page, ok := apiPageFrom(w, query)
	if !ok {
		return
	}
	rows, err := list(time.Now().UTC())
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeAPIPage(w, slicePage(rows, page), int64(len(rows)), page, present)
}

func (s *server) handleAPIAccessGrantCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserID     uint      `json:"user_id"`
		ValidFrom  time.Time `json:"valid_from"`
		ValidUntil time.Time `json:"valid_until"`
	}
	if !decodeAPIBody(w, r, &body) {
		return
	}
	id, err := s.store.CreateManualAccessGrant(body.UserID, body.ValidFrom, body.ValidUntil)
	finishAPIAccessCreate(s, w, r, id, err, s.store.AccessGrantByID, presentAccessGrant)
}

func (s *server) handleAPIRecurringScheduleCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		UserID     uint     `json:"user_id"`
		DaysOfWeek []string `json:"days_of_week"`
		StartTime  string   `json:"start_time"`
		EndTime    string   `json:"end_time"`
		FromDate   string   `json:"from_date"`
		ToDate     string   `json:"to_date"`
		TimeZone   string   `json:"time_zone"`
	}
	if !decodeAPIBody(w, r, &body) {
		return
	}
	schedule, err := recurringAccessScheduleFromSpec(ExternalRecurringAccessSchedule{
		DaysOfWeek: body.DaysOfWeek,
		StartTime:  body.StartTime,
		EndTime:    body.EndTime,
		FromDate:   body.FromDate,
		ToDate:     body.ToDate,
		TimeZone:   body.TimeZone,
	})
	var id uint
	if err == nil {
		id, err = s.store.CreateManualRecurringAccessSchedule(body.UserID, schedule)
	}
	finishAPIAccessCreate(s, w, r, id, err, s.store.RecurringAccessScheduleByID, presentRecurringSchedule)
}

func finishAPIAccessCreate[Row, T any](s *server, w http.ResponseWriter, r *http.Request, id uint, err error, load func(uint, time.Time) (Row, error), present func(Row) T) {
	if errors.Is(err, ErrNotFound) {
		writeAPIError(w, http.StatusUnprocessableEntity, "unknown_user", "user_id must belong to an existing user")
		return
	}
	var row Row
	if err == nil {
		row, err = load(id, time.Now().UTC())
	}
	if err != nil {
		s.apiFail(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, present(row))
}

func (s *server) handleAPIAccessGrantRevoke(w http.ResponseWriter, r *http.Request) {
	s.revokeAPIAccess(w, r, s.store.RevokeAccessGrant)
}

func (s *server) handleAPIRecurringScheduleRevoke(w http.ResponseWriter, r *http.Request) {
	s.revokeAPIAccess(w, r, s.store.RevokeRecurringAccessSchedule)
}

func (s *server) revokeAPIAccess(w http.ResponseWriter, r *http.Request, revoke func(uint, time.Time) error) {
	id, ok := apiID(w, r, "id")
	if !ok {
		return
	}
	if err := revoke(id, time.Now().UTC()); err != nil {
		s.apiFail(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
