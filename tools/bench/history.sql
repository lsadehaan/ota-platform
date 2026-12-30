-- One old campaign over all cards, finished :age days ago, as the engine would have left it: three states and one
-- message per card. psql variables: n (number of the campaign), age (days).
\set ON_ERROR_STOP on
SET synchronous_commit = off;
SELECT gen_random_uuid() AS camp, now() - make_interval(days => :age) AS t0 \gset
INSERT INTO campaigns (id, name, status, campaign_type, max_attempts, created_at, started_at, completed_at, updated_at)
VALUES (:'camp', 'history-' || :n, 'completed', 'rfm', 1, :'t0', :'t0', :'t0'::timestamptz + interval '4 minutes', :'t0');
INSERT INTO campaign_targets (campaign_id, card_id, created_at) SELECT :'camp', id, :'t0' FROM cards;
CREATE TEMP TABLE c AS
    SELECT id AS card_id, msisdn, gen_random_uuid() AS msg,
           :'t0'::timestamptz + (row_number() OVER ()) * interval '1 millisecond' AS at FROM cards;
INSERT INTO message_history (id, campaign_id, card_id, direction, status, raw_payload, secured_payload, counter_hex,
                             smpp_message_id, dlr_status, msisdn, created_at, updated_at)
SELECT msg, :'camp', card_id, 'MT', 'submitted', decode(repeat('a5', 24), 'hex'), decode(repeat('5a', 64), 'hex'),
       '0000000001', replace(gen_random_uuid()::text, '-', ''), 'DELIVRD', msisdn, at, at + interval '100 milliseconds' FROM c;
INSERT INTO card_execution_states (card_id, campaign_id, status, current_step, retry_count, last_msg_id, transition_seq,
                                   updated_at, counter)
SELECT card_id, :'camp', s.status, 1, 0, CASE WHEN s.seq > 0 THEN msg END, s.seq, at + s.seq * interval '100 milliseconds', s.seq
FROM c, (VALUES (0, 'pending'), (1, 'awaiting_dlr'), (2, 'completed')) AS s(seq, status);
