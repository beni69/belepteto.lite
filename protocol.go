package main

import (
	"encoding/json"
	"fmt"
	"math"
	"time"
)

// Controller topic layout. All controller communication lives under
// controller/{id}/..., per the hardware spec. Healthcheck is the one exception
// and uses a fixed backend topic.
type ControllerTopics struct {
	id string
}

func NewControllerTopics(id string) ControllerTopics {
	return ControllerTopics{id: id}
}

func (c ControllerTopics) base() string        { return "controller/" + c.id }
func (c ControllerTopics) CardRead() string    { return c.base() + "/cardRead" }
func (c ControllerTopics) DoorControl() string { return c.base() + "/doorControl" }
func (c ControllerTopics) Command() string     { return c.base() + "/command" }
func (c ControllerTopics) DBControl() string   { return c.base() + "/dbControl" }
func (c ControllerTopics) DBPush() string      { return c.base() + "/dbPush" }
func (c ControllerTopics) Entries() string     { return c.base() + "/entries" }
func (c ControllerTopics) Heartbeat() string   { return c.base() + "/heartbeat" }
func (c ControllerTopics) Syslog() string      { return c.base() + "/syslog" }
func (c ControllerTopics) DoorState() string   { return c.base() + "/doorState" }

// BackendHealthcheck is a fixed topic, not under controller/{id}.
const BackendHealthcheck = "backend/healthcheck"

// Recommended QoS levels from the spec.
const (
	QoSAtMostOnce  byte = 0
	QoSAtLeastOnce byte = 1
	QoSExactlyOnce byte = 2
)

// --- Inbound payloads (controller -> server) ---

// CardReadMsg is published when the reader scans one or more cards. The ID is a
// random 64-bit number echoed back in the doorControl response.
type CardReadMsg struct {
	Cards     []ScannedCard `json:"cards"`
	ID        uint64        `json:"id"`
	Timestamp float64       `json:"timestamp"`
}

type ScannedCard struct {
	CardID string `json:"cardID"`
	ATQA   int    `json:"atqa"`
	SAK    int    `json:"sak"`
	Reader []int  `json:"reader"`
}

// EntryMsg reports offline/timeout/manual openings the controller handled on its
// own, sent once the server is reachable again. Use ParseEntryMsg to decode it.
type EntryMsg struct {
	Type      string // EntryOffline, EntryTimeout, or EntryManual
	Card      string // empty for EntryManual
	Accepted  bool   // always true for EntryManual
	Timestamp float64
}

// EntryMsg types.
const (
	EntryOffline = "offline" // card decided from the localDB without a server
	EntryTimeout = "timeout" // card decided from the localDB after no timely reply
	EntryManual  = "manual"  // opened with the physical button
)

// ParseEntryMsg decodes an entries message and reports why it cannot be
// recorded. The spec leaves card undefined for manual openings, so there it may
// hold anything and is ignored. The spec defines accepted as a boolean, but the
// firmware sends it as a string, so both are valid.
func ParseEntryMsg(payload []byte) (EntryMsg, error) {
	var raw struct {
		Type      string          `json:"type"`
		Card      json.RawMessage `json:"card"`
		Accepted  json.RawMessage `json:"accepted"`
		Timestamp float64         `json:"timestamp"`
	}
	if err := json.Unmarshal(payload, &raw); err != nil {
		return EntryMsg{}, err
	}

	msg := EntryMsg{Type: raw.Type, Timestamp: raw.Timestamp}
	switch raw.Type {
	case EntryManual:
		msg.Accepted = true
	case EntryOffline, EntryTimeout:
		if len(raw.Card) > 0 {
			if err := json.Unmarshal(raw.Card, &msg.Card); err != nil {
				return EntryMsg{}, fmt.Errorf("%s entry card: %w", raw.Type, err)
			}
		}
		if msg.Card == "" {
			return EntryMsg{}, fmt.Errorf("%s entry has no card", raw.Type)
		}
		switch string(raw.Accepted) {
		case `true`, `"true"`:
			msg.Accepted = true
		case `false`, `"false"`:
		default:
			return EntryMsg{}, fmt.Errorf("%s entry does not say if the card was accepted: %q", raw.Type, raw.Accepted)
		}
	default:
		return EntryMsg{}, fmt.Errorf("unknown entry type %q", raw.Type)
	}
	return msg, nil
}

const (
	// minEventTimestamp is 2024-01-01 UTC, before this software existed. A
	// controller whose clock is not set yet counts from 1970.
	minEventTimestamp = 1704067200
	// maxEventClockSkew is how far a controller's clock may run ahead.
	maxEventClockSkew = 5 * time.Minute
)

// PlausibleEventTime reports whether a spec timestamp can be the time of an
// event that was received at the given time.
func PlausibleEventTime(ts float64, received time.Time) bool {
	return ts >= minEventTimestamp && ts <= float64(received.Add(maxEventClockSkew).Unix())
}

// DBPushMsg is one segment of the controller's localDB dump. All segments of a
// dump share the same ID; SegmentIndex is in [0, SegmentCount).
type DBPushMsg struct {
	ID           uint64   `json:"id"`
	SegmentIndex int      `json:"segmentIndex"`
	SegmentCount int      `json:"segmentCount"`
	DB           []string `json:"db"`
	Timestamp    float64  `json:"timestamp"`
}

// SyslogMsg is a log line from a controller subsystem.
type SyslogMsg struct {
	Channel   string  `json:"channel"`
	Level     string  `json:"level"`
	Message   string  `json:"message"`
	Timestamp float64 `json:"timestamp"`
}

// DoorStateMsg reports door open/closed transitions.
type DoorStateMsg struct {
	Open      bool    `json:"open"`
	Expected  bool    `json:"expected"`
	Timestamp float64 `json:"timestamp"`
}

// --- Outbound commands (server -> controller) ---
//
// doorControl and command are PLAINTEXT, not JSON.

// DoorControl commands.
const (
	DoorOpen    = "open"
	DoorDeny    = "deny"
	DoorIgnore  = "ignore"
	DoorCustom1 = "custom1"
	DoorCustom2 = "custom2"
)

// DoorControlWithID builds a plaintext doorControl command carrying the cardRead
// ID, e.g. "open 118514413". Using the ID prevents double open/deny on network
// delays. cmd should be one of DoorOpen/DoorDeny/DoorCustom1/DoorCustom2.
func DoorControlWithID(cmd string, id uint64) string {
	return fmt.Sprintf("%s %d", cmd, id)
}

// Controller commands (the command topic).
const (
	CmdAlternativeColorOn  = "alternativeColorOn"
	CmdAlternativeColorOff = "alternativeColorOff"
	CmdReboot              = "reboot"
	CmdMaintenanceModeOn   = "maintenanceModeOn"
	CmdMaintenanceModeOff  = "maintenanceModeOff"
)

// dbControl commands.
func DBAdd(cardID string) string    { return "add " + cardID }
func DBDelete(cardID string) string { return "delete " + cardID }

const DBGet = "get"

// Healthcheck payloads.
const (
	HealthcheckUp   = "true"
	HealthcheckDown = "false"
)

// EventTime converts a spec timestamp to a time.Time. Per the spec, a timestamp
// of 0 means "use the time the message was received", so callers pass the
// receive time as the fallback. Timestamps are UTC seconds, possibly fractional.
func EventTime(ts float64, received time.Time) time.Time {
	if ts == 0 {
		return received
	}
	sec, frac := math.Modf(ts)
	return time.Unix(int64(sec), int64(frac*1e9)).UTC()
}
