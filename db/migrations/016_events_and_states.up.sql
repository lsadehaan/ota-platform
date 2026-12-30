-- 016: the message log and the card states become hypertables that are only
-- ever added to (docs/design/engine-storage-and-scaling.md).
--
-- * message_events replaces message_history: one row per event of a message,
--   no updates. All rows of a message have the message's own time (sent_at)
--   and so are in one chunk. The time is part of the message id (UUIDv7).
-- * card_states replaces card_execution_states: a hypertable with one index.
-- * Both compress after 8 days. The engine drops old chunks (retention).
--
-- Stop every engine first. The data is converted once; messages get new ids.
-- There is no down migration: restore a backup to go back.

-- The time in a message id (Go: msgid.Time).
CREATE OR REPLACE FUNCTION message_time(id uuid) RETURNS timestamptz
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT to_timestamp(('x' || translate(left(id::text, 13), '-', ''))::bit(48)::bigint / 1000.0)
$$;

-- The group of a card, 0 to 255 (Go: cardgroup.Of).
CREATE OR REPLACE FUNCTION card_group(card uuid) RETURNS smallint
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
    SELECT (get_byte(uuid_send(card), 0) # get_byte(uuid_send(card), 15))::smallint
$$;

CREATE TABLE message_events (
    message_id      UUID        NOT NULL,
    sent_at         TIMESTAMPTZ NOT NULL,           -- message_time(message_id)
    event_at        TIMESTAMPTZ NOT NULL,
    event           SMALLINT    NOT NULL CHECK (event BETWEEN 0 AND 6),
    part            SMALLINT    NOT NULL DEFAULT 0, -- accepted, part_receipt: the SMS of a long message, from 1
    card_id         UUID        NOT NULL,
    campaign_id     UUID,
    -- Event 0 only: what was sent or received.
    direction       TEXT,
    msisdn          TEXT,
    counter_hex     TEXT,
    raw_payload     BYTEA,
    secured_payload BYTEA,
    mt_id           UUID,                           -- MO: the MT it answers
    transport       TEXT,                           -- MO: deliver_report or mo_sms
    -- What the event says; NULL: nothing about it.
    status          TEXT,
    error_code      TEXT,
    smpp_message_id TEXT,                           -- accepted: the SMSC's id of the part
    parts           SMALLINT,                       -- accepted: SMS of the message
    dlr_status      TEXT,
    deliver_report  BYTEA,
    serving_node    TEXT,
    mo_id           UUID,                           -- answer: the MO with it
    por             JSONB
);
COMMENT ON COLUMN message_events.event IS
    '0 made (MT) or received (MO), 1 accepted by the SMSC, 2 receipt of one part, 3 receipt of the message, 4 answer of the card, 5 timeout, 6 not sent';
SELECT create_hypertable('message_events', by_range('sent_at', INTERVAL '1 day'), create_default_indexes => false);

CREATE TABLE card_states (
    campaign_id    UUID        NOT NULL,
    card_group     SMALLINT    NOT NULL,            -- card_group(card_id)
    card_id        UUID        NOT NULL,
    transition_seq BIGINT      NOT NULL,
    updated_at     TIMESTAMPTZ NOT NULL,
    status         TEXT        NOT NULL CHECK (status IN ('pending', 'queued', 'awaiting_dlr', 'awaiting_por',
                       'awaiting_session', 'in_session', 'completed', 'failed', 'unknown', 'skipped')),
    current_step   INTEGER     NOT NULL DEFAULT 0,
    retry_count    INTEGER     NOT NULL DEFAULT 0,
    counter        BIGINT      NOT NULL DEFAULT 0,
    last_msg_id    UUID,
    last_error     TEXT        NOT NULL DEFAULT '',
    may_have_run   TEXT        NOT NULL DEFAULT '',
    por            JSONB
);
SELECT create_hypertable('card_states', by_range('updated_at', INTERVAL '1 day'), create_default_indexes => false);

-- Convert. A message's new id: its time, then what the old id had.
CREATE TEMP TABLE message_ids ON COMMIT DROP AS
SELECT id AS old, (lpad(to_hex(floor(extract(epoch FROM created_at) * 1000)::bigint), 12, '0') || '7'
                   || substr(replace(id::text, '-', ''), 14))::uuid AS new
FROM message_history;
ANALYZE message_ids;

INSERT INTO message_events (message_id, sent_at, event_at, event, card_id, campaign_id, direction, msisdn, counter_hex,
                            raw_payload, secured_payload, mt_id, transport, status, error_code, por)
SELECT i.new, message_time(i.new), message_time(i.new), 0, m.card_id, m.campaign_id, m.direction, m.msisdn, m.counter_hex,
       m.raw_payload, m.secured_payload, mt.new, CASE WHEN m.direction = 'MO' THEN m.transport END,
       CASE WHEN m.direction = 'MO' THEN m.status ELSE 'sent' END,
       CASE WHEN m.direction = 'MO' THEN m.error_code END, CASE WHEN m.direction = 'MO' THEN m.por END
FROM message_history m JOIN message_ids i ON i.old = m.id
LEFT JOIN message_ids mt ON mt.old = m.mt_id;

INSERT INTO message_events (message_id, sent_at, event_at, event, part, parts, card_id, campaign_id, status, smpp_message_id)
SELECT i.new, message_time(i.new), m.created_at, 1, 1, 1, m.card_id, m.campaign_id, 'submitted', m.smpp_message_id
FROM message_history m JOIN message_ids i ON i.old = m.id
WHERE m.direction = 'MT' AND m.smpp_message_id IS NOT NULL;

-- Everything an old row knew after its submit goes to one event.
INSERT INTO message_events (message_id, sent_at, event_at, event, card_id, campaign_id, status, error_code, dlr_status,
                            deliver_report, serving_node, mo_id, por)
SELECT i.new, message_time(i.new), greatest(m.updated_at, m.created_at + INTERVAL '1 millisecond'),
       CASE WHEN m.por IS NOT NULL OR m.mo_id IS NOT NULL THEN 4 WHEN m.dlr_status IS NOT NULL THEN 3
            WHEN m.status = 'timeout' THEN 5 ELSE 6 END,
       m.card_id, m.campaign_id, m.status, m.error_code, m.dlr_status, m.deliver_report, m.serving_node, mo.new, m.por
FROM message_history m JOIN message_ids i ON i.old = m.id
LEFT JOIN message_ids mo ON mo.old = m.mo_id
WHERE m.direction = 'MT' AND (m.por IS NOT NULL OR m.mo_id IS NOT NULL OR m.dlr_status IS NOT NULL
      OR m.status NOT IN ('sent', 'submitted'));

-- The states of a campaign are looked for from its start on.
UPDATE campaigns c SET started_at = s.first
FROM (SELECT campaign_id, min(updated_at) AS first FROM card_execution_states GROUP BY campaign_id) s
WHERE s.campaign_id = c.id AND (c.started_at IS NULL OR c.started_at > s.first);

INSERT INTO card_states (campaign_id, card_group, card_id, transition_seq, updated_at, status, current_step, retry_count,
                         counter, last_msg_id, last_error, may_have_run, por)
SELECT s.campaign_id, card_group(s.card_id), s.card_id, s.transition_seq, s.updated_at, s.status, s.current_step, s.retry_count,
       s.counter, COALESCE(i.new, s.last_msg_id), COALESCE(s.last_error, ''),
       CASE WHEN s.may_have_run = '' THEN '' ELSE
           (SELECT string_agg(COALESCE(r.new::text, u.id), ',' ORDER BY u.n)
            FROM unnest(string_to_array(s.may_have_run, ',')) WITH ORDINALITY AS u(id, n)
            LEFT JOIN message_ids r ON r.old = u.id::uuid) END,
       s.por
FROM card_execution_states s LEFT JOIN message_ids i ON i.old = s.last_msg_id;

UPDATE scp81_sessions s SET trigger_msg_id = i.new FROM message_ids i WHERE i.old = s.trigger_msg_id;

DROP VIEW campaign_stats, campaign_card_latest;
DROP TABLE message_history, card_execution_states, sms_submission_ledger;

-- An event has the time it happened, so writing it again changes nothing.
CREATE UNIQUE INDEX message_events_key ON message_events (message_id, event, part, event_at, sent_at);
CREATE INDEX message_events_recent ON message_events (sent_at DESC) WHERE event = 0;
CREATE INDEX message_events_campaign ON message_events (campaign_id, sent_at DESC) WHERE event = 0;
CREATE INDEX message_events_card ON message_events (card_id, sent_at DESC) WHERE event = 0;
CREATE INDEX message_events_smsc ON message_events (smpp_message_id, sent_at DESC) WHERE smpp_message_id IS NOT NULL;
CREATE UNIQUE INDEX card_states_key ON card_states (campaign_id, card_group, card_id, transition_seq, updated_at);

ALTER TABLE message_events SET (timescaledb.compress, timescaledb.compress_segmentby = 'campaign_id',
    timescaledb.compress_orderby = 'message_id, event, part, event_at, sent_at');
ALTER TABLE card_states SET (timescaledb.compress, timescaledb.compress_segmentby = 'campaign_id',
    timescaledb.compress_orderby = 'card_group, card_id, transition_seq, updated_at');
SELECT add_compression_policy('message_events', INTERVAL '8 days');
SELECT add_compression_policy('card_states', INTERVAL '8 days');

-- The messages with what their events say together: per column the last value
-- that was set. The receipts of single parts are only for the gateway. Every
-- query names a lower bound for sent_at.
CREATE VIEW messages AS
SELECT b.message_id AS id, b.sent_at, b.campaign_id, b.card_id, b.direction, b.msisdn, b.counter_hex, b.raw_payload,
       b.secured_payload, b.mt_id, b.transport, e.*
FROM message_events b
CROSS JOIN LATERAL (
    SELECT last(status, event_at) FILTER (WHERE status IS NOT NULL)                 AS status,
           last(error_code, event_at) FILTER (WHERE error_code IS NOT NULL)         AS error_code,
           first(smpp_message_id, part) FILTER (WHERE smpp_message_id IS NOT NULL)  AS smpp_message_id,
           last(dlr_status, event_at) FILTER (WHERE dlr_status IS NOT NULL)             AS dlr_status,
           last(deliver_report, event_at) FILTER (WHERE deliver_report IS NOT NULL) AS deliver_report,
           last(serving_node, event_at) FILTER (WHERE serving_node IS NOT NULL)     AS serving_node,
           last(mo_id, event_at) FILTER (WHERE mo_id IS NOT NULL)                   AS mo_id,
           last(por, event_at) FILTER (WHERE por IS NOT NULL)                       AS por,
           max(event_at)                                                            AS updated_at
    FROM message_events m WHERE m.message_id = b.message_id AND m.sent_at = b.sent_at AND m.event <> 2
) e
WHERE b.event = 0;

-- The latest state of each card of a campaign. since is a lower bound for
-- updated_at: the campaign's start less an hour (clocks differ), as a value,
-- so that older chunks are left out. To read one card, name its group too:
-- WHERE card_group = card_group(<card>) AND card_id = <card>.
CREATE OR REPLACE FUNCTION campaign_cards(campaign uuid, since timestamptz) RETURNS SETOF card_states
LANGUAGE sql STABLE PARALLEL SAFE AS $$
    SELECT DISTINCT ON (s.card_group, s.card_id) s.* FROM card_states s
    WHERE s.campaign_id = campaign AND s.updated_at >= since
    ORDER BY s.card_group, s.card_id, s.transition_seq DESC, s.updated_at DESC
$$;

CREATE VIEW campaign_stats AS
SELECT c.id AS campaign_id,
       count(*)                                                                 AS total,
       count(*) FILTER (WHERE l.status = 'pending')                               AS pending,
       count(*) FILTER (WHERE l.status = 'queued')                                AS queued,
       count(*) FILTER (WHERE l.status IN ('awaiting_dlr', 'awaiting_por',
                                         'awaiting_session', 'in_session'))     AS in_progress,
       count(*) FILTER (WHERE l.status = 'completed')                             AS completed,
       count(*) FILTER (WHERE l.status = 'failed')                                AS failed,
       count(*) FILTER (WHERE l.status = 'skipped')                               AS skipped,
       count(*) FILTER (WHERE l.status = 'unknown')                               AS unknown
FROM campaigns c CROSS JOIN LATERAL campaign_cards(c.id, COALESCE(c.started_at, c.created_at) - INTERVAL '1 hour') l
GROUP BY c.id;

-- The campaigns of a card. The index this replaces was the primary key again.
DROP INDEX idx_campaign_targets_campaign_card;
CREATE INDEX campaign_targets_card ON campaign_targets (card_id);

-- How long card states are kept, 0 for ever. A campaign keeps its totals.
ALTER TABLE engine_settings ADD COLUMN card_state_retention_days INTEGER NOT NULL DEFAULT 0
    CHECK (card_state_retention_days BETWEEN 0 AND 3650);

-- The campaign globe's triggers, if it is on (geo/switch.go).
DO $$
BEGIN
    IF (SELECT campaign_globe FROM engine_settings WHERE id = 1) THEN
        CREATE TRIGGER card_states_geo AFTER INSERT ON card_states REFERENCING NEW TABLE AS new_states
            FOR EACH STATEMENT EXECUTE FUNCTION campaign_geo_enqueue_states();
        CREATE TRIGGER message_events_geo AFTER INSERT ON message_events
            FOR EACH ROW WHEN (NEW.serving_node IS NOT NULL) EXECUTE FUNCTION campaign_geo_enqueue_message();
    END IF;
END $$;
