-- One old campaign over all cards, finished :age days ago, as the engine would have left it: three states and three
-- message events per card. psql variables: n (number of the campaign), age (days).
\set ON_ERROR_STOP on
SET synchronous_commit = off;
SELECT gen_random_uuid() AS camp, now() - make_interval(days => :age) AS t0 \gset
INSERT INTO campaigns (id, name, status, campaign_type, max_attempts, created_at, started_at, completed_at, updated_at)
VALUES (:'camp', 'history-' || :n, 'completed', 'rfm', 1, :'t0', :'t0', :'t0'::timestamptz + interval '4 minutes', :'t0');
INSERT INTO campaign_targets (campaign_id, card_id, created_at) SELECT :'camp', id, :'t0' FROM cards;
-- Message ids are UUIDv7: the time in milliseconds, then random.
CREATE TEMP TABLE c AS
    SELECT card_id, msisdn, at, (lpad(to_hex(floor(extract(epoch FROM at) * 1000)::bigint), 12, '0') || '7'
                                 || substr(replace(gen_random_uuid()::text, '-', ''), 14))::uuid AS msg
    FROM (SELECT id AS card_id, msisdn, :'t0'::timestamptz + (row_number() OVER ()) * interval '1 millisecond' AS at FROM cards) x;
INSERT INTO message_events (message_id, sent_at, event_at, event, part, parts, card_id, campaign_id, direction, msisdn, counter_hex,
                            raw_payload, secured_payload, status, smpp_message_id, dlr_status)
SELECT msg, message_time(msg), at + e.after, e.event, e.part, e.parts, card_id, :'camp', e.direction, CASE e.event WHEN 0 THEN msisdn END,
       CASE e.event WHEN 0 THEN '0000000001' END, CASE e.event WHEN 0 THEN decode(repeat('a5', 24), 'hex') END,
       CASE e.event WHEN 0 THEN decode(repeat('5a', 64), 'hex') END, e.status,
       CASE e.event WHEN 1 THEN replace(gen_random_uuid()::text, '-', '') END, e.dlr
FROM c, (VALUES (0::smallint, 0::smallint, NULL::smallint, interval '0', 'MT', 'sent', NULL),
                (1, 1, 1, interval '10 milliseconds', NULL, 'submitted', NULL),
                (3, 0, NULL, interval '100 milliseconds', NULL, NULL, 'DELIVRD')) AS e(event, part, parts, after, direction, status, dlr);
INSERT INTO card_states (campaign_id, card_group, card_id, transition_seq, updated_at, status, current_step, last_msg_id, counter)
SELECT :'camp', card_group(card_id), card_id, s.seq, at + s.seq * interval '100 milliseconds', s.status, 1,
       CASE WHEN s.seq > 0 THEN msg END, s.seq
FROM c, (VALUES (0, 'pending'), (1, 'awaiting_dlr'), (2, 'completed')) AS s(seq, status);
