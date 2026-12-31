# Engine storage and scaling

How the engine uses its database, so that a campaign runs faster, stays fast on a full database, and several engines
can share the work.

Status: steps a to d are done, e is a plan. Each step is its own pull request and is measured before the next one starts.

## What was wrong

Before this work the engine made five to seven round trips to Postgres per card, most of them for one small row:

| Work | Where | Cost (200,000 cards, 4 x86 cores, December 2026) |
|---|---|---|
| Take and release the card's lease, find the next campaign waiting for it | `pgstore/leases.go`, about five statements per card | about half of the time of the top statements |
| Progress | view `campaign_stats` counts the latest state of every card of the campaign | 0.6 to 0.7 s per call, about 30 % |
| Card states | `COPY` in batches, two indexes that are nearly the same | about 20 % |
| First look at a card | `GetCardState` reads its latest state | one query per card |
| Message log | `UPDATE message_history WHERE id = ?` per receipt, without the time: looks in every chunk | grows with the age of the database |
| Receipt after a restart | `WHERE smpp_message_id = ?`, without the time | the same |

Nothing stopped a second engine on the same database. Both would have sent to the same cards.

What must stay: the state a card is sent in, with its counter, is committed **before** the SMS leaves
(`recordSend`). Otherwise a crash could make a card run a command twice.

## Tables

### `message_events`: what happened to a message

A hypertable. One row per event, only ever added: `sent`, `accepted` (by the SMSC), `receipt`, `answered` (the card's
PoR), `timeout`, `failed`, and `received` for a message from a card.

- The time column is `sent_at`, the moment the **message** was made. All events of a message carry the same `sent_at`,
  so they are in the same chunk. `event_at` says when the event happened.
- Message ids are UUIDv7. The first 48 bits are `sent_at` in milliseconds, so an id alone names its chunk and
  `GET /messages/{id}` reads one chunk.
  `sent_at` is always computed from the id, never taken from a clock a second time.
- `event` is a small number (0 made or received, 1 accepted, 2 receipt of one part, 3 receipt, 4 answer, 5 timeout,
  6 not sent). Unique key `(message_id, event, part, event_at, sent_at)`. An event gets its time when it happens, not when it is
  written, so writing it again finds the row that is already there. An SMSC that repeats a receipt adds a second row
  with the same content, which changes nothing.
- Reading combines the rows of a message: for each column the last value that was set, in the order of `event_at`.
- Every part of a long message has its own `accepted` row with the SMSC's id, and its own receipt row. After a restart
  the outcome of the message is worked out from those. Today only the first part's id is stored, and after a restart
  its receipt alone decides.
- A receipt after a restart is matched by the SMSC's id among messages of the last 7 days (`MessageLife`). go-smsc
  tries an absent phone for a day, SMSCs rarely for more than two or three.

### `card_states`: every step of a card in a campaign

A hypertable on `updated_at`, only ever added to, replacing `card_execution_states`.

- `card_group`: the group of the card (below), on every row.
- One index, the unique key `(campaign_id, card_group, card_id, transition_seq, updated_at)`. It serves the group
  load, one card's state and the lists of a campaign.
- **Same event, same time.** The key has to contain the time column, so a row written twice is only recognised if its
  time is the same. The time is set once, when the state changes, and travels with it.
- **Two writers must not use one `transition_seq`.** With the time in the key the database would keep both rows. So a
  card of a campaign has one writer at a time, see "Changes by the API".
- Every query names the campaign's start as lower bound for `updated_at`, as a value and not through a join: then
  TimescaleDB leaves out the older chunks when it plans. Tests run every query of the engine, the API's reads and the
  globe projector on 40 days of history and count the chunks they read.
- A message list without a campaign, a card or a start time goes back 30 days.

### Retention and compression

Chunks older than the retention setting are dropped, chunks older than 8 days are compressed (one day more than
`MessageLife`, so late events never go to a compressed chunk).

TimescaleDB's own retention policy only looks at the age. It would also drop the states of a campaign that has been
running for longer than that, and the engine would lose those cards. So the engine drops chunks itself, once an hour:
older than the setting **and** older than the start of the oldest campaign that has not ended. For card states, campaigns
that ended within the period count as well, so a campaign has all of its card results or none. `engine_settings` stores
up to when chunks were dropped; a campaign that started before that has no card results any more. The totals of a
campaign are kept for ever.

### `campaign_totals`: progress

One row per campaign and card group with the number of cards in each status. Reading progress adds up at most 256 rows.
They change in the same statement as the card states. Each new state comes with the status it replaces; the statement
moves one card from the old to the new status for each row it really added, so a batch written twice counts once. That
is right as long as the engine knows the stored status before each change, which is what "one writer" guarantees.

When a campaign ends, the engine counts the states once and compares. A difference is an error: the campaign is not
closed, the log and `/debug/stuck` say so.

### Card groups

`card_group = byte 0 XOR byte 15` of the card id, 0 to 255, the same in Go and SQL. Card ids are random (UUIDv4), so
any byte would do; the XOR also spreads ids that count up (tests) or start with a time.

Why 256:

- With E engines each has 256/E groups; the difference between two engines is at most one group: 0.4 % of the cards.
  Up to about 16 engines the busiest one has at most 6 % more than the average.
- One row in `campaign_totals` per group: 256 per campaign, small enough to add up for every request.
- Moving one group is a small unit of work: 1/256 of the cards to load.
- Fewer groups (64) would be uneven from 8 engines on, more (4,096) would make totals and claims expensive for nothing.

It is fixed for the life of a database. The group is stored on the rows, so that groups can later live in different
databases.

`card_groups` in this schema already means groups that users make. The table `engines` has a row per running
engine: name, where the others reach it, when its claim ends, whether it can send, and its groups.

## One writer for a card

### Ownership

An engine registers in `engines` with a **new id at every start** and extends its claim every 3 s for 15 s, by the clock
of the database. The groups name their engine. An engine whose claim has expired can be removed by another one: its row
is deleted, and its groups are free.

An engine without `OTA_CLUSTER_URL` works alone. If another engine has a live claim it waits and says so in its log.
After a normal stop the claim is given back; after a `kill -9` the next start waits up to 15 s.

### Fencing

The id of a start is the epoch: it is never used again, and it is worth something as long as its row exists. Every
batch of card states is **one statement** that

1. locks the engine's own row in `engines` (`FOR KEY SHARE`), which must have all groups of the batch; if it is gone or a
   group is no longer in it, nothing is stored and the engine stops,
2. locks the rows of its campaigns and groups in `campaign_totals`, and passes only those that are not `closed`,
3. adds the states that pass both, and leaves out rows that are already there,
4. adds the differences to the totals,
5. returns what it did.

Removing an engine deletes that row, so it waits for batches under way, and later ones find no row. Extending the claim
only changes `expires_at`, which does not wait for `FOR KEY SHARE`. The row lock is needed: Postgres reads a locked row
again after waiting. An advisory lock would not do, because the statement would still see the row from before it waited.
The same rule decides where the abort is stored: Postgres only reads the **locked** row again, so `closed` is a column
of `campaign_totals` and not a look at `campaigns.status`.

The first plan had an epoch on each group and locked the groups of the batch. A batch has cards of nearly all 256
groups, so that was up to 256 row locks per batch for the same protection.

Taking over has a fixed order: remove the old engine and commit; then load, in a new statement; then start working. A
load from before the commit could miss a send that was just being stored, and the card would get a second counter.

Changes of a card's keys (`keyrotation`) lock the same row in their own transactions: a former owner must not activate
a key set.

An engine that froze and lost its claim can therefore not store a send. Since the SMS only leaves after the store,
it cannot start one either. An engine that finds its claim gone stops.

### Between commit and send

The engine can stop after the commit and before the SMS leaves. The new owner finds the card in `awaiting_dlr` with its
counter and cannot know whether the SMS left. It treats it like any SMS without a receipt: wait for
`ENGINE_RESPONSE_TIMEOUT_SEC`, then send **the same packet with the same counter** again if the card checks counters,
else end the card as `unknown`. It never takes a new counter for that step. If the old engine wakes up and still
sends its SMS, that is the same packet, which the card refuses the second time.

### Changes by the API

The API can change states from any engine, in the database, without asking the owner:

| Action | What it writes | Why it does not collide with the owner |
|---|---|---|
| Start | first state of every card, totals | no engine knows the campaign before the commit |
| Retry failed cards | `pending` for cards whose stored state is `failed` | the owner has already dropped them: it forgets a card when its final state is committed, and never writes it again |
| Abort | sets `closed` on the campaign's totals, then `skipped` for every card that has not ended | after `closed` no batch of an owner passes, so a send that is not stored yet never leaves. The owner drops the campaign |
| Pause, resume, throttle, send window | nothing on cards | |

Owners find out by polling: `campaigns.work_rev` goes up with every start and retry, and an engine that has loaded a
lower number loads the campaign again. A direct call between engines only makes it faster, so a lost call loses nothing.
While it loads, no card is dropped from memory, and of what is in memory and what was read
the higher `transition_seq` wins.

### Memory

The owner of a group keeps, per running or paused campaign:

- the cards that had not ended when it was loaded, as a sorted list of ids (17 bytes per card),
- the state of each card that has been touched and has not ended.

That answers without the database: is the card in another campaign, which one started first, who waits for it, what
counter was sent, which answers are overdue. `card_leases`, `campaign_shards`, the lease queries, the sweeper's queries
and the restart recovery go away. Taking the cards and restarting are the same thing: load the latest states of the
unfinished campaigns.

A card leaves memory once its final state is **committed**, not before.

### Durability

A send has to survive a crash of Postgres and of the server. `synchronous_commit=off` breaks that: a commit is reported
up to 0.6 s before it is on disk. The writers of card states use their own connections with
`synchronous_commit=on`, whatever the server's default is. Everything else may keep the server's setting:

- counters are taken before the send is stored, so their WAL is on disk with it,
- losing the last message events costs a match of a late receipt, and the card then ends `unknown`.

The engine refuses to start on a server with `fsync=off`. The cost is in the results.

## Several engines (step e)

### Sharing the groups

Every engine that can send takes an equal part of the 256 groups. Each looks at `engines` every 0.5 s and takes one
step towards its part, from what the table says at that moment. A step that failed is simply done again. There is no
leader and no message that must arrive.

An engine that has too many gives groups up:

1. It closes them: a worker enters a group for each event and leaves it when it is done, so closing waits for those that
   are inside, and later events are refused.
2. It waits until everything stored so far is committed.
3. It locks its row `FOR UPDATE`, takes the groups out of it and commits.
4. It forgets the cards, their counters and their keys.

An engine that has too few takes free groups, one engine at a time under an advisory lock, commits, loads their cards in
a new statement and starts to work.

**The fence holds between two living engines.** Ownership and fence are the same row. Storing locks it `FOR KEY SHARE`
and checks that the groups are in it; giving up locks it `FOR UPDATE`, which waits for every statement that is storing,
and those that come later see the row without the group and store nothing. Another engine can only take the group after
that commit, and reads its cards after its own. So everything the former owner has stored is in what the new one reads,
and the former owner stores nothing more. Steps 1 and 2 are there so that no work is lost, not for safety: an engine
that skipped them, because of a bug or because it was frozen in between, would run into the fence and stop.
A plain `UPDATE` of the groups would not be enough: it changes no key, so it does not wait for `FOR KEY SHARE`.

An engine whose link to the SMSC has been down for 30 s says that it cannot send, and its part becomes zero. If no
engine can send, they all keep their parts.

### What an engine asks the others

The engines call each other over HTTP on an address of their own (`OTA_CLUSTER_URL`, `OTA_CLUSTER_ADDR`). Every call is
signed with `OTA_CLUSTER_KEY` over its path, time and body; the clocks may differ by 30 s. The signature does not hide
the content, which includes answers of cards and, with SCP81, decrypted sessions: use a private network or `https`
behind a proxy.

| Part | How |
|---|---|
| Receipts and answers at the wrong engine | passed to the owner. The SMSC gets its acknowledgement when a worker of the owner has the message in hand. If no engine takes it within 2 s, because the card is changing its engine or its engine died, the SMSC gets an error and sends it again |
| Campaign throttle, rate cap | each engine paces its cards at its part of the rate, 64 of 256 groups are a quarter. The parts never add up to more than the rate. During a takeover they add up to less |
| Pause | campaign status, read by each engine every 0.5 s, and a direct call to the others |
| Abort | in the database: after its commit no engine can store a send of the campaign |
| Throttle, rate cap, send window, link switch | read from the database by each engine every 2 s |
| Planner | goes over the engine's own groups; no shards |
| Overdue answers | each owner, from memory |
| API | any engine; reads from the database, changes in the database. What engines have only in memory (link, queues) is asked from all and added up |
| Counter set by hand | every engine confirms that it forgot the old one, or the request fails |
| Live updates | an engine with a console asks the others for their events every 2 s and gets them in batches every 0.1 s |
| SCP81 session | the card can connect to any engine. TLS ends there, and the connection behind it goes through a tunnel to the engine that has the card. That one keeps the group until its triggers and sessions have ended. If the owner dies the session is lost, as in a restart: the card times out and gets a new trigger |
| Key rotation | key changes run on the owner and lock its row in `engines` |
| Scheduler, completion check | the engine that has run the longest does it for all. Both change a campaign's status only from the one they expect, so two at once do no harm |
| Retention, globe projector, simulator | one engine at a time, with a lock in the database |

Postgres ends every transaction whose engine does nothing for 30 s, so a frozen engine does not keep its row locks.

An engine that is stopped ends its work in this order: planner, activations, the SMS that are stored as sent (up to 5 s),
the link, receipts in hand, writers. Then it gives its groups away. An engine that starts while a dead one still has
its claim waits until the claim ends.

Two limits follow from this. While an SCP81 campaign has sessions in most groups, a new engine gets its part only as they
end. And all engines need a link to the SMSC: each has its own session, all under one `system_id`, so the SMSC must allow as many sessions as there are engines.

## Decisions

| | Decision | Why | Alternative |
|---|---|---|---|
| D1 | one statement per batch (`INSERT … SELECT FROM unnest`) instead of `COPY` | fence, states and totals in one round trip; the totals follow from what was really added | `COPY` in a transaction with four more round trips |
| D2 | `sent_at` partitions message events | all rows of a message in one chunk | event time: a message spread over chunks |
| D3 | UUIDv7 for message ids; the migration gives old messages new ids | an id is enough to find the chunk | the time as a second parameter in the API |
| D4 | the engine drops old chunks, not TimescaleDB's policy | never drops an unfinished campaign | policy |
| D5 | the fence is the engine's row with its groups, its id is new at every start | one row lock per batch | an epoch per group: up to 256 locks per batch |
| D6 | no `campaign_shards` | the groups are the shards | shards per group: 256 rows for each small campaign |
| D7 | an engine's part of a rate follows from its part of the groups | no traffic per SMS; the sum never exceeds the rate | slots reserved in the database: one engine can use what another leaves, for a write per block of slots |
| D8 | equal parts for all engines | no settings; engines are the same in practice | weights per engine |

Open, for the owner:

- **Which commit to deploy.** Do not deploy a commit between the merges of #68 (step b) and #70 (step d). Steps b and c
  alone are slower than the engine before them, on a full database by more than half; step d turns that around.
- **Upgrade.** The migration converts the data of a lab in one go with the engine stopped. There is no way back to an
  engine from before it other than a backup.

## Steps

| | Step | Measured |
|---|---|---|
| a | Benchmark: empty database and 50 million old rows | baseline |
| b | `message_events`, `card_states`, retention, compression | same |
| c | `campaign_totals` | same |
| d | Card groups, the engine's claim, state in memory; one engine | same |
| e | Several engines | 1, 2 and 4 engines, and the failure tests |

## Results

In [benchmarks/2026-12-30-engine-storage.md](../benchmarks/2026-12-30-engine-storage.md), with one row per step.
