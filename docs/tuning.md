# Tuning limits

How fast the engine sends, what each limit costs and how to find the one that holds a campaign back. For the
whole chain behind the engine see go-smsc's
[tuning-chain.md](https://github.com/IDNTEQ/go-smsc/blob/main/docs/tuning-chain.md).

**SMS per second = SMS in flight / seconds per answer**

An SMS is in flight from its `submit_sm` until the `submit_sm_resp`. go-smsc answers as soon as it has stored the
message, in a few milliseconds, whatever the network does. Example: 100 in flight and 20 ms to go-smsc and back
are 5,000 per second, more than the engine and its database can feed.

## The usual bottleneck

It is the database, not a window. On one server with 4 dedicated x86 cores for everything (December 2026) a campaign
ran at about 5,900 cards per second, with an empty database and with 50 million old rows alike. Postgres used 0.5 ms of
one core per card and the engine 0.3 ms. Each send waits until it is on disk, so the speed also depends on the disk and
on `ENGINE_ACTIVATE_WORKERS`. A larger window changes nothing then. A card that answers costs more: with two commands
and an answer to each, it was about 2,100 cards per second with the answer in the delivery receipt and 1,600 with the
answer in an SMS of its own. Details:
[benchmarks/2026-12-30-engine-storage.md](benchmarks/2026-12-30-engine-storage.md).

That was with a fast answer from the SMSC. With go-smsc on the same server, a network that answers after 2 seconds and ten SMS
per card, each with an answer, the limit is the CPU of the server: about 900 to 1,100 SMS per second
([benchmark](benchmarks/2027-01-01-sms-and-scp81.md)). The engine finds this speed by itself: go-smsc tells it how long SMS wait
there, and above 3 seconds the engine holds the next ones ([design](design/load-control.md)). **With an SMSC that does not report
its load you need a rate cap**: without one the engine sends nothing and the SMSC page says so.

## The engine and its database

- **Several engines** share the cards of a database in equal parts, for failover and for more CPU
  ([below](#several-engines)). An engine without `OTA_CLUSTER_URL` works alone: a second one waits and says so in its log.
- **A send is on disk before the SMS leaves**, whatever `synchronous_commit` the server has. The engine does not start
  on a server with `fsync=off`. `synchronous_commit=off` is safe for the rest: after a crash of the server the last
  half second of the message history can be missing.
- **Memory**: about 17 bytes per card of a running or paused campaign, and a few hundred bytes for each card that waits
  for an answer. With a campaign of 5 million cards an engine used up to 0.9 GB, on a server with 4 vCPU and 16 GB for everything
  ([measured](benchmarks/2026-12-31-five-million-cards.md)), and 0.5 GB [in January](benchmarks/2027-01-02-five-million-cards.md).

## Several engines

Start each with the same database and the same `OTA_CLUSTER_KEY`, and tell it where the others reach it:

| Setting | |
|---|---|
| `OTA_CLUSTER_URL` | where the other engines reach this one, e.g. `http://10.0.0.5:8081` |
| `OTA_CLUSTER_ADDR` | where it listens for them, default `:8081`. Private network only |
| `OTA_CLUSTER_KEY` | the same secret on every engine, at least 32 characters: `openssl rand -hex 32` |
| `OTA_INSTANCE` | a name for each, shown on the health page and in the log |

- An engine that starts finds the others in the database and gets its part of the cards within seconds. After a normal
  stop the others take them over at once, after a crash when the claim ends, up to 15 seconds later.
- **A second engine is for failover, not for speed.** Postgres is the limit: with 4 vCPU of its own it was full at about 10,000 to 11,700
  cards/s with one engine, and at 8,400 to 8,800 with four, because every engine stores its own, smaller batches. More
  engines help only where the engine's CPU is short: held to 1 vCPU each, one did 3,700 cards/s, two 5,000, four
  8,200 ([measurements](benchmarks/2026-12-30-engine-storage.md#several-engines)).
- **All engines bind with the same `system_id`** (`SMPP_SYSTEM_ID`), each with its own session. An SMSC sends the receipt
  for an SMS only to the account that sent it. With an account per engine the receipts of an engine that has died would wait
  until it is back, and its cards would time out. go-smsc allows several sessions per account from 0.6.
  A session that hangs gets its part of the receipts until the SMSC closes it or passes it over. go-smsc does so from
  version 0.6 on. With an older one, or another SMSC, let it check its links every few seconds.
  `SMPP_WINDOW_SIZE` counts for each engine, a rate cap for all together.
- An engine without a link to the SMSC for 30 seconds leaves its cards to those that have one.
- The console and the API work at any engine. A pause made at one engine reaches the others in half a second at most, a
  new throttle, send window or rate cap in 2 seconds. What is on its way to the link by then, up to 4,000 SMS per engine,
  still goes out at the old speed.
- While cards change their engine the engines together send less than the rate cap or throttle allows, never more.
- The clocks of the engines may differ by 30 seconds at most.
- Each engine opens up to `DB_MAX_OPEN_CONNS` connections to Postgres, and `ENGINE_STATE_WRITER_WORKERS` more for the card
  states. An engine does not start if `max_connections` of Postgres is too low for that many engines: with the defaults,
  100 is enough for three.

## Settings

| Setting | Default | What it limits | Raise it when | Lower it when | What you risk |
|---|---|---|---|---|---|
| `SMPP_WINDOW_SIZE` | 100 | SMS in flight per connection. The engine has a sender for each | the SMSC page says "held back by the SMPP window" and the SMSC allows more | the link goes to an operator that allows less | those in flight at a crash of the engine have an unknown outcome |
| `SMPP_CONNECTIONS` | 1 | SMPP sessions | one lost connection must not stop the sending, or an operator grants the rate per connection | the SMSC refuses binds | go-smsc before 0.6 keeps one session per `system_id` and closes the others |
| `SMPP_VERSION` | 5.0 | | | the SMSC refuses 5.0 binds: 3.4 | with 3.4 the SMSC cannot report its load, so a rate cap is needed |
| Rate cap (page SMSC link) | none | SMS per second of all campaigns. Each part of a long command counts. Where the cards of a campaign need different numbers of parts for a command, the most parts count for all | | the SMSC has an agreed rate | |
| Throttle of a campaign | none | the same for one campaign | | other campaigns or the network need room | |
| `SMPP_SUBMIT_TIMEOUT_SEC` | 60 | wait for a place in the window of a link that is up | | | |
| `ENGINE_RESPONSE_TIMEOUT_SEC` | 120 | wait for the receipt or the card's answer. It does not run while the SMS still waits in the engine, or in go-smsc for its first attempt or for a phone that is off | the network is slow, or phones answer late | | too short: cards end as unknown although the answer comes. go-smsc waits up to 120 s for one delivery and tries absent phones for a day |
| `DB_MAX_OPEN_CONNS` | 25 | connections to Postgres. They stay open: a new one costs Postgres more than most queries | they are all in use and Postgres has CPU left | Postgres has few cores | more connections than Postgres can work on make each query slower. In one measurement 80 instead of 25 changed nothing |
| `ENGINE_ACTIVATE_WORKERS` | 192 | cards prepared at the same time. Each waits until its send is on disk | the disk is slow and there is CPU left | the time per card matters more than the campaign | more sends share one write to the disk, and each waits a little longer: 192 instead of 64 gave 20 per cent more cards per second, and half of the cards were done in 0.13 s instead of 0.09 s, or in 0.6 s instead of 0.25 s with two commands and answers |
| `ENGINE_CHANNEL_BUFFER` | 2,000 | cards between the planner and the workers, and SMS between the workers and the SMSC link | | | with more, a new rate cap or throttle takes effect later: these cards have passed it already. 25,000 was not faster, 500 was 8 per cent slower |
| `SMPP_DELIVER_WORKERS` | 256 | receipts and answers handled at the same time per connection. One that waits for a card that changes its engine holds up a worker for up to 2 seconds | receipts come late during a takeover | | |
| `ENGINE_DLR_WORKERS`, `ENGINE_MO_WORKERS` | 1024 | receipts and answers handled at the same time. They mostly wait for the disk | | | memory, a few KB each. The SMSC gets its acknowledgement when a worker has the message: after a crash it sends the others again |
| `ENGINE_STATE_WRITER_WORKERS`, `_BATCH`, `_FLUSH_MS` | 4, 10,000, 2,000 | how card states go to the database | `card_state` in the queues grows | a shorter delay until the console shows a state | |
| `ENGINE_MSG_WRITER_WORKERS`, `_BATCH`, `_FLUSH_MS` | 4, 10,000, 2,000 | the same for the message history | `message_log` in the queues grows | | |
| `PLANNER_POLL_INTERVAL_MS` | 500 | how often the planner looks for campaigns to start | | | |

The queues are at `GET /api/v1/debug/queues` (admin).

## How long results are kept

Two settings, on the page Settings (admin) or with `PUT /api/v1/settings`. They are in the database and hold for all
engines. The engine deletes once an hour, whole days (UTC) at a time.

| Setting | Default | Counted from | What goes | What stays |
|---|---|---|---|---|
| Card results (`card_state_retention_days`) | 397 days (13 months) | the end of the campaign | the list of its cards with status, error and PoR, the export of the results, the retry of failed cards | the campaign, its commands and its totals. Also its map on the campaign globe, until the globe is turned off and on again: that rebuilds the maps from card results |
| Message log (`message_retention_days`) | 0 (for ever) | the day the SMS was sent | the SMS with their packets, receipts and answers | the results of the cards |

- **A running or paused campaign loses nothing**, however old it is. While it is open, everything since its start stays,
  also the data of other campaigns. A retry of an old campaign opens it again.
- **All cards of a campaign or none.** A campaign shows its cards until the whole of it is past the period. It can take
  longer than the period, never less.
- **Fewer days for messages than for card results** is fine: a card keeps its status, error and PoR, and the campaign page
  says from when on SMS are missing. Only results without a PoR of their own took it from the message; they show none then.
- **A shorter period** that deletes card results at once asks first and says how many campaigns lose them. Every deletion is in
  the audit trail (`card_results.delete`).

## What happens at a limit

When the window, a throttle or the rate cap is reached, or the SMSC is full, cards wait and the planner stops handing out new ones.

If the SMSC answers `ESME_RTHROTTLED`, `ESME_RMSGQFUL` or `ESME_RSYSERR` (go-smsc does while it stops), or an SMS finds no
place in the window for `SMPP_SUBMIT_TIMEOUT_SEC`, the card waits and tries again, after 1 second and then twice as long
each time, up to 30 seconds. This uses up an attempt only after 10 minutes, counted again when another engine takes the
card. A rate above the agreed one still slows a campaign down: set the rate cap.

While an engine has no link to the SMSC its cards wait, for as long as it takes, and keep their attempts. Pause, abort and
the send window work as usual. After 30 seconds engines that have a link take the cards over. An SMS that the SMSC had not
answered when the link broke may have arrived: its card waits for the answer, and the time without one is an attempt.

## Find what holds a campaign back

1. Page **SMSC link**, or `limited_by` of `GET /api/v1/smsc/link`: `window`, `rate`, `smsc_load` (the SMSC is
   full, look there) or `no_load_signal` (set a rate cap) says what SMS wait for.
2. SMS wait at the engine and no limit is named: the SMSC link is switched off or not bound.
3. Nothing waits at the engine and the campaign is slow: the engine or its database. Look at the CPU of Postgres and at
   the queues.
4. Everything was handed over and cards wait for receipts: the bottleneck is behind the engine. Look at go-smsc.

`pipeline_stage_inflight / pipeline_stage_capacity` is the window in use, `pipeline_stage_queue_depth` the waiting SMS.

## Phones that are switched off

go-smsc keeps their SMS and sends them when the phone is back, for a day unless configured otherwise. The cards wait as long, without using up
attempts and without slowing the others down. So a campaign is running until the last phone is back or go-smsc gives up. Its
page shows how many cards wait for their phone. Abort it if you do not want to wait: these cards then get nothing more from the
engine, but go-smsc still delivers what it has.

## Recipes

**An operator's SMSC directly, 100 SMS per second with a window of 10.** `SMPP_CONNECTIONS=1`, `SMPP_WINDOW_SIZE=10`,
and a rate cap of 100 on the page SMSC link. The cap is stored in the database and is empty in a new installation: set
it before the first campaign. go-smsc in between has the advantage that it keeps messages and tries absent phones again.

**A campaign as fast as possible.** No throttle and no rate cap, go-smsc as the SMSC, Postgres on its own server. Then look at the window of
go-smsc towards the network.

**Never overload the network.** `max_tps` on the pool in go-smsc: it counts every SMS, the parts of long commands and
repeated attempts included.

**Fewest unknown outcomes after a crash.** The engine has few SMS in flight, because go-smsc answers at once. The window
that counts is the one of go-smsc towards the network.
