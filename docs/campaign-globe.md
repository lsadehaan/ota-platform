# Campaign globe

A live view of an OTA campaign across millions of cards: where the cards are, how each area
is doing, and which areas fail clearly more often than the rest of the campaign (local
network issues). The API is in `api-v1.md` (Campaign globe); this document covers where
the positions come from, the data model, the detection and the web element.

The globe is optional and off by default: an admin turns it on in the engine's settings
(Settings, Campaign globe; `campaign_globe` in `PUT /settings`). Off, none of its work runs:
its two triggers do not exist, nothing is queued, the engine runs no projector and no
simulator, and its API answers 409 with `campaign_globe: "off"`. On, it costs the campaign
chain 5 to 8 per cent of its cards per second in the lab (telco-lab docs/perf-chain.md,
13 December 2026), mostly in Postgres. Turning it on creates the triggers and queues every
card of every campaign again, so the projector rebuilds the totals from the current states.

The browser never receives single cards. The engine keeps running totals per map cell and
outcome; a client asks for the cells of what it shows (at most 20,000) and then only for
the cells that changed. Single cards appear only in the list of one cell.

## Where a card's position comes from

Two sources, both stored per card and per campaign with the time they were seen. The radio
cell wins unless the serving switch was seen more than 6 hours later (the card moved).

| Source | Precision | How it arrives | Turned into a place by |
|---|---|---|---|
| Serving switch | region (a city or a few) | the SMSC's delivery receipt, vendor TLV 0x1402 | the switch table |
| Radio cell | a few hundred metres to a few km | the card's reply (PoR response data) | the radio cell table |

### Serving switch: TLV 0x1402 in the delivery receipt

When the SMSC delivers an MT over SS7 it first asks the HLR where the card is
(MAP SEND-ROUTING-INFO-FOR-SM). The answer names the serving MSC/VLR (or SGSN/MME) by its
global title. The SMSC passes it to the engine in the delivery receipt:

| Item | Value |
|---|---|
| PDU | `deliver_sm` with `esm_class` delivery receipt; on a failed submit also the `submit_sm_resp` |
| Tag | `0x1402` (vendor range; `0x1400` is the SMS-DELIVER-REPORT, `0x1401` the failure cause) |
| Value | the network node number of the routing answer as ASCII E.164 digits, 1 to 15 digits, no `+`, no padding |
| When | on every receipt where the routing answer was received, delivered or not; absent when the HLR gave no node (unknown subscriber, absent before routing) |

An SMSC that relays receipts from another SMSC passes the TLV on unchanged. The engine
keeps the digits only and ignores a value of more than 15 digits; it stores them in
`message_history.serving_node` (shown as `serving_node` on messages) and in
`card_locations.switch_gt`.

### Radio cell: PROVIDE LOCAL INFORMATION in the card's reply

The card can report its radio cell: a SIM toolkit applet runs PROVIDE LOCAL INFORMATION
(TS 102 223 6.4.15; qualifier 00 location information, optionally 06 access technology)
and returns the terminal's answer as the response data of a command in the campaign's
script. With a PoR that carries response data, the engine reads it from the PoR's
`response_data_hex`.

Contract for the applet command's response data: a list of COMPREHENSION-TLVs as the
terminal returned them, in any order:

| TLV | Tag | Value |
|---|---|---|
| Location Information | `13` or `93` | MCC/MNC (3 bytes, TS 24.008), LAC/TAC and cell id: 7 bytes GSM (LAC 2, CI 2), 9 bytes UTRAN (LAC 2, C-id 2, RNC-id 2) or E-UTRAN (TAC 2, ECI 28 bits + `F`), 11 bytes NG-RAN (TAC 3, NCI 36 bits + `F`) |
| Access Technology | `3F` or `BF` | optional; tells UTRAN from E-UTRAN for 9-byte values (TS 101 220: 03 UTRAN, 08 E-UTRAN, 0A NG-RAN) |

Anything else in the response data makes the engine skip the position (the card's outcome
still counts). The cell is named `mcc-mnc-area-cell` with UTRAN cells as
RNC-id × 65536 + C-id, which is how OpenCelliD numbers them.

### Import formats

Both tables are replaced as a whole by an upload (`POST /locations/switches`,
`POST /locations/cells`, admin). CSV with a header row; column names are case-insensitive
and may come in any order. A file with any bad row stores nothing; the answer lists the
problems by line. After an import every card already on a globe is placed again.

Switch table:

| Column | Also accepted | Value |
|---|---|---|
| `gt_prefix` | `gt`, `msc_gt`, `vlr_gt` | 1 to 15 digits; the longest matching prefix of a card's serving node wins |
| `name` | | the switch's name, shown in issues |
| `region` | | the region it serves; issues are also searched per region |
| `lat`, `lon` | | where to draw the cards it serves (the middle of its area) |

```
gt_prefix,name,region,lat,lon
5511991,MSC Sao Paulo 1,Sao Paulo,-23.55,-46.63
```

Radio cell table (OpenCelliD exports load as they are; extra columns are ignored):

| Column | Also accepted | Value |
|---|---|---|
| `mcc` | | 3 digits |
| `mnc` | `net` | 1 to 3 digits |
| `area` | `lac`, `tac` | LAC or TAC |
| `cell` | `ci`, `cid`, `cell_id`, `eci`, `nci` | cell id, numbered as above |
| `lat`, `lon` | | the cell's position |
| `radio` | | optional: GSM, UMTS, LTE, NR |
| `region` | | optional: the region of cards placed by this cell when their switch is unknown |

## Data model (migration 009)

| Table | Holds |
|---|---|
| `location_switches`, `location_cells` | the two operator tables |
| `card_locations` | per card: the last serving switch and radio cell with their times (newest wins, across campaigns) |
| `campaign_card_geo` | per card and campaign: outcome, switch, radio cell, how it was placed, its leaf S2 cell, region, card type, the `transition_seq` it reflects |
| `campaign_geo_cells` | running counts per campaign, level and S2 cell: one column per outcome, and `changed_seq` |
| `campaign_geo_regions`, `campaign_geo_totals` | the same per region (with a position sum for the region's centre) and per campaign (placed and not placed) |
| `campaign_geo_queue` | cards to look at again (no key: writers only append) |
| `simulations`, `simulation_sims`, `simulation_geo_*` | the simulator's own copies of the above |

Card state stays where it was (append-only `card_execution_states`). Two triggers append
to `campaign_geo_queue`: one per statement on `card_execution_states` (the batched state
writers) and one per row on `message_history` when `serving_node` is set. The projector in
the engine takes up to 20,000 queued cards at a time in one transaction (under an advisory
lock, so only one engine instance projects), reads each card's newest state, PoR and
serving node, classifies the outcome, places the card and applies the change to the
running counts as deltas (`n = n + delta`) at every level. Every changed count row gets the
next value of `geo_change_seq`, which is the cursor of the incremental cell reads.

Outcomes from the card state: `pending`, `activating`, `queued` are not started;
`in_progress`, `awaiting_*`, `in_session` waiting; `completed` done; `skipped` skipped;
`unknown` no reply; `failed` is refused when the PoR says so, not delivered when the
network did not deliver it, no reply when no receipt, PoR or admin session came in time, and
failed (other) otherwise.

Map cells are S2 cells (pure Go, `github.com/golang/geo`): equal-area within a factor of
about two, nested, and a range of leaf ids per cell, so a view is a handful of id ranges.
Levels 2, 4, 6, 8, 10 and 12 run from about 1,800 km to about 2 km across.

## Finding local issues

On every issue request (cached for 5 seconds), per failure kind (refused, no reply, not
delivered, other):

1. **Cells** at levels 8 (about 30 km) and 10 (about 8 km) with at least 30 settled cards
   and 8 failures of the kind are tested against the rate in the rest of the campaign: a
   one-sided Poisson test of the cell's failures given that rate, with a Bonferroni
   correction over all cells and kinds tested (family-wise false alarm level 0.001), and the
   cell's rate must be at least 3 times the rest.
2. Flagged cells that touch or contain each other join into one **area**; its centre is the
   centre of its cards, its size the cells it covers.
3. **Regions** (from the switch table) are tested the same way, so a switch problem shows
   up even for cards with no radio cell. A region already explained by an area is not listed
   again.
4. For the top issues the engine looks at what the failed cards **share**: the most
   common radio cell, serving switch, card type and region, with their share.

## The globe element

The web app's globe page and other apps use the same framework-free custom element,
served by the engine at `/ui/widgets.js` (an ES module, about 45 kB gzipped; the detailed
coastline `land-50m.json` beside it loads on first zoom; the coarse one is inside the
script; no map tiles and no outside requests).

```html
<link rel="stylesheet" href="lab-tokens.css">
<script type="module" src="/ui/widgets.js"></script>
<idnteq-ota-campaign-globe campaign="UUID"></idnteq-ota-campaign-globe>
```

| Attribute or member | Meaning |
|---|---|
| `campaign` / `simulation` | what to show; without either, the newest running campaign (else the newest one that has started), moving on to a newer one when it starts |
| `base` | the engine's base URL, absolute or relative to the page (`/p/<instance>/` behind the IDNTEQ console). Default: the folder above `widgets.js`, so it works behind a proxy under any base path |
| `instance` | the engine's instance id |
| `no-summary` | leaves out the ring and outcomes, for a host that shows `<idnteq-ota-campaign-overview>` beside it (`integration.md`) |
| `sim-link` | link of a card in a real campaign, `{id}` replaced by the card id |
| `cell-px` | smallest cell width in pixels before a finer level is asked for (default 4.5) |
| `authorization` (property) | value of the Authorization header; when unset the requests carry the site's cookies, for a proxy that adds the identity |
| `focusIssue(id)`, `showWorld()` | methods |
| `globe-summary`, `globe-issues`, `globe-cell`, `globe-error` | events (bubble out of the shadow root), detail as in the API |

It is styled only through the shared lab tokens (`--c-*`, `--f-*`, `--fs-*`, `--r-*`), the
same file the lab console uses (`web/styles/lab-tokens.css` is a copy). A simulation always
shows a "Simulated" band inside the element.

Drawing: an orthographic globe on a 2D canvas (sea, graticule, Natural Earth land from
`world-atlas`) with the cells as glowing point sprites in WebGL on top. A cell takes the
colour of its worst failure kind when that kind is clearly above the campaign rate (at least
2.5 times, 2 points and three standard deviations above), otherwise of what most of its
cards are doing. The level follows the zoom (cells at least about 4.5 px wide). `window.__globe.stats` gives the frame
count and draw time for measurements.

Embedded mode (`?embed=1`, or `X-Idnteq-Embed: 1` on the request) leaves out the console's
sidebar and top bar, for an app that frames the console page.

## Simulator

`POST /simulations` creates up to 10 million made-up SIMs spread over about 180 populated
places (weighted), each with a radio cell, a serving switch (`1999NNNSS`, which is not a
real numbering range), a region (`Region N`) and a card type (`Batch A` to `Batch E`). They
are written with COPY into `simulation_sims` (about a minute per million on the lab box),
then a ticker sends them at the given rate and settles them 25 seconds later with outcomes
drawn from base rates (not delivered 3% times a per-place factor, no reply 1.2%, refused
0.4%, other 0.3%). An issue makes a share of the SIMs in a circle (optionally of one card
type) take a failure, from the moment it is added. `start_percent` starts the run part way.

Simulations share no table with real campaigns; the API answers carry `simulated: true` and
the element shows it. Deleting a simulation removes its SIMs.

## Performance

Measured on the lab box (Ampere A1, 4 cores, Postgres 16 with TimescaleDB in Docker), with
a simulated campaign of 5,000,000 SIMs.

Server side (engine and database on the same box, under the load of other test runs):

| Read | Cells | Query | JSON | Gzipped |
|---|---|---|---|---|
| summary | | 2 ms | 1 kB | |
| whole globe, level 6 (default view) | 1,691 | 20 to 33 ms | 76 kB | 29 kB |
| whole globe, level 8 | 15,790 | 84 to 121 ms | 687 kB | 260 kB |
| whole globe, level 10 asked (answers level 8) | 15,790 | 164 ms | 687 kB | 260 kB |
| a view 120 degrees across, level 8 | 5,445 | 37 to 49 ms | 239 kB | 88 kB |
| a view 16 degrees across, level 10 | 6,683 | 35 to 37 ms | 302 kB | 99 kB |
| a view 3 degrees across, level 12 | 8,772 | 49 ms | 404 kB | 122 kB |
| changes of the last 5 seconds, level 6 | about 420 | 3 to 4 ms | 21 kB | 9 kB |
| local issues (cached for 5 s) | | 360 to 480 ms | 1 kB | |

Storage: 5,000,000 simulated SIMs take 974 MB; the running counts of all six levels take
755,000 rows (150 MB). Creating the 5,000,000 SIMs took 260 s.

Projector (real campaigns): 500,000 cards going to pending in one statement were placed
and counted in 82 s (about 6,000 cards a second); with serving switches and settled states
it drained about 4,700 cards a second. A campaign's SMS rate is far below that, so the
globe follows a running campaign within a few seconds; the first wave of a 5,000,000 card
campaign start takes about 15 minutes to appear in full.

Browser (Chrome on a Windows laptop, 120 Hz display, globe of 555 px): with 15,790 real
cells and with 20,000 made-up ones, turning the globe continuously ran at 120 frames a
second (the display's rate), 3.9 ms of script per frame (mostly the coastline on the 2D
canvas), worst frame 8.5 ms. `widgets.js` is 112 kB (44 kB gzipped).

## Not done yet

- The SMSC side of TLV 0x1402: the SS7 side of the SMSC must put the routing answer's
  network node number into its receipts (see the contract above). Until then real
  campaigns are placed by radio cell only.
- An applet that answers PROVIDE LOCAL INFORMATION in the response data, and campaign
  templates that call it.
- Pausing a campaign for one region or area from an issue (the campaign pauses as a whole).
- Running inside a host app that frames the console: the element and embedded mode are
  ready; a manifest of what the OTA platform offers and the identity a proxy passes on
  are not.
