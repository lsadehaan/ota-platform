# Engine storage, step by step (December 2026)

What each step of [engine-storage-and-scaling.md](../design/engine-storage-and-scaling.md) changed. Measured with
[tools/bench](../../tools/bench/README.md).

Host: one Hetzner CCX23 (4 dedicated x86 vCPU, 16 GB) with everything on it: engine, TimescaleDB 2.32.2 on Postgres 16,
mock SMSC. One engine, `synchronous_commit=on`, a campaign of one command over 200,000 cards, the campaign page read every
second.

- **Empty**: only the cards. **Full**: also 62 finished campaigns over the same cards, 49.6 million rows over 90 days.
- **Fast**: the receipt comes 50 to 100 ms after the SMS. **Slow**: after 5 to 10 s, so thousands of cards wait at any
  time. The mock SMSC sends receipts in rounds.
- Time per card: from the stored send to the stored end, 50 % and 99 % of the cards.
- CPU per card: milliseconds of one core. Up to step (c) the host was busy all the time, so this
  is what limits the speed.

## Speed

| Step | Database | Receipts | Cards/s | Time per card 50 % / 99 % | Postgres CPU per card | Engine CPU per card | WAL per card |
|---|---|---|---|---|---|---|---|
| Before | empty | fast | 1,615 and 1,557 | 0.09 / 0.13 s | 1.57 ms | 0.82 ms | 4.2 KB |
| Before | empty | slow | 974 and 919 | 10.3 / 47 s | 2.76 ms | 1.27 ms | 4.0 KB |
| Before | full | fast | 949 and 945 | 0.10 / 0.15 s | 3.30 ms | 1.00 ms | 10.0 KB |
| Before | full | slow | 572 | 9.2 / 86 s | 5.79 ms | 1.22 ms | 11.2 KB |
| (b) events and states | empty | fast | 1,012 and 994 | 0.09 / 0.14 s | 2.77 ms | 1.06 ms | 4.3 KB |
| (b) | empty | slow | 983 | 7.5 / 10 s | 2.81 ms | 1.01 ms | 4.3 KB |
| (b) | full | fast | 394 and 395 | 0.11 / 0.21 s | 8.34 ms | 1.50 ms | 4.6 KB |
| (b) | full | slow | 385 | 7.5 / 10 s | 8.56 ms | 1.48 ms | 4.7 KB |
| (c) totals | empty | fast | 1,095 and 1,075 | 0.10 / 0.15 s | 2.42 ms | 1.07 ms | 4.5 KB |
| (c) | empty | slow | 1,022 | 7.5 / 10 s | 2.54 ms | 1.06 ms | 4.5 KB |
| (c) | full | fast | 432 and 428 | 0.12 / 0.22 s | 7.49 ms | 1.50 ms | 4.9 KB |
| (c) | full | slow | 415 | 7.6 / 10 s | 7.75 ms | 1.47 ms | 5.0 KB |
| **(d) cards in memory** | empty | fast | **5,280 and 5,104** | 0.09 / 0.15 s | 0.46 ms | 0.26 ms | 3.8 KB |
| **(d)** | empty | slow | **4,259** | 7.5 / 10 s | 0.45 ms | 0.31 ms | 3.8 KB |
| **(d)** | full | fast | **5,285 and 5,042** | 0.09 / 0.15 s | 0.47 ms | 0.26 ms | 4.1 KB |
| **(d)** | full | slow | **4,293** | 7.5 / 10 s | 0.46 ms | 0.31 ms | 4.1 KB |

**Steps (b) and (c) alone made a campaign slower**, most of all on a full database. The queries for the lease of each
card, the sweeper and (until (c)) the progress still asked for the latest state of a card, and that costs more on the
new tables: where the time bound comes from a join with `campaigns`, Postgres looks at the chunks of all days. Step (c)
took the progress out of that, step (d) the rest. The three belong together and are merged together.

After (d) the host has a quarter of its CPU left, and the 64 activate workers are the limit: each waits for its send to
be on disk. With `ENGINE_ACTIVATE_WORKERS=192` it was 6,453 cards/s on the full database, and the time per card
went from 0.09 / 0.15 s to 0.12 / 0.25 s.

## Durable sends

Before (d) the server's `synchronous_commit` decided whether a send was on disk before the SMS left. Now it always is.
On this host that costs nothing that can be measured:

| Step | `synchronous_commit` of the server | Cards/s, empty, fast |
|---|---|---|
| Before | on | 1,615 and 1,557 |
| Before | off: a send could be lost in a crash | 1,742 |
| (d) | on | 5,280 and 5,104 |
| (d) | off: sends are still on disk | 5,215 |

## Console

| Step | Database | Receipts | Start of the campaign | Campaign page 50 % / slowest |
|---|---|---|---|---|
| Before | empty | fast | 21 s | 0.53 / 1.9 s |
| Before | empty | slow | 21 s | 0.48 / 2.3 s |
| Before | full | fast | 71 s | 2.5 / 4.0 s |
| Before | full | slow | 70 s | 2.0 / 5.7 s |
| (b) | empty | fast | 15 s | 1.5 / 3.1 s |
| (b) | full | fast | 19 s | 4.1 / 8.0 s |
| (c) | empty | fast | 14 s | 0.035 / 0.12 s |
| (c) | full | fast | 16 s | 0.069 / 1.8 s |
| (d) | empty | fast | 11 s | 0.012 / 0.09 s |
| (d) | full | fast | 13 s | 0.010 / 0.07 s |
| (d) | full | slow | 13 s | 0.010 / 0.04 s |

## Where the time went before

The most expensive statements of a campaign, total time in seconds:

| Statement | Empty, fast | Full, fast |
|---|---|---|
| Lease: which campaign waits first, and which is next | 51 | 842 |
| Lease: take | 76 | 90 |
| Progress of campaigns | 86 | 260 |
| Card states | 67 | 159 |
| Receipts into the message history | below 29 | 96 and more |

After (d), full and fast: card states with fence and totals 64, message events 50, the campaign's list of cards 11,
counters 9, everything else below 3.

## Size and migration

| | Before | After (b) |
|---|---|---|
| Card states | 11.8 GB | 1.3 GB |
| Messages | 7.6 GB | 2.0 GB |
| Campaign targets | 3.0 GB | 2.0 GB |

The new tables compress chunks older than 8 days. The old rows were made by a script, with random payloads of the same
length but repeated content, so real messages compress less.

Migration of the 49.6 million rows with the engine stopped: (b) 580 s, (c) 40 s, (d) under 1 s. The old chunks
are compressed afterwards, in the background.

## Faults

`tools/bench/faults.py`, 100,000 cards, one engine working at a time, 8 shared vCPU, `synchronous_commit=off` on the
server. Each fault came when about 30 % of the cards had ended.

| Fault | Cards completed | Sent again, same counter | Cards with two counters | Totals equal the states |
|---|---|---|---|---|
| `kill -9` of the engine, new engine after 14 s | 100,000 | 810 | 0 | yes |
| Engine frozen past its claim, second one takes over, the first one woken: it stops | 100,000 | 898 | 0 | yes |
| `kill -9` of Postgres | 100,000 | 0 | 0 | yes |
| `kill -9` of the SMSC, back after 10 s | 100,000 | 779 | 0 | yes |
| `kill -9` of the engine with two campaigns over the same cards | 2 x 100,000 | not counted | 0, and no card in both at once | yes |

The counters are read from the database. The mock SMSC does not check them as a card does, and a power failure of the
server was not tested.
