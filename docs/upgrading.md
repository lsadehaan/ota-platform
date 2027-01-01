# Upgrading

What an upgrade changes in a system that is in use. Make a backup of the database first: there are no steps back.

## Migration 020: card results are kept for 13 months

Until now card results were kept for ever unless an admin had set a period. Now the default is 397 days (13 months) after the
end of the campaign.

| Your setting before the upgrade | After it |
|---|---|
| 0, never changed | 397 days. **Nothing is deleted in the first 7 days** |
| 0, set by an admin who had a period before (audit trail) | 0, for ever |
| a number of days | the same number. Now counted from the end of the campaign, so results stay longer than before |

**What gets deleted**, from 7 days after the migration on and then every hour, whole days at a time: the card list with
status, error and PoR, the export of the results and the retry of failed cards, of campaigns that ended more than 397 days ago.
**What stays**: the campaign, its commands, its totals and all SMS in the message log (that setting does not change). Running and
paused campaigns lose nothing.

To see before the upgrade which campaigns that will be:

```sql
SELECT id, name, status, started_at, completed_at FROM campaigns
WHERE status NOT IN ('draft', 'scheduled', 'running', 'paused')
  AND COALESCE(completed_at, updated_at) < now() - INTERVAL '390 days'
ORDER BY started_at;
```

To keep them, change **Card results kept for (days)** on the page Settings within the 7 days (0 is for ever), or export the
results of these campaigns. The page shows when the first deletion is due. Each deletion is in the audit trail as
`card_results.delete`, with the number of campaigns.

To decide before the engine starts, run this after `db-migrate`:

```sql
UPDATE engine_settings SET card_state_retention_days = 0, card_state_retention_from = NULL;
```

## Rate limits count SMS, not commands

The rate cap of the SMSC link and the throttle of a campaign now count each SMS of a long command. Before, a command in three
SMS counted once. If you set the cap to the SMSC rate divided by the parts of your longest command, set it to the full rate
after the upgrade. Otherwise long commands go out too slowly. Commands that fit in one SMS are sent as before.

## Migration 022: derivation methods are scripts

A PSK that is computed from a master key now comes from a script stored in the database
([key-derivation.md](key-derivation.md)). The Go interface for it (`keystore.RegisterDeriver`) is gone, and so are the card
fields `psk_deriver` and `psk_master_key_ref`; the API has `psk_method` and `psk_master_keys`.

Nothing to do unless you built an engine with a deriver of your own. Then the migration stops as long as cards use it. Write
the method as a script with test vectors, note the settings of these cards, set them to `psk_source` `stored` before the
upgrade, and to the new method after it. Between the two they cannot open a session.

## Migration 023: an SMS has at most 140 bytes

`buffer_size` of a profile is the size of one SMS. It was 180 by default and accepted up to 65,535, so a command packet of 138 to 177
bytes went out as one SMS that no network can deliver. The migration sets larger values to 140, and the API now accepts 9 to
140. Such commands take two SMS from now on. Check `max_concat_sms` of profiles that allow only one.

## The engine follows the load of the SMSC

The engine binds with SMPP 5.0 and holds SMS back while the SMSC reports that it is full ([design](design/load-control.md)).

- **Upgrade go-smsc first**, to a version with `congestion_state` (see its changelog). With an older one, or another SMSC that does not
  report its load, **the engine sends nothing until an admin sets a rate cap** on the page SMSC link.
- A rate cap that was only there to keep go-smsc from filling up can go.
- Cards whose phone is switched off no longer end after two minutes. They wait until the phone is back or go-smsc gives up, after
  a day unless configured otherwise, and the campaign is running until then.
- For an SMSC that refuses SMPP 5.0 binds set `SMPP_VERSION=3.4` and a rate cap.
