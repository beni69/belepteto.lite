package main

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A heartbeat recorded from a controller whose firmware does not send
// external12ok and maintenanceMode yet. Only the MAC address was changed.
const recordedHeartbeat = `{"uptime":1290.413133,"ram":{"current":242520,"minimum":238464},"temperature":26.7,
	"voltages":{"12v":4.02,"5v":4.52,"poe":0.00},
	"currents":{"doorCurrent":0.000,"doorMax":0.004,"doorMin":0.000,"system":0.000},
	"connection":{"type":"ethernet","link":true,"ip":true,"ethSpeed":"100","ethDuplex":true,"wifiStrength":0},
	"readers":[true,false],"doorOpenedSinceHeartbeat":false,
	"version":{"app":"0.0.1","mac":"aa:bb:cc:dd:ee:ff","build":"2025-11-19T00:06:25+00:00 root@runner","idf":"v5.5.1","git":"0.0.1@HEAD","boardRev":"2.1"},
	"timestamp":1763556589}`

// The example from the specification, as valid JSON.
const specHeartbeat = `{"uptime":12214343244.2132323,"ram":{"current":120742,"minimum":80242},"temperature":24.0,
	"voltages":{"12v":12.03,"5v":4.98,"poe":46.23,"external12ok":true},
	"currents":{"doorCurrent":0.350,"doorMax":0.380,"doorMin":0.310,"system":0.420},
	"connection":{"type":"wifi","link":true,"ip":true,"ethSpeed":"100","ethDuplex":true,"wifiStrength":-82},
	"readers":[true,false],"doorOpenSinceHeartbeat":false,"maintenanceMode":false,
	"version":{"app":"1.0.3","mac":"aa:bb:cc:dd:ee:ff","build":"x","idf":"v5.5-dirty","git":"033e39b-dirty","boardRev":"1.2"},
	"timestamp":1755193918.547}`

const metricsToken = "scrape-secret"

// scrape returns the metrics as a map from series to value, for example
// `belepteto_door_open{controller="TEST"}` to "1".
func scrape(t *testing.T, m *Metrics) map[string]string {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, metricsPath, nil)
	req.Header.Set("Authorization", "Bearer "+metricsToken)
	rec := httptest.NewRecorder()
	m.Handler(metricsToken).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("scrape status = %d: %s", rec.Code, rec.Body)
	}
	series := make(map[string]string)
	for line := range strings.Lines(rec.Body.String()) {
		line = strings.TrimSpace(line)
		if i := strings.LastIndex(line, " "); i > 0 && !strings.HasPrefix(line, "#") {
			series[line[:i]] = line[i+1:]
		}
	}
	return series
}

func wantSeries(t *testing.T, got, want map[string]string) {
	t.Helper()
	for series, value := range want {
		if got[series] != value {
			t.Errorf("%s = %q, want %q", series, got[series], value)
		}
	}
}

// wantNoSeries checks that no series of the metric exists.
func wantNoSeries(t *testing.T, got map[string]string, metrics ...string) {
	t.Helper()
	for _, metric := range metrics {
		for series := range got {
			if series == metric || strings.HasPrefix(series, metric+"{") {
				t.Errorf("unexpected series %s", series)
			}
		}
	}
}

func newTestMetrics(t *testing.T) (*Metrics, *Broker, ControllerTopics) {
	t.Helper()
	broker := newTestBroker(t)
	topics := NewControllerTopics("TEST")
	m := NewMetrics("TEST", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := m.Start(broker, topics); err != nil {
		t.Fatalf("metrics.Start: %v", err)
	}
	return m, broker, topics
}

// publish sends a message through the broker. Inline subscriptions run before
// Publish returns, so its effect can be checked right away.
func publish(t *testing.T, b *Broker, topic, payload string) {
	t.Helper()
	if err := b.PublishString(topic, payload, QoSAtMostOnce); err != nil {
		t.Fatalf("publish %s: %v", topic, err)
	}
}

func TestMetricsFromSpecHeartbeat(t *testing.T) {
	m, broker, topics := newTestMetrics(t)
	wantSeries(t, scrape(t, m), map[string]string{`belepteto_controller_up{controller="TEST"}`: "0"})
	wantNoSeries(t, scrape(t, m), "belepteto_controller_last_heartbeat_timestamp_seconds", "belepteto_controller_info")

	publish(t, broker, topics.Heartbeat(), specHeartbeat)
	wantSeries(t, scrape(t, m), map[string]string{
		`belepteto_controller_up{controller="TEST"}`:                                  "1",
		`belepteto_controller_uptime_seconds{controller="TEST"}`:                      "1.2214343244213232e+10",
		`belepteto_controller_free_ram_bytes{controller="TEST",stat="current"}`:       "120742",
		`belepteto_controller_free_ram_bytes{controller="TEST",stat="min"}`:           "80242",
		`belepteto_controller_temperature_celsius{controller="TEST"}`:                 "24",
		`belepteto_controller_voltage_volts{controller="TEST",rail="12v"}`:            "12.03",
		`belepteto_controller_voltage_volts{controller="TEST",rail="5v"}`:             "4.98",
		`belepteto_controller_voltage_volts{controller="TEST",rail="poe"}`:            "46.23",
		`belepteto_controller_external_power_ok{controller="TEST"}`:                   "1",
		`belepteto_controller_system_current_amperes{controller="TEST"}`:              "0.42",
		`belepteto_controller_door_current_amperes{controller="TEST",stat="current"}`: "0.35",
		`belepteto_controller_door_current_amperes{controller="TEST",stat="min"}`:     "0.31",
		`belepteto_controller_door_current_amperes{controller="TEST",stat="max"}`:     "0.38",
		`belepteto_controller_wifi_signal_dbm{controller="TEST"}`:                     "-82",
		`belepteto_controller_reader_connected{controller="TEST",reader="1"}`:         "1",
		`belepteto_controller_reader_connected{controller="TEST",reader="2"}`:         "0",
		`belepteto_controller_maintenance_mode{controller="TEST"}`:                    "0",
		`belepteto_controller_info{board_rev="1.2",connection="wifi",controller="TEST",firmware="1.0.3",git="033e39b-dirty",idf="v5.5-dirty",mac="aa:bb:cc:dd:ee:ff"}`: "1",
		`mqtt_messages_received_total{topic="heartbeat"}`: "1",
		`mqtt_validation_errors_total{topic="heartbeat"}`: "0",
	})
}

func TestMetricsFromOlderHeartbeat(t *testing.T) {
	m, broker, topics := newTestMetrics(t)
	// Values of the previous heartbeat must not stay when the next lacks them.
	publish(t, broker, topics.Heartbeat(), specHeartbeat)
	publish(t, broker, topics.Heartbeat(), recordedHeartbeat)

	got := scrape(t, m)
	wantSeries(t, got, map[string]string{
		`belepteto_controller_up{controller="TEST"}`:                       "1",
		`belepteto_controller_temperature_celsius{controller="TEST"}`:      "26.7",
		`belepteto_controller_voltage_volts{controller="TEST",rail="poe"}`: "0",
		`mqtt_validation_errors_total{topic="heartbeat"}`:                  "0",
	})
	wantNoSeries(t, got,
		"belepteto_controller_external_power_ok",
		"belepteto_controller_maintenance_mode",
		"belepteto_controller_wifi_signal_dbm", // always 0 on ethernet
	)
}

func TestMetricsUnreadableHeartbeat(t *testing.T) {
	m, broker, topics := newTestMetrics(t)
	for _, payload := range []string{"", "not json", "[]", "5", `{"uptime":1`} {
		publish(t, broker, topics.Heartbeat(), payload)
	}
	wantSeries(t, scrape(t, m), map[string]string{
		`belepteto_controller_up{controller="TEST"}`:      "0",
		`mqtt_validation_errors_total{topic="heartbeat"}`: "5",
	})

	// A field of an unexpected type must not be reported as 0, but the
	// controller is alive.
	publish(t, broker, topics.Heartbeat(), `{"uptime":"long","temperature":21}`)
	got := scrape(t, m)
	wantSeries(t, got, map[string]string{
		`belepteto_controller_up{controller="TEST"}`:      "1",
		`mqtt_validation_errors_total{topic="heartbeat"}`: "6",
	})
	wantNoSeries(t, got, "belepteto_controller_uptime_seconds", "belepteto_controller_temperature_celsius")
}

func TestMetricsControllerOffline(t *testing.T) {
	m, broker, topics := newTestMetrics(t)
	now := time.Unix(1_800_000_000, 0)
	m.controller.now = func() time.Time { return now }
	publish(t, broker, topics.DoorState(), `{"open":true}`)
	publish(t, broker, topics.Heartbeat(), specHeartbeat)

	now = now.Add(heartbeatTimeout)
	wantSeries(t, scrape(t, m), map[string]string{
		`belepteto_controller_up{controller="TEST"}`: "1",
		`belepteto_door_open{controller="TEST"}`:     "1",
	})

	now = now.Add(time.Second)
	got := scrape(t, m)
	wantSeries(t, got, map[string]string{
		`belepteto_controller_up{controller="TEST"}`:                               "0",
		`belepteto_controller_last_heartbeat_timestamp_seconds{controller="TEST"}`: "1.8e+09",
		`belepteto_door_opened_total{controller="TEST",expected="unknown"}`:        "1",
	})
	wantNoSeries(t, got,
		"belepteto_controller_uptime_seconds", "belepteto_controller_voltage_volts",
		"belepteto_controller_reader_connected", "belepteto_controller_info", "belepteto_door_open")
}

// The controller does not report door changes that it missed or could not send.
func TestMetricsForgetOldDoorState(t *testing.T) {
	heartbeat := func(uptime int) string { return fmt.Sprintf(`{"uptime":%d}`, uptime) }
	const open = `{"open":true,"expected":true,"timestamp":0}`
	for _, tt := range []struct {
		name string
		// The door state arrives at the first heartbeat, or doorAfter later.
		doorAfter, gap time.Duration
		uptime         int // in the second heartbeat
		want           string
	}{
		{"online", 0, 5 * time.Second, 1005, "1"},
		{"short gap", 0, heartbeatTimeout, 1060, "1"},
		{"outage", 0, 5 * time.Hour, 19000, ""},
		{"reported after an outage", 5*time.Hour - time.Second, 5 * time.Hour, 19000, "1"},
		{"quick reboot", 0, 30 * time.Second, 10, ""},
		{"reported after a reboot", 28 * time.Second, 30 * time.Second, 10, "1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, broker, topics := newTestMetrics(t)
			start := time.Unix(1_800_000_000, 0)
			now := start
			m.controller.now = func() time.Time { return now }

			publish(t, broker, topics.Heartbeat(), heartbeat(1000))
			now = start.Add(tt.doorAfter)
			publish(t, broker, topics.DoorState(), open)
			now = start.Add(tt.gap)
			publish(t, broker, topics.Heartbeat(), heartbeat(tt.uptime))
			if got := scrape(t, m)[`belepteto_door_open{controller="TEST"}`]; got != tt.want {
				t.Errorf("door_open = %q, want %q", got, tt.want)
			}
		})
	}
}

// The firmware sends these values if it cannot read a sensor.
func TestMetricsFromFailedSensors(t *testing.T) {
	m, broker, topics := newTestMetrics(t)
	publish(t, broker, topics.Heartbeat(), `{"temperature":-273.1,"connection":{"type":"wifi","wifiStrength":0}}`)
	wantNoSeries(t, scrape(t, m), "belepteto_controller_temperature_celsius", "belepteto_controller_wifi_signal_dbm")
}

func TestMetricsFromDoorMessages(t *testing.T) {
	m, broker, topics := newTestMetrics(t)
	publish(t, broker, topics.Heartbeat(), recordedHeartbeat)
	wantNoSeries(t, scrape(t, m), "belepteto_door_open", "belepteto_door_last_open_current_amperes")

	for _, payload := range []string{
		`{"open":true,"timestamp":1763556446}`, // as recorded, without expected
		`{"open":false,"expected":true,"timestamp":0}`,
		`{"open":true,"expected":true,"timestamp":0}`,
		`{"open":false,"timestamp":0}`,
		`{"open":true,"expected":false,"timestamp":0}`,
		`{"timestamp":0}`,
		`nope`,
	} {
		publish(t, broker, topics.DoorState(), payload)
	}
	publish(t, broker, topics.DoorCurrent(), `{"currents":{"doorCurrent":0.056,"doorMin":0.036,"doorMax":0.059,"system":0},"timestamp":1763556664}`)

	wantSeries(t, scrape(t, m), map[string]string{
		`belepteto_door_open{controller="TEST"}`:                                 "1",
		`belepteto_door_opened_total{controller="TEST",expected="true"}`:         "1",
		`belepteto_door_opened_total{controller="TEST",expected="false"}`:        "1",
		`belepteto_door_opened_total{controller="TEST",expected="unknown"}`:      "1",
		`belepteto_door_last_open_current_amperes{controller="TEST",stat="avg"}`: "0.056",
		`belepteto_door_last_open_current_amperes{controller="TEST",stat="min"}`: "0.036",
		`belepteto_door_last_open_current_amperes{controller="TEST",stat="max"}`: "0.059",
		`mqtt_messages_received_total{topic="doorState"}`:                        "7",
		`mqtt_validation_errors_total{topic="doorState"}`:                        "2",
	})
}

func TestMetricsFromSyslog(t *testing.T) {
	m, broker, topics := newTestMetrics(t)
	for _, level := range []string{"WARN", "warn", "ERROR", "made-up-1", "made-up-2"} {
		publish(t, broker, topics.Syslog(), `{"channel":"reader-1","level":"`+level+`","message":"secret text","timestamp":1}`)
	}
	got := scrape(t, m)
	wantSeries(t, got, map[string]string{
		`belepteto_controller_log_messages_total{controller="TEST",level="warn"}`:  "2",
		`belepteto_controller_log_messages_total{controller="TEST",level="error"}`: "1",
		`belepteto_controller_log_messages_total{controller="TEST",level="other"}`: "2",
		`belepteto_controller_log_messages_total{controller="TEST",level="debug"}`: "0",
	})
	for series := range got {
		if strings.Contains(series, "made-up") || strings.Contains(series, "secret") {
			t.Errorf("free text became a label: %s", series)
		}
	}
}

func TestMetricsFromAccessEvents(t *testing.T) {
	f := newAccessFixture(t)
	user := seedUser(t, f.store, "u@example.com", "pw", false)
	seedCard(t, f.store, user.ID, "aa:bb:cc:dd:00:00:00:00", "mine")

	// Two cards in one read are one decision.
	f.sendCardRead(t, `{"cards":[{"cardID":"aa:bb:cc:dd:00:00:00:00"},{"cardID":"ff:ff:ff:ff"}],"id":1}`)
	f.sendCardRead(t, `{"cards":[{"cardID":"ff:ff:ff:ff"}],"id":2}`)
	f.sendCardRead(t, `{"cards":[],"id":3}`)
	f.sendCardRead(t, `nope`)

	// A read that pairs a card is not an access decision.
	f.access.StartPairing(user.ID)
	f.sendCardRead(t, `{"cards":[{"cardID":"11:22:33:44"}],"id":4}`)

	if err := f.access.OpenDoorForUser(user.ID, nil); err != nil {
		t.Fatalf("remote open: %v", err)
	}
	if err := f.store.SetUserActive(user.ID, false); err != nil {
		t.Fatalf("deactivate user: %v", err)
	}
	if err := f.access.OpenDoorForUser(user.ID, nil); err == nil {
		t.Fatal("remote open of an inactive user succeeded")
	}

	f.sendEntry(t, `{"type":"offline","card":"aa:bb","accepted":true}`)
	f.sendEntry(t, `{"type":"timeout","card":"aa:bb","accepted":false}`)
	f.sendEntry(t, `{"type":"manual","accepted":true}`)
	f.sendEntry(t, `{"type":"made-up","accepted":true}`)
	// The same event delivered twice, as the firmware sends it.
	for range 2 {
		f.sendEntry(t, `{"type":"timeout","card":"AA:BB:CC:DD:00:00:00:00","accepted":"true","timestamp":1772366400.500000}`)
	}
	f.access.Close() // events are saved and counted in the background

	got := scrape(t, f.metrics)
	event := func(source, result string) string {
		return `belepteto_access_events_total{controller="TEST",result="` + result + `",source="` + source + `"}`
	}
	wantSeries(t, got, map[string]string{
		event("server", "accepted"):                      "1",
		event("server", "denied"):                        "1",
		event("remote", "accepted"):                      "1",
		event("remote", "denied"):                        "1",
		event("offline", "accepted"):                     "1",
		event("offline", "denied"):                       "0",
		event("timeout", "accepted"):                     "1",
		event("timeout", "denied"):                       "1",
		event("manual", "accepted"):                      "1",
		`mqtt_messages_received_total{topic="cardRead"}`: "5",
		`mqtt_validation_errors_total{topic="cardRead"}`: "2",
		`mqtt_messages_received_total{topic="entries"}`:  "6",
		`mqtt_validation_errors_total{topic="entries"}`:  "1",
		`mqtt_cardread_roundtrip_seconds_count`:          "2",
	})
	for series := range got {
		if strings.Contains(series, "example.com") || strings.Contains(strings.ToLower(series), "aa:bb") {
			t.Errorf("metrics identify a person or card: %s", series)
		}
	}
}

func TestMetricsEndpoint(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	store := newTestStore(t)
	svc := newTestServices(t, store)
	get := func(configured, header string) (int, string) {
		t.Helper()
		logs.Reset()
		router := newRouter(logger, nil, store, svc.access, svc.dbsync, "", nil, false,
			NewMetrics("TEST", logger).Handler(configured))
		req := httptest.NewRequest(http.MethodGet, metricsPath, nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	for _, tt := range []struct {
		name, configured, header string
		want                     int
	}{
		{"turned off", "", "", http.StatusNotFound},
		{"turned off with an empty token", "", "Bearer ", http.StatusNotFound},
		{"no token", metricsToken, "", http.StatusUnauthorized},
		{"wrong token", metricsToken, "Bearer wrong", http.StatusUnauthorized},
		{"wrong scheme", metricsToken, "Basic " + metricsToken, http.StatusUnauthorized},
		{"right token", metricsToken, "Bearer " + metricsToken, http.StatusOK},
	} {
		t.Run(tt.name, func(t *testing.T) {
			code, body := get(tt.configured, tt.header)
			if code != tt.want {
				t.Fatalf("status = %d, want %d", code, tt.want)
			}
			ok := code == http.StatusOK
			if strings.Contains(body, "belepteto_build_info") != ok {
				t.Errorf("metrics served = %v, want %v", !ok, ok)
			}
			// Only successful scrapes are too frequent for the normal log.
			if logged := strings.Contains(logs.String(), "http request"); logged == ok {
				t.Errorf("request logged at info = %v, want %v", logged, !ok)
			}
		})
	}
}
