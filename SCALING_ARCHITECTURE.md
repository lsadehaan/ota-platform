# OTA Platform: Internet-Scale Architecture

## Design Constraint

Per-card processing is **strictly sequential**: each SMS command sent to a card must
wait for the DLR (and optionally MO/PoR) of the previous command before sending the
next. However, there is **no limit on how many cards can be processed in parallel**
across any number of campaigns. Back-pressure from the SMPP sending layer is the
natural rate limiter.

## Current Architecture Problems

The current system cannot scale because:

1. **`StartCampaign()` loops cards sequentially in a single goroutine** -- one card
   at a time, blocking on Kafka publish
2. **Single Kafka consumer per topic** -- DLR/MO processing is single-threaded
3. **Single SMPP connection, synchronous submit** -- no windowing, no connection pool
4. **Campaign state lives in PostgreSQL hot path** -- every DLR triggers 5-10 DB
   round-trips to advance a card
5. **No horizontal scaling** -- a single OTA Manager instance processes everything

## Target Architecture

```
                                    +-----------------+
                                    |   PostgreSQL    |
                                    |  (cold storage) |
                                    +--------+--------+
                                             |
+----------+    +-------------------+   +----+-----+   +-------------------+
| REST API |    |    Card Worker    |   |          |   |    SMS Sender     |
| (Gin)    |--->|    Pool (N)       |<->|  Redis   |<->|    Pool (M)       |
| + WS Hub |    |                   |   |  (hot    |   |                   |
+----------+    | Kafka consumer    |   |   state) |   | Kafka consumer    |
                | group: card-      |   |          |   | group: send-sms   |
                | events            |   +----------+   | SMPP pool (P      |
                +-------------------+                  |   connections,     |
                         ^                             |   W window each)   |
                         |                             +-------------------+
                    Kafka topics                              |
                 (partitioned by                         SMPP to SMSC(s)
                  card_id hash)
```

### Core Principle: Card as the Unit of Work

A card is a **state machine**. The state transitions are driven by events, not by
procedural loops. Each card progresses independently through its campaign's command
sequence.

```
                                  DLR
pending ──> sending ──> awaiting_dlr ──> awaiting_mo ──> sending (next step)
   |                        |                |               |
   |                    DLR FAILED       PoR error      no more steps
   |                        |                |               |
   v                        v                v               v
 failed               retry/failed        failed         completed
```

Events that drive state transitions:
- `card.activate` -- start processing a card (initial or next step)
- `card.dlr_received` -- delivery report arrived
- `card.mo_received` -- mobile-originated response arrived
- `card.step_completed` -- advance to next command or mark complete
- `card.failed` -- terminal failure after retries exhausted

## Component Design

### 1. Campaign Activation (API Layer)

When a campaign starts, it no longer loops through cards. Instead:

```go
func (cs *CampaignService) StartCampaign(ctx context.Context, campaignID uuid.UUID) error {
    // 1. Validate campaign, mark as "running"
    // 2. Batch-update all campaign_cards to "activating"
    // 3. Persist activation intents to DB outbox in the SAME transaction
    // 4. Outbox publisher emits card.activate events to Kafka
    //    Key = card_id (ensures per-card ordering)
    //    Partitioned across N partitions
    // 5. Return immediately -- processing is async
}
```

For a 100,000-card campaign, this publishes 100K events to Kafka in batched writes
(~1-2 seconds) and returns. The card workers pick them up in parallel.

### Activation Consistency Requirement

Campaign status updates and card activation events must be atomic from the business
point of view. Use a transactional outbox:

1. DB transaction writes:
   - campaign status change (`pending` -> `running`)
   - campaign_cards transition (`pending` -> `activating`)
   - outbox rows for each `card.activate`
2. Background outbox publisher sends events to Kafka and marks rows as published

Without this, partial publish failures can strand cards in `activating` with no
corresponding event.

### 2. Card Worker Pool (OTA Manager instances)

Multiple OTA Manager instances form a **Kafka consumer group** on the `card-events`
topic. Kafka guarantees that all events for a given card_id go to the same partition,
and each partition is consumed by exactly one instance. This gives us:

- **Per-card ordering** without locks
- **Horizontal scaling** by adding more instances
- **Automatic rebalancing** when instances join/leave

Each card worker handles events for its assigned partitions:

```go
func (w *CardWorker) handleEvent(ctx context.Context, event CardEvent) error {
    switch event.Type {
    case "card.activate":
        return w.activateCard(ctx, event)
    case "card.dlr_received":
        return w.processDLR(ctx, event)
    case "card.mo_received":
        return w.processMO(ctx, event)
    }
}
```

**Hot state in Redis** -- instead of hitting PostgreSQL for every event:

```
card:{card_id}:state     = {campaign_id, current_step, status, retry_count, last_msg_id}
card:{card_id}:keys      = {enc_key, auth_key, kek, profile_id}  (cached on first use)
campaign:{id}:commands   = [{sequence, app_id, script, expect_response}, ...]  (cached)
campaign:{id}:status     = "running"
campaign:{id}:progress   = {pending: N, in_progress: N, completed: N, failed: N}
smpp:{smpp_msg_id}       = {msg_id, campaign_id, card_id}  (TTL 5 min)
counter:{card_id}:{app_id} = current_counter_value  (atomic INCR)
```

### Event Idempotency Contract

Kafka delivery is at-least-once. Every event type must be safe under replay.

- Add `event_id` (UUID) and `attempt` to all card-events
- Store dedupe keys with TTL in Redis:
  `dedupe:{event_id}` -> processed_at
- State updates use CAS/version checks:
  process event only if `event.step == state.current_step` (or valid retry path)
- DLR/MO handlers ignore already-terminal transitions

This avoids duplicate transitions while preserving at-least-once reliability.

### Counter Semantics (GSM 03.48)

For most production SIM profiles, counter validation is monotonic/"greater-than"
with a bounded acceptance window, not strict exact-match. Operationally this means:

- Duplicate `card.activate` events may consume extra counter values
- The SIM generally still accepts later commands as long as the counter advances
  and remains within the card profile's accepted window
- This is primarily an efficiency/counter-consumption concern, not an immediate
  functional correctness failure

Design implication:

- Keep `counter:{card_id}:{app_id}` as atomic monotonic `INCR`
- Treat duplicate activations as tolerable but still worth minimizing (to reduce
  unnecessary counter burn and avoid pushing near window limits)
- Monitor "counter drift" (allocated vs accepted) as an operational metric

When `card.activate` fires:
1. Load card keys + profile from Redis (or PostgreSQL on cache miss)
2. Load campaign commands from Redis (or PostgreSQL on cache miss)
3. Build GSM 03.48 packet, frame SMS
4. Create MessageLog row in PostgreSQL (async batch insert via channel)
5. Publish SendSMSMessage to `send-sms` Kafka topic (keyed by card_id)
6. Update card state in Redis: `status=awaiting_dlr`
7. HINCRBY campaign progress counter

When `card.dlr_received` fires:
1. Load card state from Redis (O(1))
2. If DELIVRD and command expects MO: set `status=awaiting_mo`
3. If DELIVRD and no MO expected: publish `card.activate` for next step
4. If FAILED and retries < max: publish `card.activate` (retry)
5. If FAILED and retries exhausted: set `status=failed`, update progress counter
6. Update MessageLog status asynchronously

### 3. SMS Sender Pool

Multiple SMS Sender instances in a consumer group on `send-sms`. Each instance
manages a **pool of SMPP connections** with **windowed submits**.

#### SMPP Connection Pool

```go
type SMPPPool struct {
    connections []*SMPPConn
    semaphore   chan struct{}  // total outstanding submits across all connections
}

type SMPPConn struct {
    client  *smpp.Client
    window  chan struct{}  // per-connection window (e.g., 10 outstanding)
}
```

- Each connection allows W concurrent outstanding submit_sm PDUs (SMPP windowing)
- Total throughput per instance = P connections x W window
- Example: 5 connections x 20 window = 100 concurrent submits per instance
- 10 instances = 1,000 concurrent submits globally

#### Windowed Submit

```go
func (c *SMPPConn) SubmitAsync(req *SubmitRequest) <-chan *SubmitResponse {
    c.window <- struct{}{}  // acquire window slot (blocks if window full = back-pressure)
    seq := c.nextSeq()
    respCh := c.registerPending(seq)
    c.writePDU(buildSubmitSM(req, seq))
    // Release window slot when response arrives (in readLoop goroutine)
    go func() {
        defer func() { <-c.window }()  // ALWAYS release slot
        select {
        case resp := <-respCh:
            resultCh <- resp
        case <-time.After(30 * time.Second):
            resultCh <- &SubmitResponse{Error: ErrSubmitTimeout}
        }
    }()
    return resultCh
}
```

This is the **back-pressure mechanism**: when all SMPP windows are full, the Kafka
consumer naturally slows down because `SubmitAsync` blocks on `c.window`.

Implementation requirement:

- Window slots must be released on all paths: response, timeout, disconnect, cancel
- Pending map entries must be cleaned up on timeout/disconnect
- Reconnect must fail in-flight submits fast so retries can be scheduled

#### Auto-Reconnect

```go
func (p *SMPPPool) reconnectLoop(ctx context.Context) {
    for {
        for i, conn := range p.connections {
            if !conn.client.IsBound() {
                // Exponential backoff reconnect
                if err := conn.client.Connect(ctx); err != nil {
                    log.Warn("reconnect failed", "conn", i, "err", err)
                    continue
                }
                go conn.client.ReadLoop()
            }
        }
        time.Sleep(5 * time.Second)
    }
}
```

### 4. Kafka Topic Design

| Topic | Partitions | Key | Consumer Group | Purpose |
|-------|-----------|-----|----------------|---------|
| `card-events` | 64-128 | card_id | `card-workers` | Card state machine events |
| `send-sms` | 32-64 | card_id | `sms-senders` | SMS submit requests |
| `sms-dlr` | 32-64 | card_id | `card-workers` | DLR delivery reports |
| `sms-mo` | 32-64 | card_id | `card-workers` | MO responses from SIM |
| `message-log` | 16 | msg_id | `log-writers` | Async message log inserts |

**All event topics are keyed by `card_id`** to guarantee per-card ordering.
A card's activate, DLR, and MO events always land on the same partition.

DLR/MO correlation requirement:

- Primary correlation key: internal `msg_id`
- Secondary fallback: `smpp_message_id` with durable lookup
- Redis `smpp:{smpp_msg_id}` TTL mapping is a cache only; authoritative fallback
  must exist in PostgreSQL (`message_log.smpp_message_id` index) for late DLRs,
  restarts, and replays.

### 5. PostgreSQL (Cold Storage)

PostgreSQL becomes the **system of record** but is no longer on the hot path for
every SMS. It handles:

- Campaign/card/profile CRUD (API operations)
- MessageLog inserts (batched asynchronously)
- Campaign completion checks (periodic, not per-card)
- Dashboard queries (materialized views)

Redis security requirements (because key material is cached):

- TLS for all Redis traffic
- AUTH + ACL with least privilege per service
- Encrypt sensitive values (`enc_key`, `auth_key`, `kek`) before Redis write
  using KMS-managed data-encryption keys
- Short TTL for cached secrets + explicit cache invalidation on key rotation
- Disable dangerous Redis commands in production profiles where possible

#### Batch Message Log Writer

A dedicated consumer on `message-log` topic batches inserts:

```go
func (w *LogWriter) batchInsertLoop(ctx context.Context) {
    batch := make([]db.MessageLog, 0, 500)
    ticker := time.NewTicker(100 * time.Millisecond)
    for {
        select {
        case msg := <-w.incoming:
            batch = append(batch, msg)
            if len(batch) >= 500 {
                w.db.CreateInBatches(&batch, 500)
                batch = batch[:0]
            }
        case <-ticker.C:
            if len(batch) > 0 {
                w.db.CreateInBatches(&batch, len(batch))
                batch = batch[:0]
            }
        }
    }
}
```

#### Required Indexes

```sql
-- Hot path lookups
CREATE INDEX idx_message_log_smpp_id ON message_log(smpp_message_id) WHERE smpp_message_id IS NOT NULL;
CREATE INDEX idx_message_log_counter ON message_log(card_id, counter_hex, direction) WHERE counter_hex IS NOT NULL;
CREATE INDEX idx_campaign_cards_status ON campaign_cards(campaign_id, status);
CREATE INDEX idx_cards_msisdn ON cards(msisdn);

-- Partition message_log by month for query performance
CREATE TABLE message_log (
    ...
) PARTITION BY RANGE (created_at);
```

#### Campaign Completion Check

Instead of checking after every single card event (current: 3 COUNT queries per DLR),
use Redis atomic counters and periodic reconciliation:

```go
// In card worker, after a card reaches terminal state:
func (w *CardWorker) updateProgress(campaignID string, fromStatus, toStatus string) {
    pipe := w.redis.Pipeline()
    pipe.HIncrBy(ctx, "campaign:"+campaignID+":progress", fromStatus, -1)
    pipe.HIncrBy(ctx, "campaign:"+campaignID+":progress", toStatus, 1)
    pipe.Exec(ctx)

    // Check if all cards are done (fast Redis read)
    progress := w.redis.HGetAll(ctx, "campaign:"+campaignID+":progress")
    pending := progress["pending"] + progress["in_progress"]
    if pending <= 0 {
        // Publish campaign.completed event
        w.publishCampaignComplete(campaignID, progress)
    }
}
```

### 6. WebSocket Hub (Unchanged)

The existing WebSocket hub design is fine for real-time updates. For multi-instance
deployments, add Redis Pub/Sub as a broadcast backbone:

```
Instance A publishes WS event → Redis Pub/Sub channel "ws:campaign:{id}"
Instance B subscribes → forwards to its local WebSocket clients
```

### 7. Rate Limiting / Throttling

The `ThrottleSMSPerSec` field on Campaign is enforced via a **token bucket** in Redis:

```go
func (w *CardWorker) acquireThrottle(ctx context.Context, campaignID string, rate int) error {
    // Redis-based token bucket using EVALSHA
    // Returns immediately if tokens available
    // Blocks/retries if rate limit exceeded
    // Shared across all card worker instances
}
```

This ensures that even with 50 card workers processing a campaign's cards in parallel,
the aggregate SMS rate doesn't exceed the configured limit.

## Scaling Dimensions

### Horizontal Scaling Table

| TPS Target | Card Workers | SMS Senders | SMPP Conns (total) | Window/Conn | Kafka Partitions | Redis | PostgreSQL |
|-----------|-------------|------------|--------------------|----|-------|-------|------------|
| 100 | 3 | 2 | 4 | 10 | 32 | 1 standalone | 1 primary |
| 500 | 8 | 4 | 12 | 20 | 64 | 1 standalone | 1 primary + 1 read replica |
| 2,000 | 20 | 10 | 40 | 20 | 128 | 3-node cluster | 1 primary + 2 read replicas |
| 5,000 | 50 | 20 | 100 | 25 | 256 | 6-node cluster | Partitioned, PgBouncer |
| 10,000+ | 100+ | 40+ | 200+ | 25 | 512 | Redis Cluster | Citus/partitioned |

### What Limits Throughput at Each Level

| Level | Bottleneck | Solution |
|-------|-----------|----------|
| 0-50 TPS | Single SMPP connection | Add connection pool + windowing |
| 50-200 TPS | Single Kafka consumer | Multiple consumer instances + partitions |
| 200-1000 TPS | PostgreSQL on hot path | Move hot state to Redis |
| 1000-5000 TPS | SMSC capacity | Multiple SMSCs, SMPP load balancing |
| 5000+ TPS | Kafka partition count, Redis throughput | Scale Kafka cluster, Redis Cluster |

## Implementation Order

### Phase 1: Parallel Card Processing (10x improvement)

**Changes:**
1. `campaign.go`: Replace sequential loop with batch Kafka publish of `card.activate`
   events
2. `consumer.go`: Add concurrent consumer with worker pool (configurable concurrency)
3. `card_worker.go` (new): Event-driven card state machine
4. Database indexes (see above)

**Result:** ~100-200 TPS with existing single SMPP connection

### Phase 2: SMPP Connection Pool + Windowing (10x improvement)

**Changes:**
1. `smpp/pool.go` (new): Connection pool with round-robin dispatch
2. `smpp/client.go`: Refactor Submit to support async/windowed operation
3. `smssender/service.go`: Use pool instead of single client
4. Add auto-reconnect logic

**Result:** ~500-1,000 TPS

### Phase 3: Redis Hot State (5x improvement)

**Changes:**
1. `internal/redis/` (new package): Redis client wrapper
2. `card_worker.go`: Read/write card state from Redis instead of PostgreSQL
3. Campaign progress tracking via Redis counters
4. SMPP correlation via Redis with TTL
5. Batch message log writer

**Result:** ~2,000-5,000 TPS

### Phase 4: Multi-Instance + Operational (linear scaling)

**Changes:**
1. Kubernetes deployment manifests (HPA on Kafka consumer lag)
2. Redis Pub/Sub for WebSocket cross-instance broadcast
3. Rate limiting via Redis token buckets
4. Prometheus metrics: SMS TPS, queue depth, SMPP window utilization, Redis ops
5. Health checks: SMPP connection status, Kafka lag, Redis connectivity
6. Graceful shutdown: drain in-flight cards, commit Kafka offsets

**Result:** Linear scaling to 10,000+ TPS by adding instances

## Kafka Message Schemas (Updated)

### card-events topic

```json
{
  "type": "card.activate",
  "card_id": "uuid",
  "campaign_id": "uuid",
  "step": 0,
  "retry_count": 0,
  "timestamp": "2026-03-06T..."
}
```

```json
{
  "type": "card.dlr_received",
  "card_id": "uuid",
  "campaign_id": "uuid",
  "msg_id": "uuid",
  "smpp_message_id": "SMSC-001",
  "dlr_status": "DELIVRD",
  "error_code": 0,
  "timestamp": "2026-03-06T..."
}
```

```json
{
  "type": "card.mo_received",
  "card_id": "uuid",
  "campaign_id": "uuid",
  "source_msisdn": "+1234567890",
  "payload_hex": "0A...",
  "timestamp": "2026-03-06T..."
}
```

### send-sms topic (unchanged)

Same as current `SendSMSMessage`.

### message-log topic (new)

```json
{
  "action": "create",
  "log": {
    "id": "uuid",
    "campaign_id": "uuid",
    "card_id": "uuid",
    "direction": "MT",
    "raw_payload": "base64...",
    "secured_payload": "base64...",
    "counter_hex": "0000000001",
    "status": "sent"
  }
}
```

```json
{
  "action": "update_dlr",
  "id": "uuid",
  "dlr_status": "DELIVRD",
  "smpp_message_id": "SMSC-001"
}
```

## Back-Pressure Flow

```
Cards activated (100K events)
        |
        v
   card-events topic (128 partitions)
        |
        v
   Card Workers (20 instances, ~6 partitions each)
     - Build GSM 03.48 packet (CPU, ~1ms)
     - Read keys/profile from Redis (~0.5ms)
     - Publish to send-sms topic (~2ms)
        |
        v
   send-sms topic (64 partitions)
        |
        v
   SMS Senders (10 instances, ~6 partitions each)
     - Acquire SMPP window slot (BLOCKS if all windows full) <-- BACK-PRESSURE POINT
     - Submit via SMPP (~5-20ms per submit)
     - On response: release window slot, store correlation in Redis
     - Kafka consumer only fetches next message when handler returns
        |
        v
    If all SMPP windows full:
      - SMS Sender handler blocks on window.acquire
      - Kafka consumer stops fetching (natural back-pressure)
      - card-events consumers keep publishing to send-sms
      - send-sms topic buffers messages (Kafka retention)
      - Eventually card-events consumers slow down too (send-sms producer blocks)
      - Card activation rate naturally matches SMPP capacity
```

Back-pressure is primarily natural via SMPP windows, but bounded safeguards are still
required:

- Bounded producer buffers and publish timeouts on card workers
- Per-campaign queue admission limits to prevent one campaign from flooding shared
  topics
- Circuit-breakers for sustained Kafka publish latency / queue growth

The SMPP window is the core throughput limiter; explicit guardrails keep latency and
memory bounded under prolonged downstream degradation.

`ThrottleSMSPerSec` on a campaign is an *additional* constraint on top of the
natural back-pressure, for cases where the operator wants to limit a specific
campaign's impact on shared SMSC resources.

## Failure Modes

| Failure | Impact | Recovery |
|---------|--------|----------|
| Card Worker crashes | Kafka rebalances partitions to surviving workers | Automatic; in-flight cards re-processed (at-least-once). Duplicate activations may burn extra counters but are usually tolerated by SIM counter windows |
| SMS Sender crashes | Kafka rebalances; unsent messages re-consumed | Automatic; correlation recovers via Redis cache first, PostgreSQL fallback by `smpp_message_id` |
| SMPP connection drops | Pool capacity reduced; in-flight submits may timeout | Auto-reconnect with exponential backoff; fail fast in-flight requests and retry through card-events |
| Redis down | Hot-state reads/writes fail; throughput drops sharply | Degraded mode via PostgreSQL fallback for essential state only; strict rate caps until Redis recovers |
| PostgreSQL down | API writes unavailable; durable fallback lookup unavailable | Keep sending only if required state is in Redis + Kafka; buffer log writes to Kafka and apply backpressure to avoid unbounded drift |
| Kafka broker down | All processing stops | Kafka cluster redundancy (replication factor 3) |

## Observability

### Key Metrics (Prometheus)

```
ota_sms_submitted_total{campaign_id, status}          -- counter
ota_sms_submit_duration_seconds{quantile}             -- histogram
ota_smpp_window_utilization{connection_id}            -- gauge (0.0-1.0)
ota_smpp_connections_active                           -- gauge
ota_kafka_consumer_lag{topic, partition, group}       -- gauge
ota_card_state_transitions_total{from, to}            -- counter
ota_campaign_cards_active{campaign_id}                -- gauge
ota_redis_ops_total{operation}                        -- counter
ota_message_log_batch_size{quantile}                  -- histogram
```

### Alerts

- `smpp_window_utilization > 0.9` for 5 minutes -- approaching SMPP capacity
- `kafka_consumer_lag > 10000` for 2 minutes -- consumers falling behind
- `smpp_connections_active < expected` -- connection pool degraded
- `card_state_transitions{to="failed"}` rate spike -- potential SMSC issue
