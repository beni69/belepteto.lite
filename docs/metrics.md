# Prometheus metrics

`GET /metrics` serves the controller's health, door activity, and message
handling in the Prometheus format. It is turned off until
`BELEPTETO_METRICS_TOKEN` is set.

## Setup

1. Set `BELEPTETO_METRICS_TOKEN` to a long, random secret and restart the server.
2. Add the server to the Prometheus configuration:

   ```yaml
   scrape_configs:
     - job_name: belepteto
       scrape_interval: 15s
       scheme: https # http if there is no reverse proxy
       authorization:
         credentials: YOUR_BELEPTETO_METRICS_TOKEN
       static_configs:
         - targets: ["belepteto.example.com"]
   ```

3. Import [`misc/grafana-dashboard.json`](../misc/grafana-dashboard.json) into
   Grafana.

Prometheus keeps data for 15 days by default. Set
`--storage.tsdb.retention.time=90d` to keep it longer.

## Available metrics

| Metric | Meaning |
| --- | --- |
| `belepteto_controller_up` | 1 if the controller sent a heartbeat in the last 60 seconds |
| `belepteto_controller_last_heartbeat_timestamp_seconds` | When the last heartbeat arrived |
| `belepteto_controller_uptime_seconds` | Time since the controller booted |
| `belepteto_controller_free_ram_bytes{stat}` | Free RAM: `current`, and `min` since the controller booted |
| `belepteto_controller_temperature_celsius` | Temperature |
| `belepteto_controller_voltage_volts{rail}` | `12v`, `5v`, `poe`; PoE is 0 on a 12 V supply |
| `belepteto_controller_external_power_ok` | Whether the external 12 V connector has power |
| `belepteto_controller_system_current_amperes` | Current used by the controller |
| `belepteto_controller_door_current_amperes{stat}` | Lock current: `current`, `min`, `max` |
| `belepteto_controller_wifi_signal_dbm` | Signal strength, only on WiFi |
| `belepteto_controller_reader_connected{reader}` | Whether reader `1` or `2` is connected; also 0 if it is not installed |
| `belepteto_controller_maintenance_mode` | Whether maintenance mode is on |
| `belepteto_controller_info{firmware,git,idf,board_rev,mac,connection}` | Always 1; the labels describe the controller |
| `belepteto_door_open` | Whether the door is open |
| `belepteto_door_opened_total{expected}` | Physical openings; `false` if the lock was closed, `unknown` if the firmware does not say |
| `belepteto_door_last_open_current_amperes{stat}` | Lock current during the last opening: `avg`, `min`, `max`; only for locks powered to open |
| `belepteto_controller_log_messages_total{level}` | Log messages sent by the controller |
| `belepteto_access_events_total{source,result}` | Access decisions, `accepted` or `denied` |
| `mqtt_messages_received_total{topic}` | Messages received from the controller |
| `mqtt_validation_errors_total{topic}` | Messages that could not be read |
| `mqtt_last_message_received_timestamp_seconds{topic}` | When the last message arrived |
| `mqtt_cardread_roundtrip_seconds` | Time from receiving a card read to sending `open` or `deny` (histogram) |
| `belepteto_build_info{version,commit}` | Always 1; the running version of the server |

The `belepteto_controller_*`, `belepteto_door_*`, and `belepteto_access_*`
metrics also have a `controller` label with the controller's ID. The standard
`go_*` and `process_*` metrics are included too. No metric contains people or
card UIDs.

## Reading the values

- **Offline controller:** when `belepteto_controller_up` is 0, the values from
  the heartbeat and `belepteto_door_open` are absent, so that old readings do not
  look current.
- **Missing values:** a value that the firmware does not send or could not
  measure is absent, not 0.
- **Door state:** the controller only reports changes, so `belepteto_door_open` is
  absent until the door moves after a server restart, a controller reboot, or more
  than 60 seconds without a heartbeat.
- **Access sources:** `server` and `remote` are decisions of this server for cards
  and for opens from the web UI or the API. `offline`, `timeout`, and `manual` are
  [reported by the controller](../README.md#access-logs-and-csv-export). Do not add them up:
  a scan that the server answered too late counts as both `server` and `timeout`.

The broker accepts any client, so anyone who can reach the MQTT port can send
false values. Use the metrics for monitoring, not as evidence.

## Example alerts

Add these to a Prometheus rule file:

```yaml
groups:
  - name: belepteto
    rules:
      - alert: ControllerOffline
        expr: belepteto_controller_up == 0
        for: 2m
      - alert: ReaderDisconnected # was connected in the last day
        expr: belepteto_controller_reader_connected == 0 and max_over_time(belepteto_controller_reader_connected[1d]) == 1
        for: 5m
      - alert: DoorOpenedWhileLocked
        expr: increase(belepteto_door_opened_total{expected="false"}[5m]) > 0
      - alert: ServerTooSlow
        expr: increase(belepteto_access_events_total{source="timeout"}[15m]) > 0
```
