package main

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	metricsPath      = "/metrics"
	metricsNamespace = "belepteto"

	// The spec sends a heartbeat every 5 seconds, but recorded ones are 20
	// seconds apart. This allows a few lost ones, since they use QoS 0.
	heartbeatTimeout = 60 * time.Second

	// A controller has at most two readers.
	maxReaders = 2
)

// Topic names as used in the topic label of the mqtt_* metrics.
const (
	topicCardRead    = "cardRead"
	topicEntries     = "entries"
	topicDBPush      = "dbPush"
	topicHeartbeat   = "heartbeat"
	topicDoorState   = "doorState"
	topicDoorCurrent = "doorCurrent"
	topicSyslog      = "syslog"
)

// accessRemote is the access_events_total source for opens from the web UI or the API. The
// other sources are SourceServer and the EntryMsg types.
const accessRemote = "remote"

// Metrics turns controller messages and access decisions into Prometheus
// metrics. It never exposes users or card UIDs.
//
// The mqtt_* metrics have the same names and meaning as in the full beléptető
// backend, so that dashboards can be shared.
type Metrics struct {
	logger   *slog.Logger
	registry *prometheus.Registry

	messagesReceived  *prometheus.CounterVec
	validationErrors  *prometheus.CounterVec
	lastMessage       *prometheus.GaugeVec
	cardReadRoundtrip prometheus.Histogram

	accessEvents    *prometheus.CounterVec
	doorOpened      *prometheus.CounterVec
	lastOpenCurrent *prometheus.GaugeVec
	logMessages     *prometheus.CounterVec

	controller *controllerCollector
}

func NewMetrics(controllerID string, logger *slog.Logger) *Metrics {
	labels := prometheus.Labels{"controller": controllerID}
	m := &Metrics{
		logger:   logger.With("component", "metrics"),
		registry: prometheus.NewRegistry(),

		messagesReceived: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mqtt_messages_received_total",
			Help: "Messages received from the controller.",
		}, []string{"topic"}),
		validationErrors: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "mqtt_validation_errors_total",
			Help: "Messages from the controller that could not be read.",
		}, []string{"topic"}),
		lastMessage: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "mqtt_last_message_received_timestamp_seconds",
			Help: "Unix time of the last message received from the controller.",
		}, []string{"topic"}),
		cardReadRoundtrip: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name:    "mqtt_cardread_roundtrip_seconds",
			Help:    "Time from receiving a card read to sending open or deny.",
			Buckets: []float64{0.0005, 0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5},
		}),

		accessEvents: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace:   metricsNamespace,
			Name:        "access_events_total",
			Help:        "Access decisions by who made them. A late server decision can be counted as both server and timeout.",
			ConstLabels: labels,
		}, []string{"source", "result"}),
		doorOpened: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace:   metricsNamespace,
			Name:        "door_opened_total",
			Help:        "Times the door was physically opened. expected is false if the lock was closed.",
			ConstLabels: labels,
		}, []string{"expected"}),
		lastOpenCurrent: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Namespace:   metricsNamespace,
			Name:        "door_last_open_current_amperes",
			Help:        "Lock current measured during the last opening.",
			ConstLabels: labels,
		}, []string{"stat"}),
		logMessages: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace:   metricsNamespace,
			Name:        "controller_log_messages_total",
			Help:        "Log messages sent by the controller.",
			ConstLabels: labels,
		}, []string{"level"}),

		controller: newControllerCollector(labels),
	}

	build := buildViewFor(currentBuildIdentity())
	buildInfo := prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace:   metricsNamespace,
		Name:        "build_info",
		Help:        "Version of the running server. Always 1.",
		ConstLabels: prometheus.Labels{"version": build.Version, "commit": build.Commit},
	})
	buildInfo.Set(1)

	m.registry.MustRegister(
		m.messagesReceived, m.validationErrors, m.lastMessage, m.cardReadRoundtrip,
		m.accessEvents, m.doorOpened, m.lastOpenCurrent, m.logMessages,
		m.controller, buildInfo,
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)

	// Counters start at 0 instead of being absent, so that the first event is
	// visible as an increase.
	for _, topic := range []string{topicCardRead, topicEntries, topicDBPush, topicHeartbeat, topicDoorState, topicDoorCurrent, topicSyslog} {
		m.messagesReceived.WithLabelValues(topic)
		m.validationErrors.WithLabelValues(topic)
	}
	for _, source := range []string{SourceServer, EntryOffline, EntryTimeout, accessRemote} {
		m.accessEvents.WithLabelValues(source, accessResult(true))
		m.accessEvents.WithLabelValues(source, accessResult(false))
	}
	m.accessEvents.WithLabelValues(EntryManual, accessResult(true)) // the button is never denied
	for _, expected := range []string{"true", "false", "unknown"} {
		m.doorOpened.WithLabelValues(expected)
	}
	for _, level := range []string{"error", "warn", "info", "debug", "verbose", "other"} {
		m.logMessages.WithLabelValues(level)
	}
	return m
}

// Start subscribes to the topics that are only used for metrics. Card reads,
// entries, and dbPush are counted by the services that handle them.
func (m *Metrics) Start(broker *Broker, topics ControllerTopics) error {
	for _, sub := range []struct {
		filter, name string
		handler      MessageHandler
	}{
		{topics.Heartbeat(), topicHeartbeat, m.onHeartbeat},
		{topics.DoorState(), topicDoorState, m.onDoorState},
		{topics.DoorCurrent(), topicDoorCurrent, m.onDoorCurrent},
		{topics.Syslog(), topicSyslog, m.onSyslog},
	} {
		if err := broker.Subscribe(sub.filter, m.Counted(sub.name, sub.handler)); err != nil {
			return err
		}
	}
	return nil
}

// Handler serves the metrics to clients that send the bearer token. It returns
// nil if the token is empty, which means that metrics are turned off.
func (m *Metrics) Handler(token string) http.Handler {
	if token == "" {
		return nil
	}
	metrics := promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !hasBearerToken(r, token) {
			writeBearerUnauthorized(w)
			return
		}
		metrics.ServeHTTP(w, r)
	})
}

// Counted wraps a message handler so that every message it gets is counted.
func (m *Metrics) Counted(topic string, handler MessageHandler) MessageHandler {
	return func(t string, payload []byte) {
		m.messagesReceived.WithLabelValues(topic).Inc()
		m.lastMessage.WithLabelValues(topic).SetToCurrentTime()
		handler(t, payload)
	}
}

// InvalidMessage counts a message that could not be read.
func (m *Metrics) InvalidMessage(topic string) {
	m.validationErrors.WithLabelValues(topic).Inc()
}

// AccessEvent counts one access decision, not one card: a read with several
// cards has a single result.
func (m *Metrics) AccessEvent(source string, accepted bool) {
	m.accessEvents.WithLabelValues(source, accessResult(accepted)).Inc()
}

func accessResult(accepted bool) string {
	if accepted {
		return "accepted"
	}
	return "denied"
}

// CardReadAnswered records how long it took to answer a card read.
func (m *Metrics) CardReadAnswered(d time.Duration) {
	m.cardReadRoundtrip.Observe(d.Seconds())
}

// ControllerUp reports whether the controller sent a heartbeat recently. It is
// false after a server start until the first one arrives.
func (m *Metrics) ControllerUp() bool {
	m.controller.mu.Lock()
	defer m.controller.mu.Unlock()
	return m.controller.isUp(m.controller.heartbeatAt)
}

func (m *Metrics) onHeartbeat(_ string, payload []byte) {
	var msg HeartbeatMsg
	if err := json.Unmarshal(payload, &msg); err != nil {
		m.InvalidMessage(topicHeartbeat)
		// A heartbeat with a field of an unexpected type still proves that the
		// controller is alive, but Unmarshal leaves 0 in that field, so the
		// values cannot be used. An empty Field means that the payload is not
		// an object at all.
		var typeErr *json.UnmarshalTypeError
		if !errors.As(err, &typeErr) || typeErr.Field == "" {
			m.logger.Warn("parse heartbeat", "err", err)
			return
		}
		// Debug only: firmware that does this does it every few seconds.
		m.logger.Debug("heartbeat has an unexpected format", "err", err)
		msg = HeartbeatMsg{}
	}
	m.controller.heartbeatReceived(msg)
}

func (m *Metrics) onDoorState(_ string, payload []byte) {
	var msg DoorStateMsg
	if err := json.Unmarshal(payload, &msg); err != nil {
		m.InvalidMessage(topicDoorState)
		m.logger.Warn("parse doorState", "err", err)
		return
	}
	if msg.Open == nil {
		m.InvalidMessage(topicDoorState)
		m.logger.Warn("doorState without open")
		return
	}
	m.controller.doorStateReceived(*msg.Open)
	if *msg.Open {
		expected := "unknown"
		if msg.Expected != nil {
			expected = strconv.FormatBool(*msg.Expected)
		}
		m.doorOpened.WithLabelValues(expected).Inc()
	}
}

func (m *Metrics) onDoorCurrent(_ string, payload []byte) {
	var msg DoorCurrentMsg
	if err := json.Unmarshal(payload, &msg); err != nil {
		m.InvalidMessage(topicDoorCurrent)
		m.logger.Warn("parse doorCurrent", "err", err)
		return
	}
	for stat, value := range map[string]*float64{
		"avg": msg.Currents.Door,
		"min": msg.Currents.DoorMin,
		"max": msg.Currents.DoorMax,
	} {
		if value != nil {
			m.lastOpenCurrent.WithLabelValues(stat).Set(*value)
		}
	}
}

func (m *Metrics) onSyslog(_ string, payload []byte) {
	var msg SyslogMsg
	if err := json.Unmarshal(payload, &msg); err != nil {
		m.InvalidMessage(topicSyslog)
		m.logger.Warn("parse syslog", "err", err)
		return
	}
	// Only known levels become label values, because anyone who can reach the
	// broker could otherwise create any number of series.
	level := strings.ToLower(msg.Level)
	switch level {
	case "error", "warn", "info", "debug", "verbose":
	default:
		level = "other"
	}
	m.logMessages.WithLabelValues(level).Inc()
}

// controllerCollector reports the controller's last known state. It is a custom
// collector so that values disappear when they are missing or out of date,
// instead of staying at the last reading.
type controllerCollector struct {
	now func() time.Time

	mu          sync.Mutex
	heartbeat   HeartbeatMsg
	heartbeatAt time.Time
	doorOpen    *bool
	doorOpenAt  time.Time

	up, lastHeartbeat, uptime, freeRAM, temperature, voltage, externalPower,
	systemCurrent, doorCurrent, wifiSignal, readerConnected, maintenance,
	info, door *prometheus.Desc
}

func newControllerCollector(labels prometheus.Labels) *controllerCollector {
	desc := func(name, help string, variable ...string) *prometheus.Desc {
		return prometheus.NewDesc(prometheus.BuildFQName(metricsNamespace, "", name), help, variable, labels)
	}
	return &controllerCollector{
		now:             time.Now,
		up:              desc("controller_up", "Whether the controller sent a heartbeat in the last 60 seconds."),
		lastHeartbeat:   desc("controller_last_heartbeat_timestamp_seconds", "Unix time at which the last heartbeat was received."),
		uptime:          desc("controller_uptime_seconds", "Time since the controller booted."),
		freeRAM:         desc("controller_free_ram_bytes", "Free RAM of the controller. min is the lowest since it booted.", "stat"),
		temperature:     desc("controller_temperature_celsius", "Temperature of the controller."),
		voltage:         desc("controller_voltage_volts", "Supply voltages. poe is 0 without PoE.", "rail"),
		externalPower:   desc("controller_external_power_ok", "Whether the external 12 V connector has power."),
		systemCurrent:   desc("controller_system_current_amperes", "Current used by the controller."),
		doorCurrent:     desc("controller_door_current_amperes", "Lock current from the last heartbeat.", "stat"),
		wifiSignal:      desc("controller_wifi_signal_dbm", "WiFi signal strength. Absent on other connections."),
		readerConnected: desc("controller_reader_connected", "Whether the reader is connected. Also 0 if it is not installed.", "reader"),
		maintenance:     desc("controller_maintenance_mode", "Whether maintenance mode is on."),
		info: desc("controller_info", "Firmware and hardware of the controller. Always 1.",
			"firmware", "git", "idf", "board_rev", "mac", "connection"),
		door: desc("door_open", "Whether the door is open. Absent until the controller reports a change."),
	}
}

func (c *controllerCollector) heartbeatReceived(msg HeartbeatMsg) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()

	// The controller only reports door changes, and those during an outage or a
	// reboot can be lost. Forget the state from before, but keep one that
	// arrived just ahead of the first heartbeat.
	doorAge := now.Sub(c.doorOpenAt)
	outage := now.Sub(c.heartbeatAt) > heartbeatTimeout && doorAge > heartbeatTimeout
	rebooted := msg.Uptime != nil && doorAge.Seconds() > *msg.Uptime
	if outage || rebooted {
		c.doorOpen = nil
	}

	c.heartbeat = msg
	c.heartbeatAt = now
}

// isUp reports whether a controller with this last heartbeat counts as online.
func (c *controllerCollector) isUp(heartbeatAt time.Time) bool {
	return !heartbeatAt.IsZero() && c.now().Sub(heartbeatAt) <= heartbeatTimeout
}

func (c *controllerCollector) doorStateReceived(open bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.doorOpen = &open
	c.doorOpenAt = c.now()
}

func (c *controllerCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{
		c.up, c.lastHeartbeat, c.uptime, c.freeRAM, c.temperature, c.voltage, c.externalPower,
		c.systemCurrent, c.doorCurrent, c.wifiSignal, c.readerConnected, c.maintenance,
		c.info, c.door,
	} {
		ch <- d
	}
}

func (c *controllerCollector) Collect(ch chan<- prometheus.Metric) {
	c.mu.Lock()
	hb, at, doorOpen := c.heartbeat, c.heartbeatAt, c.doorOpen
	c.mu.Unlock()

	gauge := func(d *prometheus.Desc, value float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(d, prometheus.GaugeValue, value, labels...)
	}
	number := func(d *prometheus.Desc, value *float64, labels ...string) {
		if value != nil {
			gauge(d, *value, labels...)
		}
	}
	flag := func(d *prometheus.Desc, value *bool, labels ...string) {
		if value != nil {
			gauge(d, boolValue(*value), labels...)
		}
	}

	up := c.isUp(at)
	gauge(c.up, boolValue(up))
	if !at.IsZero() {
		gauge(c.lastHeartbeat, float64(at.UnixMilli())/1000)
	}
	if !up {
		return
	}

	flag(c.door, doorOpen)
	number(c.uptime, hb.Uptime)
	number(c.freeRAM, hb.RAM.Current, "current")
	number(c.freeRAM, hb.RAM.Minimum, "min")
	// The firmware sends absolute zero if it cannot read the sensor.
	if hb.Temperature != nil && *hb.Temperature > -273 {
		gauge(c.temperature, *hb.Temperature)
	}
	number(c.voltage, hb.Voltages.V12, "12v")
	number(c.voltage, hb.Voltages.V5, "5v")
	number(c.voltage, hb.Voltages.PoE, "poe")
	flag(c.externalPower, hb.Voltages.External12OK)
	number(c.systemCurrent, hb.Currents.System)
	number(c.doorCurrent, hb.Currents.Door, "current")
	number(c.doorCurrent, hb.Currents.DoorMin, "min")
	number(c.doorCurrent, hb.Currents.DoorMax, "max")
	// The firmware sends 0 if it cannot read the signal strength.
	if rssi := hb.Connection.WifiStrength; hb.Connection.Type == "wifi" && rssi != nil && *rssi != 0 {
		gauge(c.wifiSignal, *rssi)
	}
	for i, connected := range hb.Readers[:min(len(hb.Readers), maxReaders)] {
		gauge(c.readerConnected, boolValue(connected), strconv.Itoa(i+1))
	}
	flag(c.maintenance, hb.MaintenanceMode)
	if hb.Version != (HeartbeatMsg{}.Version) {
		gauge(c.info, 1, hb.Version.App, hb.Version.Git, hb.Version.IDF, hb.Version.BoardRev, hb.Version.MAC, hb.Connection.Type)
	}
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}
