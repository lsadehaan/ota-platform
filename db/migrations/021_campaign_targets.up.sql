-- 021: the targets of a campaign are written only by the transaction that creates
-- the campaign, and no campaign is deleted. Looking the campaign up again for
-- each card took a quarter of the time to create a campaign of millions of
-- cards.
ALTER TABLE campaign_targets DROP CONSTRAINT campaign_targets_campaign_id_fkey;
