package main

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"gorm.io/gorm"
)

var ErrInvalidRecurringAccessSchedule = errors.New("invalid recurring access schedule")

const recurringDateLayout = "2006-01-02"

var recurringWeekdays = []struct {
	name string
	day  time.Weekday
}{
	{name: "monday", day: time.Monday},
	{name: "tuesday", day: time.Tuesday},
	{name: "wednesday", day: time.Wednesday},
	{name: "thursday", day: time.Thursday},
	{name: "friday", day: time.Friday},
	{name: "saturday", day: time.Saturday},
	{name: "sunday", day: time.Sunday},
}

type RecurringAccessScheduleView struct {
	ID              uint
	Email           string
	Days            string
	StartTime       string
	EndTime         string
	FromDate        string
	ToDate          string
	TimeZone        string
	Status          string
	SourceLabel     string
	External        bool
	PermanentAccess bool
}

func recurringAccessScheduleFromSpec(spec ExternalRecurringAccessSchedule) (RecurringAccessSchedule, error) {
	mask, _, err := parseRecurringWeekdays(spec.DaysOfWeek)
	if err != nil {
		return RecurringAccessSchedule{}, err
	}
	startMinute, err := parseRecurringClock(spec.StartTime)
	if err != nil {
		return RecurringAccessSchedule{}, err
	}
	endMinute, err := parseRecurringClock(spec.EndTime)
	if err != nil {
		return RecurringAccessSchedule{}, err
	}
	fromDate, err := normalizeRecurringDate(spec.FromDate)
	if err != nil {
		return RecurringAccessSchedule{}, err
	}
	toDate, err := normalizeRecurringDate(spec.ToDate)
	if err != nil {
		return RecurringAccessSchedule{}, err
	}
	schedule := RecurringAccessSchedule{
		WeekdayMask: mask,
		StartMinute: startMinute,
		EndMinute:   endMinute,
		FromDate:    fromDate,
		ToDate:      toDate,
		TimeZone:    strings.TrimSpace(spec.TimeZone),
	}
	if _, err := validateRecurringAccessSchedule(schedule); err != nil {
		return RecurringAccessSchedule{}, err
	}
	return schedule, nil
}

func normalizeExternalRecurringSchedule(spec *ExternalRecurringAccessSchedule) (RecurringAccessSchedule, error) {
	spec.ExternalRef = strings.TrimSpace(spec.ExternalRef)
	spec.Email = normalizeEmail(spec.Email)
	spec.TimeZone = strings.TrimSpace(spec.TimeZone)
	schedule, err := recurringAccessScheduleFromSpec(*spec)
	if err != nil {
		return RecurringAccessSchedule{}, err
	}
	spec.DaysOfWeek = recurringWeekdayNames(schedule.WeekdayMask)
	spec.StartTime = formatRecurringClock(schedule.StartMinute)
	spec.EndTime = formatRecurringClock(schedule.EndMinute)
	spec.FromDate = schedule.FromDate
	spec.ToDate = schedule.ToDate
	spec.TimeZone = schedule.TimeZone
	return schedule, nil
}

func parseRecurringWeekdays(values []string) (int, []string, error) {
	aliases := make(map[string]time.Weekday, len(recurringWeekdays)*2)
	for _, item := range recurringWeekdays {
		aliases[item.name] = item.day
		aliases[item.name[:3]] = item.day
	}
	mask := 0
	for _, value := range values {
		name := strings.ToLower(strings.TrimSpace(value))
		day, ok := aliases[name]
		if !ok {
			return 0, nil, fmt.Errorf("%w: unknown weekday %q", ErrInvalidRecurringAccessSchedule, value)
		}
		bit := 1 << uint(day)
		if mask&bit != 0 {
			return 0, nil, fmt.Errorf("%w: weekday %q is repeated", ErrInvalidRecurringAccessSchedule, value)
		}
		mask |= bit
	}
	if mask == 0 {
		return 0, nil, fmt.Errorf("%w: select at least one weekday", ErrInvalidRecurringAccessSchedule)
	}
	names := recurringWeekdayNames(mask)
	return mask, names, nil
}

func recurringWeekdayNames(mask int) []string {
	names := make([]string, 0, len(recurringWeekdays))
	for _, item := range recurringWeekdays {
		if mask&(1<<uint(item.day)) != 0 {
			names = append(names, item.name)
		}
	}
	return names
}

func parseRecurringClock(value string) (int, error) {
	value = strings.TrimSpace(value)
	parsed, err := time.Parse("15:04", value)
	if err != nil || parsed.Format("15:04") != value {
		return 0, fmt.Errorf("%w: times must use HH:MM", ErrInvalidRecurringAccessSchedule)
	}
	return parsed.Hour()*60 + parsed.Minute(), nil
}

func formatRecurringClock(minute int) string {
	return fmt.Sprintf("%02d:%02d", minute/60, minute%60)
}

func normalizeRecurringDate(value string) (string, error) {
	value = strings.TrimSpace(value)
	parsed, err := time.Parse(recurringDateLayout, value)
	if err != nil || parsed.Format(recurringDateLayout) != value {
		return "", fmt.Errorf("%w: dates must use YYYY-MM-DD", ErrInvalidRecurringAccessSchedule)
	}
	return value, nil
}

func validateRecurringAccessSchedule(schedule RecurringAccessSchedule) (*time.Location, error) {
	if schedule.WeekdayMask <= 0 || schedule.WeekdayMask&^0x7f != 0 {
		return nil, fmt.Errorf("%w: select at least one weekday", ErrInvalidRecurringAccessSchedule)
	}
	if schedule.StartMinute < 0 || schedule.StartMinute >= 24*60 ||
		schedule.EndMinute < 0 || schedule.EndMinute >= 24*60 ||
		schedule.StartMinute == schedule.EndMinute {
		return nil, fmt.Errorf("%w: start and end times must be different valid times", ErrInvalidRecurringAccessSchedule)
	}
	fromDate, err := normalizeRecurringDate(schedule.FromDate)
	if err != nil {
		return nil, err
	}
	if fromDate != schedule.FromDate {
		return nil, fmt.Errorf("%w: from_date must use YYYY-MM-DD", ErrInvalidRecurringAccessSchedule)
	}
	toDate, err := normalizeRecurringDate(schedule.ToDate)
	if err != nil {
		return nil, err
	}
	if toDate != schedule.ToDate {
		return nil, fmt.Errorf("%w: to_date must use YYYY-MM-DD", ErrInvalidRecurringAccessSchedule)
	}
	if fromDate > toDate {
		return nil, fmt.Errorf("%w: to_date must be on or after from_date", ErrInvalidRecurringAccessSchedule)
	}
	zone := strings.TrimSpace(schedule.TimeZone)
	if zone == "" {
		return nil, fmt.Errorf("%w: time_zone is required", ErrInvalidRecurringAccessSchedule)
	}
	if strings.EqualFold(zone, "local") {
		return nil, fmt.Errorf("%w: time_zone must be an explicit IANA zone, not Local", ErrInvalidRecurringAccessSchedule)
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return nil, fmt.Errorf("%w: unknown IANA time zone %q", ErrInvalidRecurringAccessSchedule, zone)
	}
	return location, nil
}

func (schedule RecurringAccessSchedule) ActiveAt(at time.Time) (bool, error) {
	location, err := validateRecurringAccessSchedule(schedule)
	if err != nil {
		return false, err
	}
	local := at.In(location)
	year, month, day := local.Date()
	localDate := time.Date(year, month, day, 0, 0, 0, 0, time.UTC).Format(recurringDateLayout)
	minute := local.Hour()*60 + local.Minute()
	currentDaySelected := schedule.WeekdayMask&(1<<uint(local.Weekday())) != 0

	if schedule.StartMinute < schedule.EndMinute {
		if !recurringDateWithin(localDate, schedule.FromDate, schedule.ToDate) || !currentDaySelected {
			return false, nil
		}
		return minute >= schedule.StartMinute && minute < schedule.EndMinute, nil
	}

	// An end time earlier than the start time means the window crosses midnight.
	// The date range applies to the day on which each weekly window starts.
	if recurringDateWithin(localDate, schedule.FromDate, schedule.ToDate) &&
		currentDaySelected && minute >= schedule.StartMinute {
		return true, nil
	}
	previousDate := time.Date(year, month, day-1, 0, 0, 0, 0, time.UTC).Format(recurringDateLayout)
	previousWeekday := time.Weekday((int(local.Weekday()) + 6) % 7)
	previousDaySelected := schedule.WeekdayMask&(1<<uint(previousWeekday)) != 0
	return recurringDateWithin(previousDate, schedule.FromDate, schedule.ToDate) &&
		previousDaySelected && minute < schedule.EndMinute, nil
}

func recurringDateWithin(value, from, to string) bool {
	return value >= from && value <= to
}

func (s *Store) CreateManualRecurringAccessSchedule(userID uint, schedule RecurringAccessSchedule) error {
	if _, err := validateRecurringAccessSchedule(schedule); err != nil {
		return err
	}
	return s.db.Transaction(func(tx *gorm.DB) error {
		var user User
		if err := tx.First(&user, userID).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if !user.Active {
			return ErrInactiveUser
		}
		schedule.UserID = user.ID
		return tx.Create(&schedule).Error
	})
}

func (s *Store) HasActiveRecurringAccessSchedule(userID uint, at time.Time) (bool, error) {
	var schedules []RecurringAccessSchedule
	if err := s.db.Where("user_id = ? AND revoked_at IS NULL", userID).Find(&schedules).Error; err != nil {
		return false, err
	}
	for _, schedule := range schedules {
		active, err := schedule.ActiveAt(at)
		if err != nil {
			return false, err
		}
		if active {
			return true, nil
		}
	}
	return false, nil
}

func (s *Store) RevokeRecurringAccessSchedule(id uint, at time.Time) error {
	if at.IsZero() {
		at = time.Now().UTC()
	}
	result := s.db.Model(&RecurringAccessSchedule{}).
		Where("id = ? AND revoked_at IS NULL", id).
		Update("revoked_at", at.UTC())
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) ListVisibleRecurringAccessSchedules(now time.Time) ([]RecurringAccessScheduleView, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	type row struct {
		ID              uint
		Email           string
		Active          bool
		PermanentAccess bool
		WeekdayMask     int
		StartMinute     int
		EndMinute       int
		FromDate        string
		ToDate          string
		TimeZone        string
		ExternalSource  *string
	}
	var rows []row
	if err := s.db.Table("recurring_access_schedules").
		Select("recurring_access_schedules.id, users.email, users.active, users.permanent_access, recurring_access_schedules.weekday_mask, recurring_access_schedules.start_minute, recurring_access_schedules.end_minute, recurring_access_schedules.from_date, recurring_access_schedules.to_date, recurring_access_schedules.time_zone, recurring_access_schedules.external_source").
		Joins("JOIN users ON users.id = recurring_access_schedules.user_id").
		Where("recurring_access_schedules.revoked_at IS NULL").
		Order("recurring_access_schedules.from_date ASC, users.email ASC").
		Scan(&rows).Error; err != nil {
		return nil, err
	}

	views := make([]RecurringAccessScheduleView, 0, len(rows))
	for _, item := range rows {
		schedule := RecurringAccessSchedule{
			WeekdayMask: item.WeekdayMask,
			StartMinute: item.StartMinute,
			EndMinute:   item.EndMinute,
			FromDate:    item.FromDate,
			ToDate:      item.ToDate,
			TimeZone:    item.TimeZone,
		}
		location, err := validateRecurringAccessSchedule(schedule)
		if err != nil {
			return nil, err
		}
		localDate := now.In(location).Format(recurringDateLayout)
		active, err := schedule.ActiveAt(now)
		if err != nil {
			return nil, err
		}
		if localDate > schedule.ToDate && !active {
			continue
		}
		status := "Repeats weekly"
		if !item.Active {
			status = "Person inactive"
		} else if localDate < schedule.FromDate {
			status = "Starts later"
		} else if active {
			status = "Window active"
		}
		external := item.ExternalSource != nil && *item.ExternalSource != ""
		sourceLabel := "Added here"
		if external {
			sourceLabel = "Managed by another system"
		}
		views = append(views, RecurringAccessScheduleView{
			ID:              item.ID,
			Email:           item.Email,
			Days:            strings.Join(recurringWeekdayNames(schedule.WeekdayMask), ", "),
			StartTime:       formatRecurringClock(schedule.StartMinute),
			EndTime:         formatRecurringClock(schedule.EndMinute),
			FromDate:        schedule.FromDate,
			ToDate:          schedule.ToDate,
			TimeZone:        schedule.TimeZone,
			Status:          status,
			SourceLabel:     sourceLabel,
			External:        external,
			PermanentAccess: item.PermanentAccess,
		})
	}
	return views, nil
}
