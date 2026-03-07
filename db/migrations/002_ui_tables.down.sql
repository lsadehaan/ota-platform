DROP INDEX IF EXISTS idx_dashboard_kpis_single_row;
DROP MATERIALIZED VIEW IF EXISTS dashboard_kpis;

ALTER TABLE campaigns DROP CONSTRAINT IF EXISTS fk_campaigns_script;
ALTER TABLE campaigns DROP CONSTRAINT IF EXISTS fk_campaigns_cap_file;

DROP TABLE IF EXISTS card_group_members;
DROP TABLE IF EXISTS card_groups;
DROP TABLE IF EXISTS scripts;
DROP TABLE IF EXISTS cap_files;
