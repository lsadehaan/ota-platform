# Benchmark Record — Single-Host OTA Engine, 2026-03-14

Reconstructed 2026-10-02 from the surviving Postgres volume (`deployments_pgdata`) and the compose files on the test host. The headline 500k-card run cited in commit `a34374e` was **not** preserved: the volume was recreated at 18:22 UTC the same day. This record covers the run that *was* preserved, plus what is known about the 500k run.

## Environment

| Item | Value |
|---|---|
| Host | Oracle Cloud VM.Standard.A1.Flex, 4 OCPU Ampere ARM64, 24 GB RAM, Ubuntu 24.04 |
| Topology | Everything on one host: TimescaleDB (pg16), `ota-engine`, `mock-smsc`, observability stack |
| Code | `ota-platform` at `a34374e` (main), go-smsc v0.1.0 |
| Compose | `deployments/docker-compose.engine.yml` + `docker-compose.engine-load.yml` (`make engine-up-load`) |
| SMSC | **Mock SMSC** — `DLR_DELAY_MS=10`, `MO_DELAY_MS=10` (load overlay), `DLR_SUCCESS_RATE=1.0`, `ENABLE_MO=true`. No real network. |

### Engine settings (load overlay)

```
ENGINE_ACTIVATE_WORKERS=128  ENGINE_GATEWAY_WORKERS=64  ENGINE_DLR_WORKERS=64  ENGINE_MO_WORKERS=64
ENGINE_CHANNEL_BUFFER=20000  ENGINE_COUNTER_BLOCK_SIZE=2000
SMPP_CONNECTIONS=12  SMPP_WINDOW_SIZE=200  SMPP_DELIVER_WORKERS=16
DB_MAX_OPEN_CONNS=24  DB_MAX_IDLE_CONNS=12  GOMEMLIMIT=3GiB
ENGINE_STATE_WRITER_WORKERS=4  ENGINE_STATE_WRITER_BATCH=10000  ENGINE_STATE_WRITER_FLUSH_MS=2000
ENGINE_MSG_LOG_DISABLED=true     # message_history NOT written during the run
```

## Preserved run: 200,000-card e2e campaign

| Metric | Value |
|---|---|
| Campaign | `e2e-1773512567375504483-campaign`, type `script`, 200 shards, 1 profile |
| Work per card | 1 command (5-byte script), `expect_response=true` → 1 MT SMS + DLR + MO/PoR |
| Started → completed | 18:24:12.73 → 18:25:24.38 UTC = **71.6 s** |
| Result | **200,000 completed, 0 failed, 0 skipped** |
| Average throughput | **≈ 2,790 cards/s** (= MT SMS/s, single-part messages) |
| Steady-state throughput | **3,480–4,060 cards/s** (10 s buckets, after ~8 s ramp-up) |
| Card time-in-system (p50 / p95 / p99) | 41.5 s / 66.1 s / 67.4 s — dominated by queueing, since all 200k cards are activated at start |
| State transitions | 598,347 (≈ 3 per card: pending → in_progress → completed) |

Completions per second (10 s buckets): 1,370 → 3,476 → 3,670 → 3,589 → 3,518 → 4,062 → 312 (tail).

## Headline run: 500,000 cards (data not preserved)

From commit `a34374e` / PR #2 and the developer's notes on the host:

- 500,000 cards, **2 m 28 s, 3,380 TPS wall clock** (2,543 TPS measured from DB timestamps), sustained 3,300–4,200 TPS, 0 failures.
- Before the MSISDN shard-preload fix: 1,973 TPS, 4 m 13 s.
- Same host and stack as above; steady-state rates match the preserved 200k run.

## Caveats — what these numbers do and don't show

1. **Mock SMSC with 10 ms DLR/MO delays and 100% success.** Real SMSCs add latency, throttling, windowing limits and failures; real SIM PoR round-trips take seconds.
2. **Message history logging was disabled** (`ENGINE_MSG_LOG_DISABLED=true`). Production needs `message_history` for audit/support, which adds write load not measured here.
3. **One single-part SMS per card.** Multi-step scripts or concatenated (multi-part) OTA messages multiply SMPP and state-write load.
4. Single host, no network between components; Postgres shares 4 cores with everything else.
5. "TPS" here = card completions/sec, which equals MT SMS/sec only for this 1-command, single-part workload.

## Reproducing

The seeder and the end-to-end test this run used were removed on 2026-12-30; check out
`b5d0aa3` to run them.

```bash
make engine-up-load                       # on a 4+ core host with Docker
go run ./cmd/seed-card-dataset -base-url http://localhost:8080 -profiles 1 -cards-per-profile 200000
E2E_CARD_COUNT=200000 make e2e-test       # or create a script campaign via the API/UI
```

Record hardware, settings and the campaign row (`campaigns.started_at/completed_at`, `campaign_stats`) alongside any new result.
