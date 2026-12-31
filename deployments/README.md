# Local stack

`docker-compose.engine.yml` runs the platform on one host. The OTA engine is a
single process: the API, console, campaign planner, card executor and SMPP
client pass work over Go channels, and durable state is in Postgres.

| Service | What it is | Host port |
|---|---|---|
| `postgres` | TimescaleDB (Postgres 16) with `pg_stat_statements` | |
| `db-migrate` | applies the schema, then exits | |
| `ota-engine` | API, console and campaign execution | 8080 |
| `mock-smsc` | test SMSC ([go-smsc](https://github.com/IDNTEQ/go-smsc) `cmd/mock-smsc`): accepts submits, sends delivery reports and a PoR | |
| `otel-collector` | receives the engine's metrics and traces | 4317, 9464 |
| `prometheus` | scrapes the collector, cAdvisor, node and Postgres exporters | 9090 |
| `grafana` | dashboards (`admin` / `admin`) | 3002 |
| `pgadmin` | Postgres browser (`admin@example.com` / `admin`) | 5050 |
| `node-exporter`, `cadvisor`, `postgres-exporter` | host, container and Postgres metrics | |

## Start

The compose file needs two keys. Keep the master key: card keys are stored
encrypted with it.

```bash
export OTA_KEYSTORE_MASTER_KEY=$(openssl rand -hex 32)
export API_KEY=$(openssl rand -hex 24)
make engine-up        # or make engine-up-load for the single-host load settings
```

The console is at `http://localhost:8080`. On the first visit it asks for `API_KEY` once to create the first admin user; after that people sign in with their own user name and password.

`docker-compose.engine-load.yml` raises worker counts, channel buffers, the
SMPP window and connections, and shortens the mock SMSC delays.

## Debugging

Endpoints for the admin role:

- `GET /api/v1/debug/campaign/:id`
- `GET /api/v1/debug/card/:id`
- `GET /api/v1/debug/queues` (channel depths)
- `GET /api/v1/debug/stuck`
- `/debug/pprof/*`

```bash
curl -H "Authorization: Bearer $API_KEY" http://localhost:8080/api/v1/debug/queues
```

Prometheus labels container CPU and memory by service from a config that
`prometheus-config` writes at startup from the running container IDs. After
recreating a service on its own, refresh it:

```bash
docker compose -f deployments/docker-compose.engine.yml up -d --force-recreate prometheus-config prometheus
```

## Stage metrics

The engine also reports itself as one stage of an SMS chain, under names that
the other parts of the chain (the SMSC gateways) use as well. Every series has
the label `stage="ota_engine"` and `instance` set to the engine's instance id
(`OTA_INSTANCE`, else `OTEL_SERVICE_INSTANCE_ID`). The engine serves them at
`/metrics` (Prometheus text) and sends them over OTLP when
`OTEL_EXPORTER_OTLP_ENDPOINT` is set.

| Series | What it is |
|---|---|
| `pipeline_stage_inflight` | SMS parts sent to the SMSC and not answered yet (SMPP window in use) |
| `pipeline_stage_capacity` | `SMPP_WINDOW_SIZE` times `SMPP_CONNECTIONS` |
| `pipeline_stage_rate_limit_per_second` | sum of `throttle_sms_per_sec` of the running campaigns; 0 if none runs or one runs without a throttle |
| `pipeline_stage_queue_depth` | SMS waiting at the engine: held back by a campaign throttle, or built and waiting for the SMPP client |
| `pipeline_stage_messages_total{outcome}` | `forwarded` when the SMSC took an SMS, then one result for it: `delivered` (receipt, or the card answered), `unknown_subscriber` and `absent_subscriber` (MAP error 1, or 5, 6 and 27, in the receipt's `network_error_code`), `no_por` (the card's expected answer did not come in time), `rejected` (the SMSC refused the submit for good) or `failed` |
| `pipeline_stage_backpressure_received_total` | submits the SMSC refused with `ESME_RTHROTTLED`, `ESME_RMSGQFUL` or `ESME_RSYSERR`; no outcome: the card waits and is sent again, and counts as `failed` when it has no attempts left |

## Stop

```bash
make engine-down
```
