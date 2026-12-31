-- 018: the engine keeps its cards in memory
-- (docs/design/engine-storage-and-scaling.md).
--
-- An engine registers itself with a new id at every start and owns card
-- groups. Every statement that stores card states locks its row in engines:
-- without the row nothing is stored, and so nothing is sent. An engine whose
-- claim has expired can be removed; that waits for its statements under way.
CREATE TABLE engines (
    id         UUID        PRIMARY KEY,
    name       TEXT        NOT NULL,
    started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL
);

CREATE TABLE engine_groups (
    card_group SMALLINT PRIMARY KEY,
    engine_id  UUID REFERENCES engines(id) ON DELETE SET NULL
);
INSERT INTO engine_groups (card_group) SELECT generate_series(0, 255);

-- Goes up when a campaign gets cards to send that its engines do not know
-- yet: at the start and when failed cards are retried.
ALTER TABLE campaigns ADD COLUMN work_rev BIGINT NOT NULL DEFAULT 0;

-- Which campaign a card is in, and the cards still to send: the engine's
-- memory now, loaded from card_states.
DROP TABLE card_leases, campaign_shards;
