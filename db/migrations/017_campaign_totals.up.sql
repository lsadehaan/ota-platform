-- 017: the progress of a campaign as stored numbers, instead of counting the
-- latest state of every card each time (docs/design/engine-storage-and-scaling.md).
--
-- One row per campaign and card group. It changes in the same statement as
-- card_states. closed: the campaign was aborted, no state is added any more.
CREATE TABLE campaign_totals (
    campaign_id UUID     NOT NULL REFERENCES campaigns(id) ON DELETE CASCADE,
    card_group  SMALLINT NOT NULL,
    closed      BOOLEAN  NOT NULL DEFAULT false,
    pending     INTEGER  NOT NULL DEFAULT 0,
    queued      INTEGER  NOT NULL DEFAULT 0,
    in_progress INTEGER  NOT NULL DEFAULT 0,
    completed   INTEGER  NOT NULL DEFAULT 0,
    failed      INTEGER  NOT NULL DEFAULT 0,
    unknown     INTEGER  NOT NULL DEFAULT 0,
    skipped     INTEGER  NOT NULL DEFAULT 0,
    PRIMARY KEY (campaign_id, card_group)
) WITH (fillfactor = 25, autovacuum_vacuum_scale_factor = 0.5, autovacuum_analyze_scale_factor = 10);

INSERT INTO campaign_totals (campaign_id, card_group, closed, pending, queued, in_progress, completed, failed, unknown, skipped)
SELECT c.id, l.card_group, c.status = 'aborted',
       count(*) FILTER (WHERE l.status = 'pending'),
       count(*) FILTER (WHERE l.status = 'queued'),
       count(*) FILTER (WHERE l.status IN ('awaiting_dlr', 'awaiting_por', 'awaiting_session', 'in_session')),
       count(*) FILTER (WHERE l.status = 'completed'),
       count(*) FILTER (WHERE l.status = 'failed'),
       count(*) FILTER (WHERE l.status = 'unknown'),
       count(*) FILTER (WHERE l.status = 'skipped')
FROM campaigns c CROSS JOIN LATERAL campaign_cards(c.id, COALESCE(c.started_at, c.created_at) - INTERVAL '1 hour') l
GROUP BY c.id, l.card_group;

DROP VIEW campaign_stats;
CREATE VIEW campaign_stats AS
SELECT campaign_id,
       sum(pending + queued + in_progress + completed + failed + unknown + skipped) AS total,
       sum(pending) AS pending, sum(queued) AS queued, sum(in_progress) AS in_progress, sum(completed) AS completed,
       sum(failed) AS failed, sum(skipped) AS skipped, sum(unknown) AS unknown
FROM campaign_totals
GROUP BY campaign_id;
