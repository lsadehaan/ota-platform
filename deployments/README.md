# Local stack

`docker-compose.engine.yml` runs the platform on one host. The OTA engine is a
single process: the API, console, campaign planner, card executor and SMPP
client pass work over Go channels, and durable state is in Postgres.

| Service | What it is | Host port |
|---|---|---|
| `postgres` | TimescaleDB (Postgres 16) with `pg_stat_statements` | |
| `db-migrate` | applies the schema, then exits | |
| `ota-engine` | API, console and campaign execution | 8080 |
| `mock-smsc` | test SMSC: accepts submits, sends delivery reports and a PoR | |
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

The console is at `http://localhost:8080` (sign in with `API_KEY`).

`docker-compose.engine-load.yml` raises worker counts, channel buffers, the
SMPP window and connections, and shortens the mock SMSC delays.

## Debugging

Admin-scope endpoints:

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

## Stop

```bash
make engine-down
```
