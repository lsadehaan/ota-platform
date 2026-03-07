# OTA Platform - Implementation Plan

Production OTA (Over-The-Air) SIM management platform built with Golang, Kafka, PostgreSQL, and a Next.js web UI. The existing Java MessageServer serves as a proven reference for the GSM 03.48 secure channel implementation only — its architecture (in-memory state, HTTP-bridged transport, no UI, no campaign management) is not carried forward.

---

## Table of Contents

1. [Architecture](#architecture)
2. [Web UI](#web-ui)
3. [Database Schema](#database-schema)
4. [Kafka Topics & Message Schemas](#kafka-topics--message-schemas)
5. [GSM 03.48 Secure Channel Implementation](#gsm-0348-secure-channel-implementation)
6. [SMS Framing & Concatenation](#sms-framing--concatenation)
7. [SMPP Configuration](#smpp-configuration)
8. [Project Structure](#project-structure)
9. [Implementation Phases & Time Estimate](#implementation-phases--time-estimate)
10. [Testing Strategy](#testing-strategy)
11. [Reference Projects](#reference-projects)
12. [Infrastructure (Docker Compose)](#infrastructure-docker-compose)
13. [Go Dependencies](#go-dependencies)

---

## Architecture

```
┌──────────────────┐
│    Web UI         │
│  (Next.js/React)  │
│                   │
│  Campaigns        │
│  Card Inventory   │
│  Monitoring       │
│  CAP Management   │
└────────┬──────────┘
         │ HTTP/REST + WebSocket (live updates)
         ▼
┌─────────────────┐      ┌──────────────┐      ┌─────────────┐      ┌──────────┐
│   OTA Manager    │      │  OTA Worker  │      │ SMS Sender  │      │   SMSC   │
│   (Gin HTTP)     │─────▶│  (Consumer)  │─────▶│ (Consumer)  │─────▶│  (SMPP)  │
│                  │      │              │      │             │      │          │
│  REST API        │      │ Builds 03.48 │      │ SMPP Submit │      │          │
│  WebSocket hub   │      │ packets      │      │             │◀─────│  DLR/MO  │
│  File uploads    │      │              │◀─────│ DLR status  │      │          │
└────────┬─────────┘      └──────┬───────┘      └─────────────┘      └──────────┘
         │                       │
         │                       │
         ▼                       ▼
    ┌──────────┐           ┌──────────┐
    │ Postgres │◀──────────│  Kafka   │
    │          │           │          │
    │ cards    │           │ send-sms │
    │ profiles │           │ sms-dlr  │
    │ campaigns│           │ sms-mo   │
    │ counters │           │          │
    │ cap_files│           │          │
    │ scripts  │           │          │
    │ audit_log│           │          │
    └──────────┘           └──────────┘
```

### Design Principles

- **Operator-facing UI**: A full web application for campaign management, card inventory, monitoring, and CAP file deployment. Not an API-only system — operators interact through the browser.
- **Modularity**: OTA logic (security, scripting, campaign management) is fully decoupled from SMS transport. The SMS Sender knows nothing about 03.48 — it just submits binary payloads via SMPP.
- **Security isolation**: All cryptographic key material stays in the OTA Manager/Worker, which is the only service with DB access. Keys never transit Kafka or reach the UI (the UI sees key metadata like algorithm type and keyset ID, never raw key bytes).
- **PoR from day one**: The SIM's response (Proof of Receipt) is essential for command chaining, error detection, and reading SIM data. This requires a third Kafka topic (`sms-mo`) and SMPP transceiver mode.
- **Campaign-based**: Batch operations across thousands of cards, with per-card progress tracking, retry logic, and ordered command sequences.
- **Direct SMPP**: Full control over PDU-level parameters (PID, DCS, ESM class) and enables receiving MO SMS directly.
- **Real-time feedback**: WebSocket connection from UI to OTA Manager pushes campaign progress, delivery events, and error notifications live.

### Kafka Topics

| Topic | Direction | Purpose | Partition Key |
|-------|-----------|---------|---------------|
| `send-sms` | OTA Worker → SMS Sender | Secured PDUs to transmit | `msisdn` |
| `sms-dlr` | SMS Sender → OTA Worker | Delivery reports (DELIVRD/FAILED) | `msg_id` |
| `sms-mo` | SMS Sender → OTA Worker | Mobile-originated SMS (PoR responses from SIM) | `msisdn` |

Use at least 3 partitions per topic for parallelism. Partition by MSISDN for `send-sms` and `sms-mo` to ensure per-card ordering.

---

## Web UI

### Technology Stack

- **Next.js 14+** (App Router) — React framework with server components, API routes, and SSR
- **shadcn/ui + Tailwind CSS** — component library with consistent design system
- **TanStack Query** — data fetching, caching, and real-time invalidation
- **TanStack Table** — sortable, filterable, paginated data tables for card inventory and campaign lists
- **Recharts** — dashboard charts and KPI visualizations
- **WebSocket** (native or socket.io) — real-time campaign progress and event streaming
- **React Hook Form + Zod** — form validation for campaign creation, card import, profile configuration

### Page Structure & Features

#### 1. Dashboard (`/`)

The main landing page. At-a-glance operational overview.

**KPI Cards (top row):**
- Total cards in inventory (with trend)
- Active campaigns (currently running)
- SMS sent today / this week / this month
- Overall delivery success rate (%)
- Failed campaigns requiring attention (alert badge)
- Average campaign completion time

**Charts:**
- Campaign volume over time (line chart, last 30 days — started, completed, failed)
- SMS throughput (bar chart, messages/hour over last 24h)
- Delivery success rate over time (line chart)
- Top errors breakdown (pie/donut chart — counter replay, TAR unknown, delivery failed, timeout)

**Activity Feed (right sidebar or bottom):**
- Live stream of recent events via WebSocket: "Campaign 'IMSI_Update_Batch_3' completed — 4,892/5,000 cards succeeded", "Card 8955711001338... failed at step 2: counter replay error", etc.
- Filterable by severity (info, warning, error)

#### 2. Campaign Management (`/campaigns`)

##### Campaign List (`/campaigns`)
- Sortable, filterable table: name, status (pending/running/paused/completed/failed), progress bar (% cards completed), created date, total cards, success/fail counts
- Status filter tabs: All | Running | Pending | Completed | Failed
- Search by campaign name
- Bulk actions: pause, resume, abort selected campaigns
- "New Campaign" button (prominent, top-right)

##### Campaign Detail (`/campaigns/:id`)
- **Header**: campaign name, status badge, created/updated timestamps, overall progress bar
- **Summary stats**: total cards, pending, in-progress, succeeded, failed, skipped
- **Per-card table**: ICCID, MSISDN, current step (e.g., "3/5"), status, last error, retry count, last updated. Filterable by status. Click row to see full message log for that card.
- **Command sequence**: ordered list of campaign commands showing TAR, script description, expected response flag
- **Timeline/log**: chronological event log — "Card X: step 1 sent", "Card X: DLR DELIVRD", "Card X: PoR received (status 0x00)", "Card X: step 2 sent", etc.
- **Actions**: Pause, Resume, Abort, Retry Failed Cards
- **Live updates**: progress bar, per-card statuses, and event log update in real-time via WebSocket

##### New Campaign Wizard (`/campaigns/new`)

Multi-step form:

**Step 1 — Campaign Type:**
- **Applet Load (CAP)**: Load a CAP file onto target cards (see CAP Management below)
- **Applet Install**: Install a previously loaded applet
- **Applet Delete**: Delete an applet by AID
- **Script Execution**: Run a custom APDU script (file upload or paste hex)
- **File Update (RFM)**: Update specific files on the SIM (future — for now, handled via script execution)

**Step 2 — Target Selection:**
- Select cards by:
  - Profile (dropdown — all cards of a profile)
  - Card group (custom groups, see Card Inventory)
  - ICCID range (start/end)
  - MSISDN range (start/end)
  - IMSI range (start/end)
  - CSV upload (list of ICCIDs or MSISDNs)
  - Manual selection from card inventory table (with search/filter)
- Preview: show count and sample of selected cards
- Validation: warn if any selected cards don't have the required TAR/application on their profile

**Step 3 — Command Configuration:**

*For Applet Load (CAP):*
- Select uploaded CAP file (from CAP library, see below)
- Auto-detected AID from CAP header (shown, editable)
- Max block size (default 0x5A, configurable)
- Concatenation limit (default from profile, overridable)

*For Applet Install:*
- Load file AID (from CAP library or manual hex input)
- Module AID
- Application AID (instance AID)
- Privilege byte (default 0x00, with helper dropdown: "Default", "Security Domain", "DAP Verification", etc.)
- STK parameters:
  - Max menu items (number input)
  - Menu ID positions (hex pairs)
  - Access domain (default 01FF)
  - Priority level
  - Max timers
  - Max menu entry length
  - Max channels
- Install parameters (hex, optional)
- Install token (hex, optional)

*For Applet Delete:*
- AID to delete (from known applets dropdown or manual hex)
- Delete related objects checkbox

*For Script Execution:*
- Upload script file (.hex, .txt, .apdu) or paste hex content in a textarea
- Each line = one APDU command
- TAR selection (which application on the card to target)
- Option to request response (PoR) per command or only for the last command

**Step 4 — Execution Settings:**
- Retry policy: max retries per card (default 3), retry delay (seconds)
- Throttling: max SMS per second (to avoid SMSC overload)
- Scheduling: start immediately, or schedule for a specific date/time
- PoR handling: require PoR for all commands / last command only / none
- Concatenation override: max SMS parts per command (bounded by profile max)

**Step 5 — Review & Launch:**
- Summary of all settings
- Estimated SMS count (total commands × cards × avg SMS per command)
- "Create Campaign" (saves as pending) or "Create & Start" (immediately begins)

#### 3. Card Inventory (`/cards`)

##### Card List (`/cards`)
- Paginated data table (support for 100K+ cards): ICCID, IMSI, MSISDN, profile name, status, last OTA activity date
- **Search**: instant search across ICCID, IMSI, MSISDN (debounced, server-side)
- **Filters**: by profile, by card group, by status (active/inactive/blocked), by last activity date range
- **Bulk actions**: assign to group, change profile, export selection as CSV
- **Import**: "Import Cards" button — CSV upload with column mapping (ICCID, IMSI, MSISDN, profile, enc_key, auth_key)
  - Preview/validation step before import
  - Duplicate detection (existing ICCIDs highlighted)
  - Progress bar for large imports

##### Card Detail (`/cards/:id`)
- **Identity**: ICCID, IMSI, MSISDN, profile link, card groups
- **Security** (metadata only, never raw keys): algorithm type, keyset ID, key status (loaded/not loaded)
- **Counters**: table of all TAR counters for this card (application name, TAR hex, current counter value)
- **Campaign history**: all campaigns this card has participated in, with status and completion date
- **Message log**: full chronological log of all MT and MO messages for this card, with timestamps, hex payloads (expandable), delivery status, PoR status code and response data
- **Actions**: "Send Test Command" (ad-hoc single-card OTA command for debugging), "Reset Counter" (with confirmation), "Block Card" (prevents inclusion in future campaigns)

##### Card Groups (`/cards/groups`)
- Create/edit/delete named groups (e.g., "Batch 2024-Q3", "Pilot Test Cards", "Region North")
- Assign cards to groups via bulk selection from card list or CSV upload
- Groups are used as campaign targets in the campaign wizard

#### 4. Profile Management (`/profiles`)

##### Profile List (`/profiles`)
- Table: name, card count (how many cards use this profile), application count, max concat, created date
- Search by name

##### Profile Detail (`/profiles/:id`)
- **General**: name, max concat SMS, buffer size, PID, DCS, security bytes type
- **Applications (TARs)**: editable table of applications on this profile
  - Each row: name, TAR (hex), KIc algo/mode/keyset, KID algo/mode/keyset, SPI1 settings (cert mode, ciphered, counter mode), SPI2 settings (PoR mode, protocol, ciphered, cert mode)
  - Add/edit/remove applications
  - Decoded SPI/KIc/KID bytes shown alongside the config (e.g., "SPI1 = 0x16 → CC + Ciphered + Counter Replay Check")
- **Cards**: paginated list of all cards assigned to this profile

##### New/Edit Profile
- Form with all profile fields
- Application sub-form with dropdowns for algorithm enums (not raw hex — user picks "3DES-CBC 2 Keys" from a dropdown, system computes the KIc byte)

#### 5. CAP File Library (`/caps`)

Central repository of uploaded CAP files for applet management campaigns.

##### CAP List (`/caps`)
- Table: filename, AID (auto-extracted), upload date, file size, uploaded by, usage count (how many campaigns used this CAP)
- Upload button with drag-and-drop zone

##### CAP Detail (`/caps/:id`)
- **Metadata**: filename, AID, file size, SHA-256 hash (for integrity verification)
- **Parsed structure**: list of sections found in the CAP (header, directory, import, applet, class, method, staticfield, export, constantpool, reflocation) with sizes
- **Load file preview**: hex dump of the assembled load file (all sections concatenated in correct order)
- **APDU preview**: the INSTALL [for LOAD] APDU and load block APDUs that would be generated, with configurable max block size
- **Usage history**: campaigns that used this CAP file

#### 6. Script Library (`/scripts`)

Repository of reusable APDU scripts for file update campaigns and custom operations.

##### Script List (`/scripts`)
- Table: name, description, target TAR, command count, created/modified date
- Upload or create new

##### Script Editor (`/scripts/:id` or `/scripts/new`)
- **Name and description** fields
- **Target TAR** selector (from known applications across profiles)
- **APDU editor**: syntax-highlighted text editor (Monaco/CodeMirror) for hex APDU commands
  - One command per line
  - Line numbers
  - Inline validation (warn on odd-length hex, highlight APDU class/ins/p1/p2/lc structure)
  - Comment lines (starting with `#` or `//`) for documentation
- **Dry-run preview**: shows the 03.48-wrapped output for a sample card (select card from dropdown), including concatenation split if applicable
- **Import from file**: upload `.hex`, `.txt`, `.apdu` files

#### 7. Monitoring & Logs (`/monitoring`)

##### System Health (`/monitoring/health`)
- Service status indicators: OTA Manager (up/down), OTA Worker (up/down), SMS Sender (up/down), Kafka (broker count, partition health), PostgreSQL (connection pool usage), SMSC (SMPP bind status)
- Kafka consumer lag per topic (send-sms, sms-dlr, sms-mo) — bar chart with alert thresholds
- SMPP metrics: submit/sec, deliver/sec, bind status, error rate
- System-level: CPU, memory, disk for each service (if available via Prometheus)

##### Message Explorer (`/monitoring/messages`)
- Searchable audit log of all OTA messages (MT and MO)
- Filters: direction (MT/MO), date range, MSISDN, ICCID, campaign, status, has-error
- Each row expandable to show: raw payload hex, secured payload hex, SMPP message ID, DLR status, PoR status code, decoded PoR data
- Export filtered results as CSV

##### Error Dashboard (`/monitoring/errors`)
- Aggregated error view: group errors by type (counter replay, TAR unknown, DLR FAILED, PoR timeout, SMPP error, etc.)
- Drill-down: click an error type to see all affected cards/campaigns
- Error trend chart (errors per hour over last 7 days)
- Alert configuration: set thresholds for error rates that trigger notifications

#### 8. Settings (`/settings`)

- **SMPP Configuration**: SMSC host/port, system ID, password, source address, TON/NPI, throttle limits, enquire link interval. Test connection button.
- **Kafka Configuration**: broker addresses, topic names, consumer group IDs, partition counts
- **Database**: connection info (read-only display), migration status
- **Default Campaign Settings**: default retry count, default throttle rate, default PoR mode
- **User Management** (v2): users, roles (admin, operator, viewer), audit log of user actions
- **Notifications** (v2): webhook/email configuration for campaign completion, error threshold alerts

### UI Data Flow

```
Browser (Next.js)
    │
    ├── REST calls ──────────▶ OTA Manager API (Gin)
    │     GET /api/v1/campaigns          ← paginated lists, filters
    │     POST /api/v1/campaigns         ← create campaign
    │     POST /api/v1/caps/upload       ← CAP file upload (multipart)
    │     GET /api/v1/cards?q=8955...    ← search
    │     GET /api/v1/dashboard/kpis     ← aggregated stats
    │
    └── WebSocket ───────────▶ OTA Manager WS Hub
          /ws/campaigns/:id              ← per-card progress events
          /ws/dashboard                  ← global activity feed
          /ws/monitoring                 ← system health updates
```

The OTA Manager API serves both the UI and any external integrations. The WebSocket hub subscribes to Kafka consumer events internally and fans out to connected UI clients. Campaign progress updates are pushed as they happen — the UI never needs to poll.

### Additional DB Tables for UI Features

```sql
-- CAP file storage
CREATE TABLE cap_files (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    filename        TEXT NOT NULL,
    aid             TEXT,                    -- auto-extracted from CAP header
    file_data       BYTEA NOT NULL,          -- raw CAP file bytes
    file_size       INT NOT NULL,
    sha256_hash     TEXT NOT NULL,
    load_file_hex   TEXT,                    -- pre-assembled load file (cached)
    sections        JSONB,                   -- parsed section names and sizes
    uploaded_by     TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Reusable APDU scripts
CREATE TABLE scripts (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name            TEXT NOT NULL,
    description     TEXT,
    target_tar      TEXT,                    -- suggested TAR (informational)
    commands        TEXT NOT NULL,            -- newline-separated hex APDUs
    command_count   INT NOT NULL DEFAULT 0,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Card groups for targeting
CREATE TABLE card_groups (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name            TEXT NOT NULL UNIQUE,
    description     TEXT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE card_group_members (
    card_group_id   UUID NOT NULL REFERENCES card_groups(id) ON DELETE CASCADE,
    card_id         UUID NOT NULL REFERENCES cards(id) ON DELETE CASCADE,
    PRIMARY KEY (card_group_id, card_id)
);

-- Extend campaigns table with scheduling and throttling
-- (add columns to existing campaigns table)
ALTER TABLE campaigns ADD COLUMN campaign_type TEXT NOT NULL DEFAULT 'script'
    CHECK (campaign_type IN ('cap_load', 'applet_install', 'applet_delete', 'script'));
ALTER TABLE campaigns ADD COLUMN cap_file_id UUID REFERENCES cap_files(id);
ALTER TABLE campaigns ADD COLUMN script_id UUID REFERENCES scripts(id);
ALTER TABLE campaigns ADD COLUMN scheduled_at TIMESTAMPTZ;
ALTER TABLE campaigns ADD COLUMN max_retries INT NOT NULL DEFAULT 3;
ALTER TABLE campaigns ADD COLUMN throttle_sms_per_sec INT;
ALTER TABLE campaigns ADD COLUMN started_at TIMESTAMPTZ;
ALTER TABLE campaigns ADD COLUMN completed_at TIMESTAMPTZ;
ALTER TABLE campaigns ADD COLUMN created_by TEXT;

-- Dashboard KPI materialized view (refreshed periodically or on-demand)
CREATE MATERIALIZED VIEW dashboard_kpis AS
SELECT
    (SELECT COUNT(*) FROM cards) AS total_cards,
    (SELECT COUNT(*) FROM campaigns WHERE status = 'running') AS active_campaigns,
    (SELECT COUNT(*) FROM message_log WHERE direction = 'MT' AND created_at > now() - interval '24 hours') AS sms_sent_24h,
    (SELECT COUNT(*) FROM message_log WHERE direction = 'MT' AND created_at > now() - interval '7 days') AS sms_sent_7d,
    (SELECT ROUND(
        COUNT(*) FILTER (WHERE dlr_status = 'DELIVRD')::numeric /
        NULLIF(COUNT(*) FILTER (WHERE dlr_status IS NOT NULL), 0) * 100, 1
    ) FROM message_log WHERE direction = 'MT') AS delivery_success_pct,
    (SELECT COUNT(*) FROM campaigns WHERE status = 'failed') AS failed_campaigns;
```

---

## Database Schema

### Design Decisions

- **Counters are per-card-per-TAR.** Each TAR (application) on each SIM card has its own independent replay counter. Sharing counters across cards or across TARs within a card would cause the SIM to reject commands with a counter replay error.
- **Key values vs algorithm config are separated.** The actual key bytes (`enc_key`, `auth_key`) are per-card. The algorithm configuration (DES vs 3DES, CBC mode, keyset ID, certification mode) is per-application on the profile. This matches how SIM card vendors provision cards: all cards of a profile share the same algorithm config, but each card has unique key material.
- **Profiles fully model the SPI/KIC/KID configuration.** The existing Java system hardcodes these in `SecurityLayer.createProfiles()`. The new system makes them database-driven and API-managed.

```sql
-- Card profiles define security algorithm configurations
CREATE TABLE profiles (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name            TEXT NOT NULL UNIQUE,  -- e.g. "SEGAM (MORPHO)", "WORKZ"

    -- SMS framing
    max_concat_sms  INT NOT NULL DEFAULT 7,
    buffer_size     INT NOT NULL DEFAULT 180,   -- max TP-UD size per SMS part
    pid             SMALLINT NOT NULL DEFAULT 0,
    dcs             SMALLINT NOT NULL DEFAULT 0,

    -- Security bytes type: 'WITH_LENGTHS_AND_UDHL' or 'WITH_LENGTHS'
    security_bytes_type TEXT NOT NULL DEFAULT 'WITH_LENGTHS_AND_UDHL',

    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Applications (TARs) per profile — defines the security algorithm config
CREATE TABLE applications (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    profile_id      UUID NOT NULL REFERENCES profiles(id),
    name            TEXT NOT NULL,            -- e.g. "SFM", "USIM", "CardManager"
    tar             BYTEA NOT NULL,           -- 3 bytes, e.g. x'B00010' or x'000000'

    -- KIC: ciphering algorithm config
    kic_algo        TEXT NOT NULL DEFAULT 'DES',             -- 'DES' or 'AES'
    kic_mode        TEXT NOT NULL DEFAULT 'TRIPLE_DES_CBC_2_KEYS', -- cipher mode
    kic_keyset_id   SMALLINT NOT NULL DEFAULT 1,

    -- KID: authentication algorithm config
    kid_algo        TEXT NOT NULL DEFAULT 'DES',
    kid_mode        TEXT NOT NULL DEFAULT 'TRIPLE_DES_CBC_2_KEYS', -- cert algo mode
    kid_keyset_id   SMALLINT NOT NULL DEFAULT 1,

    -- SPI command byte
    certification_mode TEXT NOT NULL DEFAULT 'CC',  -- 'NO_SECURITY', 'RC', 'CC'
    ciphered        BOOLEAN NOT NULL DEFAULT true,
    counter_mode    TEXT NOT NULL DEFAULT 'COUNTER_REPLAY_OR_CHECK',

    -- SPI response byte
    por_mode        TEXT NOT NULL DEFAULT 'REPLY_ALWAYS',  -- 'NO_REPLY', 'REPLY_ALWAYS', etc.
    por_protocol    TEXT NOT NULL DEFAULT 'SMS_SUBMIT',
    por_ciphered    BOOLEAN NOT NULL DEFAULT false,
    por_cert_mode   TEXT NOT NULL DEFAULT 'NO_SECURITY',

    UNIQUE(profile_id, tar)
);

-- SIM cards
CREATE TABLE cards (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    iccid           TEXT NOT NULL UNIQUE,
    imsi            TEXT NOT NULL UNIQUE,
    msisdn          TEXT NOT NULL UNIQUE,
    profile_id      UUID NOT NULL REFERENCES profiles(id),

    -- Per-card key material (stored encrypted at rest via pgcrypto or app-level)
    enc_key         BYTEA NOT NULL,   -- KIC key value (16 bytes for 3DES-2key)
    auth_key        BYTEA NOT NULL,   -- KID key value (16 bytes for 3DES-2key)
    kek             BYTEA,            -- optional key encryption key

    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Counter is PER CARD PER TAR (application)
-- This is critical: each TAR on each card has an independent counter
CREATE TABLE card_counters (
    card_id         UUID NOT NULL REFERENCES cards(id),
    application_id  UUID NOT NULL REFERENCES applications(id),
    counter_value   BIGINT NOT NULL DEFAULT 0,  -- 5-byte counter (hex "0000000000")

    PRIMARY KEY (card_id, application_id)
);

-- Campaigns: batch OTA operations across many cards
CREATE TABLE campaigns (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name            TEXT NOT NULL,
    status          TEXT NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending','running','paused','completed','failed')),
    max_concat_override INT,  -- override profile max_concat_sms, must be <= profile value
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Ordered sequence of commands in a campaign
CREATE TABLE campaign_commands (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id     UUID NOT NULL REFERENCES campaigns(id),
    sequence        INT NOT NULL,
    application_id  UUID NOT NULL REFERENCES applications(id), -- which TAR to use
    script          BYTEA NOT NULL,     -- raw APDU hex (the user data before 03.48 wrapping)
    expect_response BOOLEAN NOT NULL DEFAULT true,

    UNIQUE(campaign_id, sequence)
);

-- Per-card progress within a campaign
CREATE TABLE campaign_cards (
    campaign_id     UUID NOT NULL REFERENCES campaigns(id),
    card_id         UUID NOT NULL REFERENCES cards(id),
    current_step    INT NOT NULL DEFAULT 0,
    status          TEXT NOT NULL DEFAULT 'pending'
                    CHECK (status IN ('pending','in_progress','success','failed','skipped')),
    retry_count     INT NOT NULL DEFAULT 0,
    last_error      TEXT,
    last_msg_id     UUID,  -- tracks the most recently sent message for DLR correlation
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now(),

    PRIMARY KEY (campaign_id, card_id)
);

-- Audit log of all sent/received messages
CREATE TABLE message_log (
    id              UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    campaign_id     UUID REFERENCES campaigns(id),
    card_id         UUID NOT NULL REFERENCES cards(id),
    direction       TEXT NOT NULL CHECK (direction IN ('MT','MO')),
    raw_payload     BYTEA NOT NULL,
    secured_payload BYTEA,
    status          TEXT NOT NULL DEFAULT 'created',
    smpp_message_id TEXT,          -- from submit_sm_resp
    dlr_status      TEXT,          -- from deliver_sm DLR
    por_status_code SMALLINT,      -- from 03.48 response packet status byte
    por_data        BYTEA,         -- decrypted response data
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX idx_message_log_campaign ON message_log(campaign_id, card_id);
CREATE INDEX idx_message_log_smpp ON message_log(smpp_message_id);
```

---

## Kafka Topics & Message Schemas

### `send-sms` (OTA Worker → SMS Sender)

```json
{
  "msg_id": "uuid",
  "campaign_id": "uuid",
  "card_id": "uuid",
  "msisdn": "+93771234567",
  "ton": 1,
  "npi": 1,
  "data_coding": 4,
  "protocol_id": 127,
  "esm_class": 64,
  "parts": [
    {
      "sequence": 1,
      "total": 3,
      "ref_num": 42,
      "payload": "027000..."
    }
  ]
}
```

SMS-level field reference (getting these wrong means the SIM ignores the message):

| Field | Value | Why |
|-------|-------|-----|
| `data_coding` | `0x04` (8-bit) or `0xF6` (class 2, 8-bit) | OTA SMS is binary. Class 2 = deliver to SIM. Use `0xF6` for SIM-targeted OTA. |
| `protocol_id` | `0x7F` (127) | PID for SIM Data Download (ETSI TS 31.115). Without this, the SIM OS won't route the SMS to the card applet. |
| `esm_class` | `0x40` (64) | UDHI bit set — tells the SMSC/handset that the TP-UD starts with a User Data Header. |

### `sms-dlr` (SMS Sender → OTA Worker)

```json
{
  "msg_id": "uuid",
  "smpp_message_id": "string",
  "status": "DELIVRD",
  "error_code": 0,
  "timestamp": "2026-03-06T12:00:00Z"
}
```

### `sms-mo` (SMS Sender → OTA Worker)

```json
{
  "source_msisdn": "+93771234567",
  "dest_msisdn": "357",
  "payload_hex": "0703010201710002...",
  "timestamp": "2026-03-06T12:00:05Z"
}
```

---

## GSM 03.48 Secure Channel Implementation

This is the most critical and highest-risk component. The existing Java code uses the `ru.tapublog.lib.gsm0348` library. In Go, we implement this from scratch, validated against the Java library's output using golden test vectors.

### Packet Structure (ETSI TS 102 225 / GSM 03.48)

#### Command Packet (MT direction: server → SIM)

```
┌─────────────────────────────────────────────────────────┐
│ UDHI prefix: 02 70 00                                   │  ← 3 bytes (SMS framing, not part of 03.48)
├─────────────────────────────────────────────────────────┤
│ CPL (Command Packet Length)         │  2 bytes           │
├─────────────────────────────────────────────────────────┤
│ CHL (Command Header Length)         │  1 byte            │
├─────────────────────────────────────────────────────────┤
│ SPI (Security Parameter Indicator)  │  2 bytes           │
│   SPI1: command security config                         │
│   SPI2: response (PoR) config                           │
├─────────────────────────────────────────────────────────┤
│ KIc (Key Identifier for ciphering)  │  1 byte            │
├─────────────────────────────────────────────────────────┤
│ KID (Key Identifier for auth/RC/CC) │  1 byte            │
├─────────────────────────────────────────────────────────┤
│ TAR (Toolkit Application Reference) │  3 bytes           │
├─────────────────────────────────────────────────────────┤
│ CNTR (Counter)                      │  5 bytes           │
├─────────────────────────────────────────────────────────┤
│ PCNTR (Padding counter)            │  1 byte            │
├─────────────────────────────────────────────────────────┤
│ RC/CC/DS (signature/MAC)           │  4 or 8 bytes      │
│   CC = Cryptographic Checksum (MAC)                     │
│   RC = Redundancy Check (CRC)                           │
├─────────────────────────────────────────────────────────┤
│ Secured Data (encrypted if ciphered)│  variable          │
│   = padding + original APDU data                        │
└─────────────────────────────────────────────────────────┘
```

#### Response Packet (MO direction: SIM → server)

```
┌─────────────────────────────────────────────────────────┐
│ RPL (Response Packet Length)        │  2 bytes           │
├─────────────────────────────────────────────────────────┤
│ RHL (Response Header Length)        │  1 byte            │
├─────────────────────────────────────────────────────────┤
│ TAR                                 │  3 bytes           │
├─────────────────────────────────────────────────────────┤
│ CNTR                                │  5 bytes           │
├─────────────────────────────────────────────────────────┤
│ PCNTR                               │  1 byte            │
├─────────────────────────────────────────────────────────┤
│ Status Code                         │  1 byte            │
│   0x00 = OK                                             │
│   0x01 = RC/CC/DS failed                                │
│   0x02 = Counter too low                                │
│   0x09 = TAR unknown                                    │
├─────────────────────────────────────────────────────────┤
│ CC/RC/DS (optional)                │  variable           │
├─────────────────────────────────────────────────────────┤
│ Response Data                       │  variable          │
└─────────────────────────────────────────────────────────┘
```

Response matching: the OTA Worker matches incoming PoR to the original command by comparing the CNTR field in the response header against the counter that was used when sending. This is how the existing Java `OtaSession.counterToMessages` map works.

#### SPI Byte Encoding

**SPI1 (Command Security):**
```
Bits 1-2: Certification mode
  00 = No security
  01 = Redundancy Check (RC) — CRC32
  10 = Cryptographic Checksum (CC) — DES MAC
  11 = Digital Signature (DS)

Bit 3: Ciphering
  0 = No ciphering
  1 = Ciphered

Bits 4-5: Counter mode
  00 = No counter
  01 = Counter, no replay check
  10 = Counter available, replay/check
  11 = Counter available, replay/check
```

**SPI2 (Response/PoR):**
```
Bits 1-2: PoR mode
  00 = No PoR
  01 = PoR required
  10 = PoR only on error
  11 = Reserved

Bits 3-4: PoR certificate mode
  (same encoding as SPI1 bits 1-2)

Bit 5: PoR ciphering
  0/1

Bits 6-7: PoR protocol
  01 = SMS-DELIVER-REPORT
  10 = SMS-SUBMIT
```

#### KIc Byte Encoding

```
Bits 1-2: Algorithm implementation
  00 = Algorithm known by both entities
  01 = DES
  10 = AES
  11 = Proprietary

Bits 3-4: Ciphering mode
  00 = DES-CBC
  01 = 3DES-CBC 2 keys
  10 = 3DES-CBC 3 keys
  11 = AES-CBC (if algo=AES)

Bits 5-7: Key set identifier (0-7, maps to keyset ID)
```

#### KID Byte Encoding

```
Same structure as KIc but bits 3-4 are certification algo mode:
  00 = DES-CBC
  01 = 3DES-CBC 2 keys
  10 = 3DES-CBC 3 keys
  11 = Reserved
```

### Go Implementation: `pkg/gsm0348/builder.go`

```go
package gsm0348

import (
    "crypto/cipher"
    "crypto/des"
    "encoding/binary"
    "errors"
    "fmt"
)

// CertificationMode defines the authentication mechanism
type CertificationMode byte

const (
    CertNone CertificationMode = 0x00
    CertRC   CertificationMode = 0x01 // Redundancy Check
    CertCC   CertificationMode = 0x02 // Cryptographic Checksum (DES MAC)
    CertDS   CertificationMode = 0x03 // Digital Signature
)

// CounterMode defines how the replay counter is used
type CounterMode byte

const (
    CounterNone        CounterMode = 0x00
    CounterNoReplay    CounterMode = 0x01
    CounterReplayCheck CounterMode = 0x02
)

// PoRMode defines Proof of Receipt behavior
type PoRMode byte

const (
    PoRNone       PoRMode = 0x00
    PoRAlways     PoRMode = 0x01
    PoROnError    PoRMode = 0x02
)

// CipherMode defines the encryption algorithm variant
type CipherMode byte

const (
    CipherDES_CBC        CipherMode = 0x00
    Cipher3DES_CBC_2Keys CipherMode = 0x01
    Cipher3DES_CBC_3Keys CipherMode = 0x02
    CipherAES_CBC        CipherMode = 0x03
)

// SecurityProfile holds all 03.48 config for building a command packet
type SecurityProfile struct {
    // SPI1 fields
    CertMode    CertificationMode
    Ciphered    bool
    CounterMode CounterMode

    // SPI2 fields
    PoRMode     PoRMode
    PoRCertMode CertificationMode
    PoRCiphered bool
    PoRProtocol byte // 0x01 = SMS-DELIVER-REPORT, 0x02 = SMS-SUBMIT

    // KIc
    KIcAlgo     byte       // 0=known, 1=DES, 2=AES
    KIcMode     CipherMode
    KIcKeysetID byte       // 0-7

    // KID
    KIDAlgo     byte
    KIDMode     CipherMode
    KIDKeysetID byte

    // Framing
    SecurityBytesWithLengthsAndUDHL bool // true = add length bytes + UDHL
}

// CommandPacketInput contains per-message parameters
type CommandPacketInput struct {
    TAR          [3]byte  // Toolkit Application Reference
    Counter      [5]byte  // 5-byte replay counter
    CipheringKey []byte   // KIc key value (8 or 16 bytes)
    SigningKey    []byte   // KID key value (8 or 16 bytes)
    UserData     []byte   // raw APDU command(s)
}

// BuildCommandPacket creates a GSM 03.48 secured command packet
func (sp *SecurityProfile) BuildCommandPacket(input *CommandPacketInput) ([]byte, error) {
    // 1. Encode SPI bytes
    spi1 := sp.encodeSPI1()
    spi2 := sp.encodeSPI2()

    // 2. Encode KIc and KID bytes
    kicByte := sp.encodeKIc()
    kidByte := sp.encodeKID()

    // 3. Determine signature length
    sigLen := sp.signatureLength()

    // 4. Build cleartext header (everything after CHL up to and including PCNTR, before RC/CC/DS)
    //    SPI(2) + KIc(1) + KID(1) + TAR(3) + CNTR(5) + PCNTR(1) = 13 bytes
    //    CHL = 13 + sigLen
    chl := byte(13 + sigLen)

    // 5. Pad user data for block cipher (8-byte blocks for DES)
    paddedData, pcntr := padData(input.UserData, 8)

    // 6. Build the data that gets signed:
    //    For CC: MAC is computed over (header_without_sig || padded_data)
    //    Header fields: SPI(2) + KIc(1) + KID(1) + TAR(3) + CNTR(5) + PCNTR(1) = 13 bytes
    headerForSig := make([]byte, 0, 13)
    headerForSig = append(headerForSig, spi1, spi2)
    headerForSig = append(headerForSig, kicByte)
    headerForSig = append(headerForSig, kidByte)
    headerForSig = append(headerForSig, input.TAR[:]...)
    headerForSig = append(headerForSig, input.Counter[:]...)
    headerForSig = append(headerForSig, pcntr)

    // 7. Compute CC/RC/DS
    var signature []byte
    switch sp.CertMode {
    case CertCC:
        mac, err := computeMAC(sp.KIDMode, input.SigningKey, headerForSig, paddedData)
        if err != nil {
            return nil, fmt.Errorf("MAC computation failed: %w", err)
        }
        signature = mac
    case CertRC:
        signature = computeCRC(headerForSig, paddedData, sigLen)
    case CertNone:
        signature = nil
    default:
        return nil, errors.New("unsupported certification mode")
    }

    // 8. Encrypt (signature || padded_data) if ciphered
    var securedPayload []byte
    dataToEncrypt := append(signature, paddedData...)

    if sp.Ciphered {
        encrypted, err := encryptData(sp.KIcMode, input.CipheringKey, input.Counter[:], dataToEncrypt)
        if err != nil {
            return nil, fmt.Errorf("encryption failed: %w", err)
        }
        securedPayload = encrypted
    } else {
        securedPayload = dataToEncrypt
    }

    // 9. Assemble full command packet
    //    CHL(1) + SPI(2) + KIc(1) + KID(1) + TAR(3) + CNTR(5) + PCNTR(1) + secured_payload
    packet := make([]byte, 0, 1+13+len(securedPayload))
    packet = append(packet, chl)
    packet = append(packet, spi1, spi2)
    packet = append(packet, kicByte)
    packet = append(packet, kidByte)
    packet = append(packet, input.TAR[:]...)
    packet = append(packet, input.Counter[:]...)
    packet = append(packet, pcntr)
    packet = append(packet, securedPayload...)

    // 10. Prepend CPL (Command Packet Length = total - 2 for CPL itself)
    cpl := uint16(len(packet))
    result := make([]byte, 2+len(packet))
    binary.BigEndian.PutUint16(result[0:2], cpl)
    copy(result[2:], packet)

    return result, nil
}

func (sp *SecurityProfile) encodeSPI1() byte {
    var b byte
    b |= byte(sp.CertMode) & 0x03
    if sp.Ciphered {
        b |= 0x04
    }
    b |= (byte(sp.CounterMode) & 0x03) << 3
    return b
}

func (sp *SecurityProfile) encodeSPI2() byte {
    var b byte
    b |= byte(sp.PoRMode) & 0x03
    b |= (byte(sp.PoRCertMode) & 0x03) << 2
    if sp.PoRCiphered {
        b |= 0x10
    }
    b |= (sp.PoRProtocol & 0x03) << 5
    return b
}

func (sp *SecurityProfile) encodeKIc() byte {
    var b byte
    b |= sp.KIcAlgo & 0x03
    b |= (byte(sp.KIcMode) & 0x03) << 2
    b |= (sp.KIcKeysetID & 0x07) << 4
    return b
}

func (sp *SecurityProfile) encodeKID() byte {
    var b byte
    b |= sp.KIDAlgo & 0x03
    b |= (byte(sp.KIDMode) & 0x03) << 2
    b |= (sp.KIDKeysetID & 0x07) << 4
    return b
}

func (sp *SecurityProfile) signatureLength() int {
    switch sp.CertMode {
    case CertCC:
        return 8 // DES MAC = 8 bytes for 3DES
    case CertRC:
        return 4 // CRC32 = 4 bytes
    default:
        return 0
    }
}

// padData pads to blockSize boundary, returns padded data and PCNTR (padding count)
func padData(data []byte, blockSize int) ([]byte, byte) {
    remainder := len(data) % blockSize
    if remainder == 0 {
        return data, 0
    }
    padLen := blockSize - remainder
    padded := make([]byte, len(data)+padLen)
    copy(padded, data)
    // padding bytes are 0x00
    return padded, byte(padLen)
}

// computeMAC computes DES MAC (ISO 9797-1 Algorithm 1 or 3 depending on mode)
func computeMAC(mode CipherMode, key []byte, header, data []byte) ([]byte, error) {
    // Concatenate header + data for MAC input
    macInput := append(header, data...)

    switch mode {
    case Cipher3DES_CBC_2Keys:
        // ISO 9797-1 Algorithm 3 (Retail MAC):
        // 1. Single DES CBC with K1 over all blocks
        // 2. Decrypt last block with K2
        // 3. Encrypt result with K1
        k1 := key[:8]
        k2 := key[8:16]

        // Pad to 8-byte boundary if needed
        if len(macInput)%8 != 0 {
            padLen := 8 - len(macInput)%8
            macInput = append(macInput, make([]byte, padLen)...)
        }

        // Single DES CBC with K1
        block1, err := des.NewCipher(k1)
        if err != nil {
            return nil, err
        }
        iv := make([]byte, 8)
        cbc := cipher.NewCBCEncrypter(block1, iv)
        encrypted := make([]byte, len(macInput))
        cbc.CryptBlocks(encrypted, macInput)

        // Take last 8 bytes
        lastBlock := encrypted[len(encrypted)-8:]

        // Decrypt with K2
        block2, err := des.NewCipher(k2)
        if err != nil {
            return nil, err
        }
        decrypted := make([]byte, 8)
        block2.Decrypt(decrypted, lastBlock)

        // Encrypt with K1
        mac := make([]byte, 8)
        block1.Encrypt(mac, decrypted)

        return mac, nil

    case CipherDES_CBC:
        // Simple DES CBC MAC — encrypt all, take last block
        block, err := des.NewCipher(key[:8])
        if err != nil {
            return nil, err
        }
        iv := make([]byte, 8)
        cbc := cipher.NewCBCEncrypter(block, iv)
        if len(macInput)%8 != 0 {
            padLen := 8 - len(macInput)%8
            macInput = append(macInput, make([]byte, padLen)...)
        }
        encrypted := make([]byte, len(macInput))
        cbc.CryptBlocks(encrypted, macInput)
        return encrypted[len(encrypted)-8:], nil

    default:
        return nil, fmt.Errorf("unsupported MAC mode: %d", mode)
    }
}

// encryptData encrypts using DES/3DES in CBC mode
func encryptData(mode CipherMode, key []byte, counter []byte, data []byte) ([]byte, error) {
    // IV is all zeros for 03.48
    iv := make([]byte, 8)

    var block cipher.Block
    var err error

    switch mode {
    case Cipher3DES_CBC_2Keys:
        // 3DES with 2 keys: K1|K2|K1 (16-byte key expanded to 24)
        expandedKey := make([]byte, 24)
        copy(expandedKey[:16], key[:16])
        copy(expandedKey[16:], key[:8])
        block, err = des.NewTripleDESCipher(expandedKey)
    case Cipher3DES_CBC_3Keys:
        block, err = des.NewTripleDESCipher(key[:24])
    case CipherDES_CBC:
        block, err = des.NewCipher(key[:8])
    default:
        return nil, fmt.Errorf("unsupported cipher mode: %d", mode)
    }

    if err != nil {
        return nil, err
    }

    // Ensure data is block-aligned (should already be from padData)
    if len(data)%block.BlockSize() != 0 {
        return nil, errors.New("data not aligned to block size")
    }

    cbc := cipher.NewCBCEncrypter(block, iv)
    encrypted := make([]byte, len(data))
    cbc.CryptBlocks(encrypted, data)
    return encrypted, nil
}

func computeCRC(header, data []byte, length int) []byte {
    // Simple XOR-based redundancy check per GSM 03.48
    combined := append(header, data...)
    result := make([]byte, length)
    for i, b := range combined {
        result[i%length] ^= b
    }
    return result
}
```

### Go Implementation: `pkg/gsm0348/response.go`

```go
package gsm0348

import (
    "crypto/cipher"
    "crypto/des"
    "encoding/binary"
    "errors"
    "fmt"
)

// ResponsePacket holds a parsed 03.48 response from the SIM
type ResponsePacket struct {
    TAR        [3]byte
    Counter    [5]byte
    PCNTR      byte
    StatusCode byte   // 0x00 = success, see constants below
    Signature  []byte // RC/CC/DS from response
    Data       []byte // decrypted response data (APDU responses)
}

// Response status codes (from ETSI TS 102 225)
const (
    RespOK                      = 0x00
    RespRCCCDSFailed            = 0x01
    RespCNTRLow                 = 0x02
    RespCNTRHighNoUpdate        = 0x03
    RespCNTRHighUpdated         = 0x04
    RespCNTRBlocked             = 0x05
    RespCryptError              = 0x06
    RespInsNotSupported         = 0x07
    RespCNTRIncreaseNotAllowed  = 0x08
    RespTARUnknown              = 0x09
    RespInsufficientMemory      = 0x0A
)

// ParseResponsePacket parses and optionally decrypts a 03.48 response
func (sp *SecurityProfile) ParseResponsePacket(raw []byte, cipherKey, signKey []byte) (*ResponsePacket, error) {
    if len(raw) < 2 {
        return nil, errors.New("response too short")
    }

    // RPL (Response Packet Length) — 2 bytes
    rpl := binary.BigEndian.Uint16(raw[0:2])
    if int(rpl) > len(raw)-2 {
        return nil, fmt.Errorf("RPL %d exceeds data length %d", rpl, len(raw)-2)
    }

    body := raw[2 : 2+rpl]

    // RHL (Response Header Length) — 1 byte
    rhl := int(body[0])
    if rhl < 10 || len(body) < rhl+1 {
        return nil, errors.New("invalid response header length")
    }

    resp := &ResponsePacket{}

    // TAR — 3 bytes at offset 1
    copy(resp.TAR[:], body[1:4])

    // CNTR — 5 bytes at offset 4
    copy(resp.Counter[:], body[4:9])

    // PCNTR — 1 byte at offset 9
    resp.PCNTR = body[9]

    // Status code — 1 byte at offset 10
    resp.StatusCode = body[10]

    // Signature (CC/RC) — from offset 11 to end of header
    sigLen := rhl - 10
    if sigLen > 0 {
        resp.Signature = body[11 : 11+sigLen]
    }

    // Data — everything after header
    encryptedData := body[rhl+1:]

    if sp.PoRCiphered && len(encryptedData) > 0 {
        decrypted, err := decryptData(sp.KIcMode, cipherKey, encryptedData)
        if err != nil {
            return nil, fmt.Errorf("response decryption failed: %w", err)
        }
        // Remove padding (PCNTR bytes from end)
        if int(resp.PCNTR) < len(decrypted) {
            resp.Data = decrypted[:len(decrypted)-int(resp.PCNTR)]
        } else {
            resp.Data = decrypted
        }
    } else {
        resp.Data = encryptedData
    }

    return resp, nil
}

func decryptData(mode CipherMode, key []byte, data []byte) ([]byte, error) {
    iv := make([]byte, 8)

    var block cipher.Block
    var err error

    switch mode {
    case Cipher3DES_CBC_2Keys:
        expandedKey := make([]byte, 24)
        copy(expandedKey[:16], key[:16])
        copy(expandedKey[16:], key[:8])
        block, err = des.NewTripleDESCipher(expandedKey)
    case Cipher3DES_CBC_3Keys:
        block, err = des.NewTripleDESCipher(key[:24])
    case CipherDES_CBC:
        block, err = des.NewCipher(key[:8])
    default:
        return nil, fmt.Errorf("unsupported cipher mode: %d", mode)
    }

    if err != nil {
        return nil, err
    }

    if len(data)%block.BlockSize() != 0 {
        return nil, errors.New("data not aligned to block size")
    }

    cbc := cipher.NewCBCDecrypter(block, iv)
    decrypted := make([]byte, len(data))
    cbc.CryptBlocks(decrypted, data)
    return decrypted, nil
}
```

---

## SMS Framing & Concatenation

### The `027000` UDH prefix

Every OTA command packet must be wrapped in an SMS User Data Header. For a single (non-concatenated) SMS:

```
02    — UDH Length: 2 bytes follow
70    — IEI 0x70: SIM Toolkit Security Header (per TS 23.048)
00    — IEI Data Length: 0 (no additional IEI data)
```

For concatenated SMS (when the 03.48 packet exceeds a single SMS):

```
07              — UDH Length: 7 bytes follow
00 03 XX YY ZZ  — IEI 0x00: Concatenation (ref=XX, total=YY, part=ZZ)
70 00           — IEI 0x70: SIM Toolkit Security Header
```

### Go helper: `pkg/smsframe/frame.go`

```go
// FrameOTASMS wraps a 03.48 command packet into SMS TP-UD with proper UDH
func FrameOTASMS(packet []byte, concat *ConcatInfo) []byte {
    if concat == nil || concat.Total == 1 {
        // Single SMS: UDH = 02 70 00
        result := make([]byte, 3+len(packet))
        result[0] = 0x02 // UDH length
        result[1] = 0x70 // IEI: SIM Toolkit Security
        result[2] = 0x00 // IEI data length
        copy(result[3:], packet)
        return result
    }

    // Concatenated SMS: UDH = 07 00 03 REF TOTAL PART 70 00
    result := make([]byte, 8+len(packet))
    result[0] = 0x07
    result[1] = 0x00 // IEI: concatenation
    result[2] = 0x03 // IEI data length
    result[3] = concat.RefNum
    result[4] = concat.Total
    result[5] = concat.Part
    result[6] = 0x70
    result[7] = 0x00
    copy(result[8:], packet)
    return result
}

type ConcatInfo struct {
    RefNum byte
    Total  byte
    Part   byte
}
```

### MO Concatenation Reassembly: `pkg/smsframe/reassemble.go`

Incoming PoR responses from the SIM may arrive as multiple concatenated SMS parts. The reassembly logic (ported from `OtaSession.ProcessMO`):

1. Parse UDH — check for IEI `0x00` (concatenation)
2. If concatenated: store part in a map keyed by `(msisdn, ref_num)`, wait for all parts
3. Once all parts received: reassemble in order, strip UDH from each part
4. Look for IEI `0x71` (response packet indicator) in the reassembled header
5. Extract the 03.48 response payload after the `0x71` IEI and parse it with `ParseResponsePacket`

---

## SMPP Configuration

### SMPP Library

- **Client (SMS Sender):** `github.com/linxGnu/gosmpp` — actively maintained, supports transceiver mode, handles PDU encoding
- **Server (Mock SMSC):** `github.com/ajankovic/smpp` — cleaner server-side API

### Connection Parameters

```go
type SMPPConfig struct {
    Host       string // SMSC address, e.g. "10.151.249.1"
    Port       int    // SMSC port, e.g. 2775
    SystemID   string // SMPP account username
    Password   string // SMPP account password
    SystemType string // optional, e.g. "OTA"

    // Bind mode: "transceiver" for both send + receive
    BindMode   string // "transceiver" (recommended) or "transmitter"+"receiver"

    // Source address for MT SMS
    SourceAddr     string // e.g. "357" (short code)
    SourceAddrTON  byte   // 0x05 = alphanumeric, 0x01 = international, 0x00 = unknown
    SourceAddrNPI  byte   // 0x00 = unknown, 0x01 = E.164

    // Throttling
    MaxWindowSize  int    // max unacknowledged submits (e.g. 10)
    EnquireLinkSec int    // keepalive interval (e.g. 30)

    // Timeouts
    BindTimeoutSec    int // e.g. 10
    SubmitTimeoutSec  int // e.g. 30

    // TLS (if SMSC supports SMPP over TLS)
    UseTLS     bool
    SkipVerify bool
}
```

### Submit SM PDU Fields for OTA

These PDU fields must be set correctly — getting them wrong means the SIM silently ignores the message:

```go
func buildSubmitSM(cfg *SMPPConfig, msisdn string, payload []byte) *gosmpp.SubmitSM {
    sm := &gosmpp.SubmitSM{
        // Source
        SourceAddr:    cfg.SourceAddr,
        SourceAddrTON: cfg.SourceAddrTON,
        SourceAddrNPI: cfg.SourceAddrNPI,

        // Destination
        DestAddr:    msisdn,
        DestAddrTON: 0x01, // international
        DestAddrNPI: 0x01, // E.164

        // OTA-specific settings — CRITICAL
        ESMClass:    0x40,  // UDHI indicator — UDH is present in payload
        ProtocolID:  0x7F,  // SIM Data Download (TS 23.040 / TS 31.115)
        DataCoding:  0xF6,  // Class 2 (SIM-specific) + 8-bit data
        //           0xF6 = 1111 0110
        //           1111 = message class bits (class 2 = SIM)
        //           0110 = 8-bit data
        // Some SMSCs use 0x04 (8-bit) if class routing is done by PID alone.
        // Check with your SMSC vendor.

        // Priority
        PriorityFlag: 0x00,

        // Validity
        ValidityPeriod: "000000050000000R", // 5 minutes relative

        // Request DLR
        RegisteredDelivery: 0x01, // request DLR on success and failure

        // The actual binary payload (UDH + 03.48 packet)
        ShortMessage: payload,
    }
    return sm
}
```

### SMPP DLR Parsing

Delivery reports arrive as `deliver_sm` PDUs with `ESMClass = 0x04`. The short_message contains a formatted receipt:

```
id:IIIIIIIIII sub:SSS dlvrd:DDD submit date:YYMMDDhhmm done date:YYMMDDhhmm stat:DDDDDDD err:EEE text:...
```

```go
func parseDLR(deliverSM *gosmpp.DeliverSM) (messageID string, status string, errStr string) {
    text := string(deliverSM.ShortMessage)
    // Parse "id:xxx ... stat:DELIVRD err:000"
    // Use regex: `id:(\S+).*stat:(\S+).*err:(\S+)`
    return
}
```

### MO SMS Handling

Mobile-originated SMS (PoR responses from the SIM) arrive as `deliver_sm` with `ESMClass = 0x00` (or `0x40` if UDHI is set). The source address is the MSISDN.

```go
func handleDeliverSM(pdu *gosmpp.DeliverSM) {
    if pdu.ESMClass & 0x04 != 0 {
        // This is a DLR
        id, status, errCode := parseDLR(pdu)
        produceToDLRTopic(id, status, errCode)
    } else {
        // This is an MO SMS (PoR from SIM)
        msisdn := pdu.SourceAddr
        payload := pdu.ShortMessage
        produceToMOTopic(msisdn, hex.EncodeToString(payload))
    }
}
```

---

## Project Structure

```
ota-platform/
├── cmd/
│   ├── ota-manager/        # OTA Manager service entrypoint
│   │   └── main.go
│   ├── sms-sender/         # SMS Sender service entrypoint
│   │   └── main.go
│   ├── mock-smsc/          # Mock SMSC for testing
│   │   └── main.go
│   └── vectorgen/          # Test vector generator CLI (runs against Java gsm0348)
│       └── main.go
├── internal/
│   ├── otamanager/         # OTA Manager business logic
│   │   ├── api.go          # HTTP REST API handlers (Gin)
│   │   ├── api_campaigns.go # Campaign CRUD + start/pause/abort
│   │   ├── api_cards.go    # Card inventory CRUD, search, import
│   │   ├── api_profiles.go # Profile + application management
│   │   ├── api_caps.go     # CAP file upload, parse, preview
│   │   ├── api_scripts.go  # Script CRUD
│   │   ├── api_dashboard.go # KPIs, aggregated stats
│   │   ├── api_monitoring.go # Health checks, message explorer
│   │   ├── websocket.go    # WebSocket hub for live campaign/dashboard events
│   │   ├── campaign.go     # Campaign orchestration + state machine
│   │   ├── consumer.go     # Kafka consumer (sms-dlr, sms-mo)
│   │   └── producer.go     # Kafka producer (send-sms)
│   ├── smssender/          # SMS Sender business logic
│   │   ├── consumer.go     # Kafka consumer (send-sms)
│   │   ├── producer.go     # Kafka producer (sms-dlr, sms-mo)
│   │   └── smpp.go         # SMPP transceiver management
│   └── mocksmsc/           # Mock SMSC implementation
│       ├── server.go       # SMPP server
│       └── store.go        # Payload storage + concat reassembly
├── pkg/
│   ├── gsm0348/            # GSM 03.48 security implementation
│   │   ├── builder.go      # Command packet builder
│   │   ├── response.go     # Response packet parser
│   │   ├── types.go        # Shared types
│   │   └── builder_test.go # Golden vector tests (see Testing Strategy)
│   ├── smsframe/           # SMS UDH framing + concatenation
│   │   ├── frame.go        # FrameOTASMS, SplitForConcat
│   │   ├── reassemble.go   # MO concat reassembly
│   │   └── frame_test.go
│   ├── globalplatform/     # GlobalPlatform APDU builder
│   │   ├── apdu.go         # INSTALL [for LOAD], INSTALL [for INSTALL], DELETE
│   │   ├── capfile.go      # CAP file parser
│   │   └── apdu_test.go
│   └── hexutil/            # Hex utilities
│       └── hex.go
├── web/                    # Next.js frontend application
│   ├── app/
│   │   ├── layout.tsx              # Root layout with sidebar navigation
│   │   ├── page.tsx                # Dashboard (KPIs, charts, activity feed)
│   │   ├── campaigns/
│   │   │   ├── page.tsx            # Campaign list with filters
│   │   │   ├── [id]/page.tsx       # Campaign detail (progress, per-card table, logs)
│   │   │   └── new/page.tsx        # Campaign creation wizard
│   │   ├── cards/
│   │   │   ├── page.tsx            # Card inventory (search, filter, bulk actions)
│   │   │   ├── [id]/page.tsx       # Card detail (counters, history, message log)
│   │   │   ├── groups/page.tsx     # Card group management
│   │   │   └── import/page.tsx     # CSV card import with preview
│   │   ├── profiles/
│   │   │   ├── page.tsx            # Profile list
│   │   │   ├── [id]/page.tsx       # Profile detail (applications/TARs)
│   │   │   └── new/page.tsx        # New profile form
│   │   ├── caps/
│   │   │   ├── page.tsx            # CAP file library
│   │   │   └── [id]/page.tsx       # CAP detail (sections, APDU preview)
│   │   ├── scripts/
│   │   │   ├── page.tsx            # Script library
│   │   │   └── [id]/page.tsx       # Script editor (Monaco)
│   │   ├── monitoring/
│   │   │   ├── health/page.tsx     # System health (services, Kafka lag, SMPP)
│   │   │   ├── messages/page.tsx   # Message explorer (audit log search)
│   │   │   └── errors/page.tsx     # Error dashboard (aggregated, drill-down)
│   │   └── settings/page.tsx       # SMPP, Kafka, default config
│   ├── components/
│   │   ├── ui/                     # shadcn/ui components
│   │   ├── campaign-wizard/        # Multi-step campaign creation
│   │   ├── card-table/             # Card inventory data table
│   │   ├── hex-viewer/             # Expandable hex payload display
│   │   ├── apdu-editor/            # Monaco-based script editor
│   │   ├── kpi-cards/              # Dashboard KPI widgets
│   │   └── live-feed/              # WebSocket-powered activity feed
│   ├── lib/
│   │   ├── api.ts                  # API client (fetch wrappers)
│   │   ├── ws.ts                   # WebSocket connection manager
│   │   └── types.ts                # TypeScript types matching API schemas
│   ├── package.json
│   ├── tailwind.config.ts
│   └── tsconfig.json
├── testdata/
│   ├── test_vectors.json       # 03.48 golden vectors (generated from Java)
│   └── gp_test_vectors.json    # GlobalPlatform APDU vectors
├── db/
│   └── migrations/
│       ├── 001_initial.up.sql
│       ├── 001_initial.down.sql
│       ├── 002_ui_tables.up.sql    # cap_files, scripts, card_groups, campaign extensions
│       └── 002_ui_tables.down.sql
├── configs/
│   ├── ota-manager.yaml
│   ├── sms-sender.yaml
│   └── mock-smsc.yaml
├── deployments/
│   └── docker-compose.yml  # Kafka + Postgres + services + web UI
├── go.mod
├── go.sum
└── Makefile
```

---

## Implementation Phases & Time Estimate

| Phase | Scope | Estimate | Risk | Notes |
|-------|-------|----------|------|-------|
| 1. Foundation | Scaffold, Docker Compose, DB migrations, `pkg/hexutil` | 2-3 days | Low | |
| 2. GSM 03.48 | `pkg/gsm0348` builder + response parser + golden vector validation | 1.5-2 weeks | **Critical** | No Go library exists. Crypto edge cases (padding, MAC algo variants, counter encoding). A single wrong bit = SIM silently rejects. Must be validated against Java gsm0348 output before anything else. |
| 3. SMS Framing | UDH construction, concatenation split + MO reassembly | 2-3 days | Medium | Port of `OtaSession.ProcessMO` concat logic |
| 4. OTA Manager | REST API, GORM models, campaign orchestrator, Kafka producers/consumers, WebSocket hub | 1.5-2 weeks | Low | Standard CRUD + state machine + WebSocket event fan-out |
| 5. SMS Sender | SMPP transceiver, Kafka integration, DLR/MO routing | 1 week | Medium | SMPP libs handle PDU encoding, but reconnection + error handling takes time |
| 6. Mock SMSC | SMPP server, concat reassembly, simulated DLR | 3-4 days | Low | |
| 7. GlobalPlatform | Port `AppletManager` (INSTALL FOR LOAD/INSTALL, DELETE, CAP parsing) | 2-3 days | Low | Mostly mechanical translation |
| 8. Web UI — Core | Dashboard, campaign list/detail, card inventory, profile management | 2-2.5 weeks | Medium | Next.js scaffolding, data tables, search, basic CRUD pages |
| 9. Web UI — Campaign Wizard & CAP | Multi-step campaign creation, CAP upload/parse, script editor, applet install config | 1.5-2 weeks | Medium | Most complex UI component — multi-step form with conditional fields, file upload, APDU preview |
| 10. Web UI — Monitoring & Polish | System health, message explorer, error dashboard, real-time WebSocket integration, responsive polish | 1-1.5 weeks | Low | |
| 11. Integration + E2E | End-to-end tests, cross-validation, load testing | 1 week | Medium | |

**Total: 10-14 weeks solo dev.** The backend (Phases 1-7) takes 6-8 weeks, the UI (Phases 8-10) adds 4-6 weeks. With two devs — one on backend (Phases 1-7), one on frontend (Phases 8-10 starting after Phase 4 delivers the API) — total calendar time compresses to ~7-9 weeks. With a third dev, the 03.48 implementation (Phase 2) can be fully isolated as a parallel workstream, bringing it down to ~6-7 weeks.

### Phase Details

#### Phase 1: Foundation
1. `go mod init`, directory structure, Makefile with common targets (`build`, `test`, `lint`, `migrate`, `docker-up`)
2. Docker Compose with Kafka (KRaft mode, no Zookeeper), PostgreSQL, topic auto-creation
3. Database migrations using `golang-migrate` with all tables from the schema above
4. `pkg/hexutil` — port `HexUtils` (bytesToHex, hexToBytes, BER length encoding) and `StringStreamer`

#### Phase 2: GSM 03.48 (Critical Path)
5. Generate golden test vectors from the Java gsm0348 library (see Testing Strategy)
6. Implement `SecurityProfile.BuildCommandPacket` — SPI/KIc/KID encoding, padding, MAC, encryption
7. Implement `SecurityProfile.ParseResponsePacket` — response header parsing, decryption
8. Run golden vector tests until all pass with bit-identical output

#### Phase 3: SMS Framing
9. `FrameOTASMS` — single and concatenated UDH construction
10. `SplitForConcat` — split large 03.48 packets across multiple SMS parts respecting `max_concat_sms` and buffer limits
11. `Reassemble` — MO concatenation reassembly with IEI `0x00` (concat) and `0x71` (response packet) parsing

#### Phase 4: OTA Manager
12. GORM models for all tables, repository layer with transactional counter increment
13. REST API (Gin):
    - `POST /api/v1/profiles` — create card profile
    - `POST /api/v1/profiles/:id/applications` — add TAR/application to profile
    - `POST /api/v1/cards` — register SIM card (ICCID, IMSI, MSISDN, keys, profile)
    - `POST /api/v1/campaigns` — create campaign with card IDs and command sequence
    - `POST /api/v1/campaigns/:id/start` — begin execution
    - `GET /api/v1/campaigns/:id` — status with per-card progress
    - `GET /api/v1/cards/:id/counters` — view current counters
14. Campaign orchestrator — on start, iterate cards, build 03.48 packets, produce to `send-sms`
15. Kafka consumers — process `sms-dlr` (advance campaign step, retry on failure) and `sms-mo` (parse PoR via reassembly + response parser, store result, advance campaign)

#### Phase 5: SMS Sender
16. SMPP transceiver client — bind, keepalive (enquire_link), automatic reconnection
17. Kafka consumer — read from `send-sms`, build submit_sm PDUs with correct OTA fields, submit
18. DLR handler — parse deliver_sm receipts, produce to `sms-dlr`
19. MO handler — forward non-DLR deliver_sm to `sms-mo`

#### Phase 6: Mock SMSC
20. SMPP server — accept transceiver bind, handle submit_sm
21. Concatenated SMS reassembly — same logic as MO reassembly, for logging the full decoded payload
22. Simulated DLR — configurable delay (1-5s), configurable success/failure ratio
23. Payload logging — decoded payloads to stdout/file with timestamp, MSISDN, hex payload

#### Phase 7: GlobalPlatform
24. Port `AppletManager.CreateAppletLoadApdus` — CAP file parsing (ZIP → ordered sections), INSTALL FOR LOAD APDU, load block chunking
25. Port `AppletManager.CreateAppletInstallApdu` — INSTALL FOR INSTALL with STK parameters
26. Port `AppletManager.CreateDeleteApdu` — DELETE with optional related objects

#### Phase 8: Web UI — Core
27. Next.js project scaffolding — App Router, shadcn/ui setup, Tailwind, sidebar navigation layout
28. Dashboard page — KPI cards (API: `GET /api/v1/dashboard/kpis`), charts (Recharts), WebSocket activity feed
29. Card inventory — data table with server-side pagination, search (ICCID/IMSI/MSISDN), filters (profile, group, status), card detail page with counters and message history
30. Card import — CSV upload with preview/validation, bulk insert via API
31. Card groups — CRUD, assign cards via bulk selection
32. Campaign list — filterable table (status tabs, search), campaign detail page with per-card progress table and event log
33. Profile management — CRUD with application/TAR sub-form, decoded SPI/KIc/KID display

#### Phase 9: Web UI — Campaign Wizard & CAP
34. Campaign creation wizard — multi-step form with campaign type selection, target card selection (by profile, group, range, CSV, manual), command configuration (conditional on type), execution settings, review & launch
35. CAP file library — upload with drag-and-drop, auto-extract AID and sections, APDU preview with configurable block size
36. Script library — CRUD, Monaco-based APDU editor with hex validation, dry-run preview
37. Applet install configuration form — AID inputs, privilege dropdown, STK parameters (menu items, access domain, etc.), install parameters
38. CAP load campaign flow — select CAP from library → configure max block size + concat → select target cards → review generated APDU count → launch

#### Phase 10: Web UI — Monitoring & Polish
39. System health page — service status indicators, Kafka consumer lag charts, SMPP bind status, connection pool stats
40. Message explorer — searchable audit log with expandable hex payloads, DLR/PoR status, filters (direction, date, card, campaign)
41. Error dashboard — aggregated error counts by type, drill-down to affected cards/campaigns, error trend chart
42. WebSocket integration — live campaign progress bars, real-time per-card status updates, dashboard activity feed, toast notifications for errors
43. Responsive polish — ensure all pages work on tablet-width screens (operators may use tablets on-site)
44. Settings page — SMPP config form with test-connection button, Kafka config display, default campaign settings

#### Phase 11: Integration & E2E
45. End-to-end test: create profile → add card → create campaign → start → verify mock SMSC receives correct 03.48 payload → simulate DLR → verify campaign advances
46. UI E2E test: Playwright tests for campaign creation wizard, card import, CAP upload flows
47. Cross-reference validation (see Testing Strategy — Level 4)
48. Load test: 1000 cards, verify Kafka consumer lag, SMPP throughput, DB counter contention

---

## Testing Strategy

### The Validation Pyramid

```
                    ┌───────────────────┐
                    │   End-to-end      │  Campaign → Kafka → SMPP → Mock SMSC
                    │   (Phase 8)       │  Verifies full flow
                    └─────────┬─────────┘
                              │
                  ┌───────────┴───────────┐
                  │  Integration tests    │  OTA Manager builds packet,
                  │  (Phase 8)            │  produces to Kafka, SMS Sender
                  │                       │  submits via SMPP correctly
                  └───────────┬───────────┘
                              │
        ┌─────────────────────┴─────────────────────┐
        │  Golden vector tests (Go)                  │  Go pkg/gsm0348 produces
        │  testdata/test_vectors.json                │  bit-identical output to
        │  (Phase 2, run on every CI build)          │  Java gsm0348 library
        └─────────────────────┬─────────────────────┘
                              │
  ┌───────────────────────────┴───────────────────────────┐
  │  Java test vector generator                            │  Extracts known-good byte
  │  SecurityTestVectorGenerator.java                      │  sequences from the proven
  │  (run once, re-run when adding new profiles)           │  Java gsm0348 implementation
  └────────────────────────────────────────────────────────┘
```

### Level 1: Java Test Vector Generator

Add a test class to the existing Java MessageServer project that exercises the gsm0348 `PacketBuilder` with controlled inputs and dumps exact byte outputs as JSON. This is run once (or whenever new profile types are added) to produce `testdata/test_vectors.json`.

Add `org.json` as a test-scoped dependency in `pom.xml`:
```xml
<dependency>
    <groupId>org.json</groupId>
    <artifactId>json</artifactId>
    <version>20231013</version>
    <scope>test</scope>
</dependency>
```

```java
// src/test/java/com/cerebrosphere/MessageServer/SecurityTestVectorGenerator.java
package com.cerebrosphere.MessageServer;

import java.io.FileWriter;
import java.security.Security;

import org.bouncycastle.jce.provider.BouncyCastleProvider;
import org.json.JSONArray;
import org.json.JSONObject;
import org.junit.Test;

import com.cerebrosphere.Util.HexUtils;

import ru.tapublog.lib.gsm0348.api.PacketBuilder;
import ru.tapublog.lib.gsm0348.api.model.*;
import ru.tapublog.lib.gsm0348.impl.PacketBuilderFactory;

public class SecurityTestVectorGenerator {

    @Test
    public void generateTestVectors() throws Exception {
        Security.addProvider(new BouncyCastleProvider());

        JSONArray vectors = new JSONArray();

        // --- Vector 1: SEGAM (MORPHO) profile, CC + ciphered + counter check ---
        vectors.put(buildVector(
            "SEGAM_MORPHO_basic",
            AlgorithmImplementation.DES,
            CipheringAlgorithmMode.TRIPLE_DES_CBC_2_KEYS,
            (byte) 1,
            AlgorithmImplementation.DES,
            CertificationAlgorithmMode.TRIPLE_DES_CBC_2_KEYS,
            (byte) 1,
            CertificationMode.CC, true, SynchroCounterMode.COUNTER_REPLAY_OR_CHECK,
            PoRMode.REPLY_ALWAYS, PoRProtocol.SMS_SUBMIT,
            CertificationMode.NO_SECURITY, false,
            "000000",
            "0000000001",
            "4A3CBFDF4DB28E4F33E3DC295E7DF87B",
            "942021BE75D92F2FC801A0E16BFBE8E1",
            "00A40400087349445465737431"
        ));

        // --- Vector 2: Same profile, different counter value ---
        vectors.put(buildVector(
            "SEGAM_MORPHO_counter_42",
            AlgorithmImplementation.DES,
            CipheringAlgorithmMode.TRIPLE_DES_CBC_2_KEYS,
            (byte) 1,
            AlgorithmImplementation.DES,
            CertificationAlgorithmMode.TRIPLE_DES_CBC_2_KEYS,
            (byte) 1,
            CertificationMode.CC, true, SynchroCounterMode.COUNTER_REPLAY_OR_CHECK,
            PoRMode.REPLY_ALWAYS, PoRProtocol.SMS_SUBMIT,
            CertificationMode.NO_SECURITY, false,
            "000000",
            "000000002A",
            "4A3CBFDF4DB28E4F33E3DC295E7DF87B",
            "942021BE75D92F2FC801A0E16BFBE8E1",
            "00A40400087349445465737431"
        ));

        // --- Vector 3: WORKZ profile (RC mode instead of CC) ---
        vectors.put(buildVector(
            "WORKZ_RC_mode",
            AlgorithmImplementation.DES,
            CipheringAlgorithmMode.TRIPLE_DES_CBC_2_KEYS,
            (byte) 1,
            AlgorithmImplementation.ALGORITHM_KNOWN_BY_BOTH_ENTITIES,
            CertificationAlgorithmMode.TRIPLE_DES_CBC_2_KEYS,
            (byte) 1,
            CertificationMode.RC, true, SynchroCounterMode.COUNTER_REPLAY_OR_CHECK,
            PoRMode.REPLY_ALWAYS, PoRProtocol.SMS_SUBMIT,
            CertificationMode.NO_SECURITY, false,
            "B00010",
            "0000000001",
            "AAAABBBBCCCCDDDDEEEE111122223333",
            "44445555666677778888999900001111",
            "A0A40000023F00"
        ));

        // --- Vector 4: CC without ciphering (MAC-only path) ---
        vectors.put(buildVector(
            "CC_only_no_cipher",
            AlgorithmImplementation.DES,
            CipheringAlgorithmMode.TRIPLE_DES_CBC_2_KEYS,
            (byte) 1,
            AlgorithmImplementation.DES,
            CertificationAlgorithmMode.TRIPLE_DES_CBC_2_KEYS,
            (byte) 1,
            CertificationMode.CC, false, SynchroCounterMode.COUNTER_REPLAY_OR_CHECK,
            PoRMode.REPLY_ALWAYS, PoRProtocol.SMS_SUBMIT,
            CertificationMode.NO_SECURITY, false,
            "000000",
            "0000000005",
            "4A3CBFDF4DB28E4F33E3DC295E7DF87B",
            "942021BE75D92F2FC801A0E16BFBE8E1",
            "00A40400087349445465737431"
        ));

        // --- Vector 5: No security at all (plain, like TAR 435344/CSD) ---
        vectors.put(buildVector(
            "no_security_plain",
            AlgorithmImplementation.ALGORITHM_KNOWN_BY_BOTH_ENTITIES,
            CipheringAlgorithmMode.DES_CBC,
            (byte) 1,
            AlgorithmImplementation.ALGORITHM_KNOWN_BY_BOTH_ENTITIES,
            CertificationAlgorithmMode.DES_CBC,
            (byte) 1,
            CertificationMode.NO_SECURITY, false,
            SynchroCounterMode.COUNTER_NO_REPLAY_NO_CHECK,
            PoRMode.REPLY_ALWAYS, PoRProtocol.SMS_DELIVER_REPORT,
            CertificationMode.NO_SECURITY, false,
            "435344",
            "0000000000",
            "00000000000000000000000000000000",
            "00000000000000000000000000000000",
            "00A40000023F00"
        ));

        // --- Vector 6: Large payload requiring padding (PCNTR > 0) ---
        String largeApdu = "00D60000"
            + "30"
            + "000102030405060708090A0B0C0D0E0F"
            + "101112131415161718191A1B1C1D1E1F"
            + "202122232425262728292A2B2C2D2E2F";
        vectors.put(buildVector(
            "SEGAM_large_payload_with_padding",
            AlgorithmImplementation.DES,
            CipheringAlgorithmMode.TRIPLE_DES_CBC_2_KEYS,
            (byte) 1,
            AlgorithmImplementation.DES,
            CertificationAlgorithmMode.TRIPLE_DES_CBC_2_KEYS,
            (byte) 1,
            CertificationMode.CC, true, SynchroCounterMode.COUNTER_REPLAY_OR_CHECK,
            PoRMode.REPLY_ALWAYS, PoRProtocol.SMS_SUBMIT,
            CertificationMode.NO_SECURITY, false,
            "000000",
            "0000000001",
            "4A3CBFDF4DB28E4F33E3DC295E7DF87B",
            "942021BE75D92F2FC801A0E16BFBE8E1",
            largeApdu
        ));

        // --- Vector 7: PoR with SMS-DELIVER-REPORT (different SPI2) ---
        vectors.put(buildVector(
            "SEGAM_por_deliver_report",
            AlgorithmImplementation.DES,
            CipheringAlgorithmMode.TRIPLE_DES_CBC_2_KEYS,
            (byte) 1,
            AlgorithmImplementation.DES,
            CertificationAlgorithmMode.TRIPLE_DES_CBC_2_KEYS,
            (byte) 1,
            CertificationMode.CC, true, SynchroCounterMode.COUNTER_REPLAY_OR_CHECK,
            PoRMode.REPLY_ALWAYS, PoRProtocol.SMS_DELIVER_REPORT,
            CertificationMode.NO_SECURITY, false,
            "000000",
            "0000000001",
            "4A3CBFDF4DB28E4F33E3DC295E7DF87B",
            "942021BE75D92F2FC801A0E16BFBE8E1",
            "00A40400087349445465737431"
        ));

        // --- Vector 8: No PoR requested ---
        vectors.put(buildVector(
            "SEGAM_no_por",
            AlgorithmImplementation.DES,
            CipheringAlgorithmMode.TRIPLE_DES_CBC_2_KEYS,
            (byte) 1,
            AlgorithmImplementation.DES,
            CertificationAlgorithmMode.TRIPLE_DES_CBC_2_KEYS,
            (byte) 1,
            CertificationMode.CC, true, SynchroCounterMode.COUNTER_REPLAY_OR_CHECK,
            PoRMode.NO_REPLY, PoRProtocol.SMS_SUBMIT,
            CertificationMode.NO_SECURITY, false,
            "000000",
            "0000000003",
            "4A3CBFDF4DB28E4F33E3DC295E7DF87B",
            "942021BE75D92F2FC801A0E16BFBE8E1",
            "00A40400087349445465737431"
        ));

        try (FileWriter fw = new FileWriter("testdata/test_vectors.json")) {
            fw.write(vectors.toString(2));
        }
        System.out.println("Generated " + vectors.length() + " test vectors → testdata/test_vectors.json");
    }

    private JSONObject buildVector(
            String name,
            AlgorithmImplementation kicAlgo, CipheringAlgorithmMode kicMode, byte kicKeysetId,
            AlgorithmImplementation kidAlgo, CertificationAlgorithmMode kidMode, byte kidKeysetId,
            CertificationMode certMode, boolean ciphered, SynchroCounterMode counterMode,
            PoRMode porMode, PoRProtocol porProtocol,
            CertificationMode porCertMode, boolean porCiphered,
            String tarHex, String counterHex,
            String kicKeyHex, String kidKeyHex,
            String userDataHex
    ) throws Exception {

        // Build card profile (mirrors SecurityLayer.createProfiles)
        CardProfile cp = new CardProfile();
        cp.setCipheringAlgorithm("");
        cp.setSignatureAlgorithm("");
        cp.setSecurityBytesType(SecurityBytesType.WITH_LENGHTS_AND_UDHL);
        cp.setTAR(HexUtils.hexToBytes(tarHex));

        KIC kic = new KIC();
        kic.setAlgorithmImplementation(kicAlgo);
        kic.setCipheringAlgorithmMode(kicMode);
        kic.setKeysetID(kicKeysetId);
        cp.setKIC(kic);

        KID kid = new KID();
        kid.setAlgorithmImplementation(kidAlgo);
        kid.setCertificationAlgorithmMode(kidMode);
        kid.setKeysetID(kidKeysetId);
        cp.setKID(kid);

        SPI spi = new SPI();
        CommandSPI cmdSpi = new CommandSPI();
        cmdSpi.setCertificationMode(certMode);
        cmdSpi.setCiphered(ciphered);
        cmdSpi.setSynchroCounterMode(counterMode);
        spi.setCommandSPI(cmdSpi);

        ResponseSPI rspSpi = new ResponseSPI();
        rspSpi.setPoRMode(porMode);
        rspSpi.setPoRProtocol(porProtocol);
        rspSpi.setPoRCertificateMode(porCertMode);
        rspSpi.setCiphered(porCiphered);
        spi.setResponseSPI(rspSpi);

        cp.setSPI(spi);

        // Build the packet
        PacketBuilder builder = PacketBuilderFactory.getInstance(cp);
        byte[] userData = HexUtils.hexToBytes(userDataHex);
        byte[] counter = HexUtils.hexToBytes(counterHex);
        byte[] kicKey = HexUtils.hexToBytes(kicKeyHex);
        byte[] kidKey = HexUtils.hexToBytes(kidKeyHex);

        byte[] packet = builder.buildCommandPacket(userData, counter, kicKey, kidKey);

        // Also capture with 027000 prefix (as SecurityLayer.AddSecurity does)
        String framedPacket = "027000" + HexUtils.bytesToHex(packet);

        // Record everything
        JSONObject v = new JSONObject();
        v.put("name", name);

        // Inputs
        JSONObject inputs = new JSONObject();
        inputs.put("tar", tarHex);
        inputs.put("counter", counterHex);
        inputs.put("kic_key", kicKeyHex);
        inputs.put("kid_key", kidKeyHex);
        inputs.put("user_data", userDataHex);

        // Algorithm config
        JSONObject algos = new JSONObject();
        algos.put("kic_algo", kicAlgo.name());
        algos.put("kic_mode", kicMode.name());
        algos.put("kic_keyset_id", kicKeysetId);
        algos.put("kid_algo", kidAlgo.name());
        algos.put("kid_mode", kidMode.name());
        algos.put("kid_keyset_id", kidKeysetId);
        algos.put("cert_mode", certMode.name());
        algos.put("ciphered", ciphered);
        algos.put("counter_mode", counterMode.name());
        algos.put("por_mode", porMode.name());
        algos.put("por_protocol", porProtocol.name());
        algos.put("por_cert_mode", porCertMode.name());
        algos.put("por_ciphered", porCiphered);
        algos.put("security_bytes_type", "WITH_LENGHTS_AND_UDHL");
        inputs.put("algorithms", algos);

        v.put("inputs", inputs);

        // Outputs — the golden values
        JSONObject outputs = new JSONObject();
        outputs.put("raw_packet", HexUtils.bytesToHex(packet));
        outputs.put("framed_packet", framedPacket);
        outputs.put("packet_length", packet.length);

        // Broken-down header fields for debugging failed assertions
        int cpl = ((packet[0] & 0xFF) << 8) | (packet[1] & 0xFF);
        int chl = packet[2] & 0xFF;
        outputs.put("cpl", String.format("%04X", cpl));
        outputs.put("chl", String.format("%02X", chl));
        outputs.put("spi1", String.format("%02X", packet[3] & 0xFF));
        outputs.put("spi2", String.format("%02X", packet[4] & 0xFF));
        outputs.put("kic_byte", String.format("%02X", packet[5] & 0xFF));
        outputs.put("kid_byte", String.format("%02X", packet[6] & 0xFF));

        v.put("outputs", outputs);

        return v;
    }
}
```

Run with:
```bash
./mvnw test -Dtest=SecurityTestVectorGenerator#generateTestVectors
```

### Level 2: Go Golden Vector Tests

Load the JSON fixtures generated by Level 1 and assert bit-identical output from the Go implementation.

```go
// pkg/gsm0348/builder_test.go
package gsm0348_test

import (
    "encoding/hex"
    "encoding/json"
    "os"
    "strings"
    "testing"

    "ota-platform/pkg/gsm0348"
)

type TestVector struct {
    Name   string `json:"name"`
    Inputs struct {
        TAR      string `json:"tar"`
        Counter  string `json:"counter"`
        KICKey   string `json:"kic_key"`
        KIDKey   string `json:"kid_key"`
        UserData string `json:"user_data"`
        Algos    struct {
            KIcAlgo     string `json:"kic_algo"`
            KIcMode     string `json:"kic_mode"`
            KIcKeyset   int    `json:"kic_keyset_id"`
            KIDAlgo     string `json:"kid_algo"`
            KIDMode     string `json:"kid_mode"`
            KIDKeyset   int    `json:"kid_keyset_id"`
            CertMode    string `json:"cert_mode"`
            Ciphered    bool   `json:"ciphered"`
            CounterMode string `json:"counter_mode"`
            PoRMode     string `json:"por_mode"`
            PoRProto    string `json:"por_protocol"`
            PoRCert     string `json:"por_cert_mode"`
            PoRCipher   bool   `json:"por_ciphered"`
        } `json:"algorithms"`
    } `json:"inputs"`
    Outputs struct {
        RawPacket    string `json:"raw_packet"`
        FramedPacket string `json:"framed_packet"`
        PacketLength int    `json:"packet_length"`
        CPL          string `json:"cpl"`
        CHL          string `json:"chl"`
        SPI1         string `json:"spi1"`
        SPI2         string `json:"spi2"`
        KIcByte      string `json:"kic_byte"`
        KIDByte      string `json:"kid_byte"`
    } `json:"outputs"`
}

func TestBuildCommandPacket_GoldenVectors(t *testing.T) {
    data, err := os.ReadFile("../../testdata/test_vectors.json")
    if err != nil {
        t.Fatalf("failed to read test vectors: %v", err)
    }

    var vectors []TestVector
    if err := json.Unmarshal(data, &vectors); err != nil {
        t.Fatalf("failed to parse test vectors: %v", err)
    }

    for _, v := range vectors {
        t.Run(v.Name, func(t *testing.T) {
            profile := profileFromVector(v)
            input := inputFromVector(v)

            packet, err := profile.BuildCommandPacket(input)
            if err != nil {
                t.Fatalf("BuildCommandPacket failed: %v", err)
            }

            gotHex := strings.ToUpper(hex.EncodeToString(packet))
            wantHex := v.Outputs.RawPacket

            if gotHex != wantHex {
                t.Errorf("packet mismatch for %s\n  got:  %s\n  want: %s", v.Name, gotHex, wantHex)

                // Detailed field comparison for debugging
                if len(packet) >= 7 {
                    t.Errorf("  got  CHL=%02X SPI1=%02X SPI2=%02X KIc=%02X KID=%02X",
                        packet[2], packet[3], packet[4], packet[5], packet[6])
                    t.Errorf("  want CHL=%s  SPI1=%s  SPI2=%s  KIc=%s  KID=%s",
                        v.Outputs.CHL, v.Outputs.SPI1, v.Outputs.SPI2,
                        v.Outputs.KIcByte, v.Outputs.KIDByte)
                }
            }
        })
    }
}

// profileFromVector maps Java enum names to Go constants
func profileFromVector(v TestVector) *gsm0348.SecurityProfile {
    return &gsm0348.SecurityProfile{
        CertMode:    mapCertMode(v.Inputs.Algos.CertMode),
        Ciphered:    v.Inputs.Algos.Ciphered,
        CounterMode: mapCounterMode(v.Inputs.Algos.CounterMode),
        PoRMode:     mapPoRMode(v.Inputs.Algos.PoRMode),
        PoRCertMode: mapCertMode(v.Inputs.Algos.PoRCert),
        PoRCiphered: v.Inputs.Algos.PoRCipher,
        PoRProtocol: mapPoRProtocol(v.Inputs.Algos.PoRProto),
        KIcAlgo:     mapAlgoImpl(v.Inputs.Algos.KIcAlgo),
        KIcMode:     mapCipherMode(v.Inputs.Algos.KIcMode),
        KIcKeysetID: byte(v.Inputs.Algos.KIcKeyset),
        KIDAlgo:     mapAlgoImpl(v.Inputs.Algos.KIDAlgo),
        KIDMode:     mapCipherMode(v.Inputs.Algos.KIDMode),
        KIDKeysetID: byte(v.Inputs.Algos.KIDKeyset),
        SecurityBytesWithLengthsAndUDHL: true,
    }
}

func inputFromVector(v TestVector) *gsm0348.CommandPacketInput {
    tar, _ := hex.DecodeString(v.Inputs.TAR)
    counter, _ := hex.DecodeString(v.Inputs.Counter)
    kicKey, _ := hex.DecodeString(v.Inputs.KICKey)
    kidKey, _ := hex.DecodeString(v.Inputs.KIDKey)
    userData, _ := hex.DecodeString(v.Inputs.UserData)

    input := &gsm0348.CommandPacketInput{
        CipheringKey: kicKey,
        SigningKey:    kidKey,
        UserData:     userData,
    }
    copy(input.TAR[:], tar)
    copy(input.Counter[:], counter)
    return input
}

// Mapping functions from Java enum names to Go constants
func mapCertMode(s string) gsm0348.CertificationMode {
    switch s {
    case "CC":  return gsm0348.CertCC
    case "RC":  return gsm0348.CertRC
    case "DS":  return gsm0348.CertDS
    default:    return gsm0348.CertNone
    }
}

func mapCounterMode(s string) gsm0348.CounterMode {
    switch s {
    case "COUNTER_REPLAY_OR_CHECK": return gsm0348.CounterReplayCheck
    case "COUNTER_NO_REPLAY_NO_CHECK": return gsm0348.CounterNoReplay
    default: return gsm0348.CounterNone
    }
}

func mapPoRMode(s string) gsm0348.PoRMode {
    switch s {
    case "REPLY_ALWAYS": return gsm0348.PoRAlways
    case "REPLY_ON_ERROR": return gsm0348.PoROnError
    default: return gsm0348.PoRNone
    }
}

func mapPoRProtocol(s string) byte {
    switch s {
    case "SMS_DELIVER_REPORT": return 0x01
    case "SMS_SUBMIT": return 0x02
    default: return 0x00
    }
}

func mapAlgoImpl(s string) byte {
    switch s {
    case "DES": return 0x01
    case "AES": return 0x02
    case "PROPRIETARY": return 0x03
    default: return 0x00 // ALGORITHM_KNOWN_BY_BOTH_ENTITIES
    }
}

func mapCipherMode(s string) gsm0348.CipherMode {
    switch s {
    case "DES_CBC": return gsm0348.CipherDES_CBC
    case "TRIPLE_DES_CBC_2_KEYS": return gsm0348.Cipher3DES_CBC_2Keys
    case "TRIPLE_DES_CBC_3_KEYS": return gsm0348.Cipher3DES_CBC_3Keys
    case "AES_CBC": return gsm0348.CipherAES_CBC
    default: return gsm0348.CipherDES_CBC
    }
}
```

When a vector fails, the detailed output pinpoints exactly where things diverge:
```
--- FAIL: TestBuildCommandPacket_GoldenVectors/SEGAM_MORPHO_basic
    builder_test.go:42: packet mismatch for SEGAM_MORPHO_basic
      got:  002D15161505000000000000010...3A7F
      want: 002D15161505000000000000010...8B12
      got  CHL=15 SPI1=16 SPI2=15 KIc=05 KID=05   <- header matches
      want CHL=15 SPI1=16 SPI2=15 KIc=05 KID=05   <- divergence is in encrypted body -> MAC issue
```

### Level 3: GlobalPlatform APDU Vectors

Same approach for the `AppletManager` APDU builders — no crypto involved, but validates the INSTALL/DELETE APDUs are identical:

```java
@Test
public void generateGPTestVectors() throws Exception {
    AppletManager am = new AppletManager();
    JSONArray vectors = new JSONArray();

    // DELETE
    JSONObject del = new JSONObject();
    del.put("name", "delete_applet");
    del.put("aid", "A000000001");
    del.put("delete_related", false);
    del.put("expected_apdu", am.CreateDeleteApdu("A000000001", false));
    vectors.put(del);

    // DELETE with related
    JSONObject delRel = new JSONObject();
    delRel.put("name", "delete_applet_and_related");
    delRel.put("aid", "A000000001");
    delRel.put("delete_related", true);
    delRel.put("expected_apdu", am.CreateDeleteApdu("A000000001", true));
    vectors.put(delRel);

    // INSTALL FOR INSTALL
    JSONObject inst = new JSONObject();
    inst.put("name", "install_with_stk_params");
    inst.put("expected_apdu", am.CreateAppletInstallApdu(
        "A000000001", "A000000002", "A000000003",
        "00", 1, "0100", "", ""
    ));
    vectors.put(inst);

    try (FileWriter fw = new FileWriter("testdata/gp_test_vectors.json")) {
        fw.write(vectors.toString(2));
    }
}
```

### Level 4: Cross-Reference Integration Test

Once the Go platform is functional, run the same campaign through both systems and compare at the 03.48 payload level (not SMPP level):

1. Seed both systems with the same card (ICCID, keys, profile, counter=0)
2. Send the same APDU command to both
3. Extract the raw 03.48 packet (before SMS framing) from both
4. Assert they are byte-identical

This can be automated as a CI job that:
- Starts the Java server, sends a command via its API, captures the hex from the JSON response (`CommandMessage.message` field minus the `027000` prefix)
- Calls the Go `BuildCommandPacket` directly with the same inputs
- Compares

### What the test vectors cover

| Vector | Tests |
|--------|-------|
| `SEGAM_MORPHO_basic` | CC + cipher + counter replay check — the most common production case |
| `SEGAM_MORPHO_counter_42` | Same profile, counter=0x2A — verifies counter encoding in header and MAC |
| `WORKZ_RC_mode` | RC (CRC) instead of CC (MAC), different TAR — verifies RC computation path |
| `CC_only_no_cipher` | CC without ciphering — tests the MAC-only path (signature present, no encryption) |
| `no_security_plain` | No security at all — plain passthrough, minimal header |
| `SEGAM_large_payload_with_padding` | Large payload — tests padding (PCNTR > 0), block alignment |
| `SEGAM_por_deliver_report` | Different PoR protocol (SMS-DELIVER-REPORT) — tests SPI2 encoding variant |
| `SEGAM_no_por` | No PoR requested — tests SPI2 with PoR disabled |

### Unit Tests Beyond Golden Vectors

In addition to the cross-validation golden vectors, each package should have standard Go unit tests:

**`pkg/gsm0348`:**
- `TestEncodeSPI1` / `TestEncodeSPI2` — verify individual SPI byte encoding for all combinations
- `TestEncodeKIc` / `TestEncodeKID` — verify key identifier byte encoding
- `TestPadData` — boundary cases: data already aligned, 1-byte short, empty data
- `TestComputeMAC_KnownAnswer` — MAC with known input/output from NIST/ISO test vectors (independent of gsm0348)
- `TestBuildCommandPacket_ErrorCases` — nil key, empty user data, invalid cipher mode

**`pkg/smsframe`:**
- `TestFrameOTASMS_Single` — verify `027000` prefix for single SMS
- `TestFrameOTASMS_Concat` — verify `07 00 03 XX YY ZZ 70 00` prefix
- `TestSplitForConcat` — payload just under limit (1 part), just over (2 parts), max parts
- `TestReassemble` — 2-part and 3-part reassembly, out-of-order arrival, duplicate part

**`pkg/globalplatform`:**
- `TestCreateDeleteApdu` — with and without related objects
- `TestCreateInstallApdu` — various STK parameter combinations
- `TestCreateLoadApdus` — CAP file with known section layout, verify block chunking and P1/P2 values
- `TestGetAidFromLoadFile` — extract AID from header section

**`internal/otamanager`:**
- `TestCampaignStateMachine` — pending → running → completed, failure + retry, abort
- `TestCounterIncrement` — concurrent counter increments for the same card/TAR (DB transaction test)
- `TestProcessDLR` — advance campaign step on DELIVRD, retry on FAILED, mark failed after max retries
- `TestProcessMO` — reassemble concatenated PoR, parse response, match to command by counter

**`internal/smssender`:**
- `TestBuildSubmitSM` — verify all SMPP PDU fields (ESMClass, ProtocolID, DataCoding)
- `TestParseDLR` — parse delivery receipt text from various SMSC vendors (format varies)
- `TestHandleDeliverSM` — distinguish DLR from MO by ESMClass

**`internal/mocksmsc`:**
- `TestConcatReassembly` — multi-part SMS reassembly on server side
- `TestSimulatedDLR` — verify DLR is sent after configurable delay

### Integration Tests (require Docker)

These run with `docker-compose up` in CI:

- `TestE2E_SingleCardCampaign` — full flow: create profile → card → campaign → start → mock SMSC receives SMS → DLR → campaign completes
- `TestE2E_MultiStepCampaign` — 3-command campaign, verify ordering and step advancement
- `TestE2E_CampaignFailureRetry` — mock SMSC returns FAILED DLR, verify retry up to max, then mark failed
- `TestE2E_ConcatenatedSMS` — large payload that requires 3 SMS parts, verify mock SMSC reassembles correctly
- `TestE2E_CAPLoadCampaign` — upload CAP file → create cap_load campaign → verify INSTALL FOR LOAD + load blocks + INSTALL FOR INSTALL sent in correct order
- `TestE2E_1000Cards` — load test with 1000 cards, verify all complete within timeout

### UI Tests (Playwright)

End-to-end browser tests for critical user flows:

- `test_dashboard_loads` — dashboard renders with KPI cards, charts visible, no console errors
- `test_campaign_wizard_cap_load` — upload CAP file → select cards by profile → configure install params → review → create campaign. Verify campaign appears in list with correct status.
- `test_campaign_wizard_script` — paste APDU script → select target cards by group → launch. Verify campaign starts and progress updates via WebSocket.
- `test_card_import_csv` — upload CSV with 50 cards → preview step shows correct row count → import → verify cards appear in inventory with correct profiles
- `test_card_search` — type ICCID fragment in search box → verify results filter in real-time → click card → verify detail page loads with counters
- `test_campaign_live_progress` — start campaign → verify progress bar updates without page reload (WebSocket)
- `test_profile_create_with_applications` — create profile → add 2 applications with different TARs/algorithms → verify SPI byte preview is correct
- `test_cap_upload_and_preview` — drag-and-drop CAP file → verify AID extracted, sections listed, APDU preview generated
- `test_error_dashboard_drilldown` — navigate to error dashboard → click error type → verify drill-down shows affected cards
- `test_message_explorer_filter` — filter messages by MSISDN and date range → expand a row → verify hex payload is displayed

---

## Reference Projects

These open-source projects implement GSM 03.48 or OTA platforms and are useful as cross-reference implementations, additional test vector sources, and implementation guidance.

### GSM 03.48 Implementations

**opentelecoms-org/gsm0348** (Java)
https://github.com/opentelecoms-org/gsm0348

Fork/continuation of the original gsm0348 library. More actively maintained than the version used in the existing MessageServer (`ru.tapublog.lib.gsm0348` v1.2.4). Useful for:
- Cross-referencing our golden test vectors against a second independent Java implementation
- Checking for bug fixes in SPI/KIc/KID encoding that may affect our Go port
- The test suite in this repo contains additional test vectors we can extract

**TapuGithub/gsm0348** (Java)
https://github.com/TapuGithub/gsm0348

The original library by the same author as the version in our `pom.xml`. This is the canonical source for understanding how `PacketBuilderImpl.buildCommandPacket` works internally — specifically the order of operations for MAC computation (header fields included in MAC input) and the encryption scope (MAC + padded data, not header). Reading the source of `PacketBuilderImpl` is essential for getting the Go implementation right, particularly:
- `buildCommandPacket()` in `gsm0348-impl/src/main/java/.../PacketBuilderImpl.java` — the exact byte assembly order
- `CryptoUtil` — the MAC algorithm implementation (ISO 9797-1 variant used)
- How `SecurityBytesType.WITH_LENGHTS_AND_UDHL` affects the CPL calculation

**onomondo/onomondo-uicc** (TypeScript/JavaScript)
https://github.com/onomondo/onomondo-uicc

A modern TypeScript implementation of UICC/SIM OTA including 03.48. Useful for:
- A third independent implementation to cross-reference against (different language, different authors)
- Clean, well-documented code that's easier to read than the Java gsm0348 source
- Their test suite provides additional test vectors in a different format
- Covers AES-based security (which our system may need in the future for newer SIM cards)
- Includes SIM filesystem operations (READ BINARY, UPDATE BINARY, etc.) that could inform future API extensions

### OTA Platform References

**Osmocom pySim / SIM Card OTA** (Python)
https://projects.osmocom.org/projects/pysim/wiki/SIM_Card_OTA

Part of the Osmocom open-source mobile communications project. The pySim OTA documentation and code cover:
- Practical OTA command examples with real SIM cards (not just spec-level descriptions)
- SMPP PDU field values that work with various SMSC vendors (valuable for our SMPP configuration)
- Concatenated SMS handling for OTA in the real world
- The wiki page explains common pitfalls (wrong DCS, wrong PID, counter sync issues)
- The Python implementation can serve as yet another cross-reference for 03.48 packet building

### How to Use These References

1. **During Phase 2 (03.48 implementation):** Read `TapuGithub/gsm0348` `PacketBuilderImpl.java` line-by-line while implementing the Go equivalent. Cross-reference ambiguous byte ordering against `onomondo-uicc` TypeScript and `opentelecoms-org/gsm0348`.

2. **For additional test vectors:** Extract test cases from `opentelecoms-org/gsm0348`'s test suite and `onomondo-uicc`'s test files. Add these as additional entries in `testdata/test_vectors.json` (manually translated to our JSON format). This gives us vectors from 3+ independent sources.

3. **For SMPP field validation:** Use the Osmocom pySim wiki to verify our `ProtocolID`, `DataCoding`, and `ESMClass` values against what's known to work with real SMSCs.

4. **For AES support (future):** When adding AES-based card profiles, use `onomondo-uicc` as the primary reference — it has clean AES-CBC implementations and test vectors that the older Java libraries lack.

---

## Infrastructure (Docker Compose)

```yaml
version: '3.8'
services:
  kafka:
    image: apache/kafka:3.7.0
    ports:
      - "9092:9092"
    environment:
      KAFKA_NODE_ID: 1
      KAFKA_PROCESS_ROLES: broker,controller
      KAFKA_LISTENERS: PLAINTEXT://0.0.0.0:9092,CONTROLLER://0.0.0.0:9093
      KAFKA_ADVERTISED_LISTENERS: PLAINTEXT://kafka:9092
      KAFKA_CONTROLLER_QUORUM_VOTERS: 1@kafka:9093
      KAFKA_CONTROLLER_LISTENER_NAMES: CONTROLLER
      KAFKA_OFFSETS_TOPIC_REPLICATION_FACTOR: 1
      KAFKA_NUM_PARTITIONS: 3

  postgres:
    image: postgres:16-alpine
    ports:
      - "5432:5432"
    environment:
      POSTGRES_USER: ota
      POSTGRES_PASSWORD: ota_secret
      POSTGRES_DB: ota_platform
    volumes:
      - pgdata:/var/lib/postgresql/data

  ota-manager:
    build:
      context: .
      dockerfile: cmd/ota-manager/Dockerfile
    ports:
      - "8080:8080"
    environment:
      DATABASE_URL: postgres://ota:ota_secret@postgres:5432/ota_platform?sslmode=disable
      KAFKA_BROKERS: kafka:9092
    depends_on:
      - kafka
      - postgres

  sms-sender:
    build:
      context: .
      dockerfile: cmd/sms-sender/Dockerfile
    environment:
      KAFKA_BROKERS: kafka:9092
      SMPP_HOST: mock-smsc
      SMPP_PORT: 2775
      SMPP_SYSTEM_ID: ota_user
      SMPP_PASSWORD: ota_pass
      SMPP_SOURCE_ADDR: "357"
    depends_on:
      - kafka
      - mock-smsc

  mock-smsc:
    build:
      context: .
      dockerfile: cmd/mock-smsc/Dockerfile
    ports:
      - "2775:2775"

  web:
    build:
      context: ./web
      dockerfile: Dockerfile
    ports:
      - "3000:3000"
    environment:
      NEXT_PUBLIC_API_URL: http://ota-manager:8080
      NEXT_PUBLIC_WS_URL: ws://ota-manager:8080
    depends_on:
      - ota-manager

volumes:
  pgdata:
```

---

## Dependencies

### Go (Backend)

```
go get github.com/gin-gonic/gin                     # HTTP API
go get github.com/gorilla/websocket                  # WebSocket support for live updates
go get github.com/confluentinc/confluent-kafka-go/v2 # Kafka (CGo, needs librdkafka)
go get gorm.io/gorm                                  # ORM
go get gorm.io/driver/postgres                       # Postgres driver
go get github.com/linxGnu/gosmpp                     # SMPP client (actively maintained)
go get github.com/ajankovic/smpp                     # SMPP server (for mock SMSC)
go get github.com/golang-migrate/migrate/v4          # DB migrations
go get github.com/google/uuid                        # UUIDs
go get go.uber.org/zap                               # Structured logging
```

If CGo is problematic (e.g., cross-compilation, Windows dev), use `github.com/segmentio/kafka-go` instead of confluent-kafka-go — pure Go, no librdkafka dependency.

### Frontend (Next.js)

```json
{
  "dependencies": {
    "next": "^14.2",
    "react": "^18.3",
    "react-dom": "^18.3",
    "@tanstack/react-query": "^5",
    "@tanstack/react-table": "^8",
    "recharts": "^2.12",
    "react-hook-form": "^7",
    "@hookform/resolvers": "^3",
    "zod": "^3.23",
    "tailwindcss": "^3.4",
    "class-variance-authority": "^0.7",
    "clsx": "^2",
    "tailwind-merge": "^2",
    "lucide-react": "^0.400",
    "@radix-ui/react-dialog": "^1",
    "@radix-ui/react-dropdown-menu": "^2",
    "@radix-ui/react-select": "^2",
    "@radix-ui/react-tabs": "^1",
    "@radix-ui/react-toast": "^1",
    "@monaco-editor/react": "^4.6",
    "date-fns": "^3",
    "papaparse": "^5"
  },
  "devDependencies": {
    "typescript": "^5",
    "@playwright/test": "^1.44"
  }
}
```

shadcn/ui components are installed via the `npx shadcn-ui@latest add` CLI — they're copied into `web/components/ui/` as source files, not npm dependencies.

---

## Comparison with Existing Java System

The existing Java MessageServer is a working 03.48 secure channel implementation used as a reference for cryptographic correctness. It is not a reference for architecture, infrastructure, or operational tooling.

| Aspect | Existing (Java MessageServer) | New (Go OTA Platform) |
|--------|-------------------------------|----------------------|
| UI | None (API-only, Swagger docs) | Full web UI — dashboard, campaigns, card inventory, CAP management, monitoring |
| State | In-memory HashMaps (lost on restart) | PostgreSQL (persistent) |
| Transport | HTTP to Jasmin (HTTP→SMPP bridge) | Direct SMPP |
| Security lib | gsm0348 Java library (v1.2.4) | Custom Go `pkg/gsm0348`, validated against Java |
| Batch ops | None (single-card API calls) | Campaign-based with per-card progress tracking, scheduling, retry |
| Async | Synchronous (blocks on HTTP to Jasmin) | Kafka-decoupled, fully async |
| Real-time | None | WebSocket live updates for campaign progress and system events |
| Scaling | Single JVM | Multiple consumer instances per Kafka partition |
| Counter storage | Per-MSISDN (single counter per card) | Per-card-per-TAR (correct per spec) |
| Profiles | Hardcoded in Java (`createProfiles()`) | Database-driven, API-managed with UI forms |
| MO/PoR | Supported via Jasmin MO callback | Supported via SMPP deliver_sm + Kafka |
| GlobalPlatform | Supported (CAP load, install, delete) | Ported to `pkg/globalplatform` with CAP library UI |
| Card management | None (cards auto-discovered from external SIMM API) | Full inventory with search, groups, CSV import, per-card history |
| Monitoring | Spring Actuator (basic) | Dedicated monitoring pages — system health, message explorer, error dashboard |
| Testing | Single empty test (`contextLoads`) | Golden vectors, unit tests, integration tests, Playwright E2E, load tests |
