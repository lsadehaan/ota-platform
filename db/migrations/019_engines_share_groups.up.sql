-- 019: several engines share the card groups
-- (docs/design/engine-storage-and-scaling.md).
--
-- An engine's row says which groups it owns, and every statement that stores
-- card states locks that row and requires their groups in it. Giving a group
-- to another engine changes the row, which waits for the statements under way
-- and is seen by all later ones: a card has one engine at every moment, also
-- while groups move between engines that are both alive.
ALTER TABLE engines
    ADD COLUMN url    TEXT       NOT NULL DEFAULT '',   -- for the calls of other engines; '' shares with nobody
    ADD COLUMN ready  BOOLEAN    NOT NULL DEFAULT true, -- false: it cannot send now, others take its groups
    ADD COLUMN groups SMALLINT[] NOT NULL DEFAULT '{}';
DROP TABLE engine_groups;
