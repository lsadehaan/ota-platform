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

## Cards that answer

The runs above send one command per card and ask for no answer. `tools/bench/simcard` is an SMSC with cards behind it:
each card has its keys, refuses a counter that is not higher than the last one, notes what it ran and answers. Same host,
200,000 cards, empty database, network delay 50 to 100 ms.

| Commands | Answer | Engine | Cards/s | Time per card 50 % / 99 % | Postgres per card | Engine per card |
|---|---|---|---|---|---|---|
| 1 | none | (d) | 4,983 and 4,696 | 0.09 / 0.15 s | 0.46 ms | 0.27 ms |
| 2 | in the receipt | (d) | 1,717 and 1,754 | 0.25 s / – | 1.32 ms | 0.68 ms |
| 2 | in an SMS of its own | (d) | 660 and 631 | 114 / 125 s | 4.6 ms | – |
| 1 | none | after | 5,878 and 5,969 | 0.13 / 0.4 s | 0.39 ms | 0.24 ms |
| 2 | in the receipt | after | 2,077 and 2,075 | 0.58 / 1.0 s | 1.06 ms | 0.64 ms |
| 2 | in an SMS of its own | after | 1,639 and 1,628 | 0.75 / 1.4 s | 1.30 ms | 0.82 ms |

With answers in SMS of their own (d) was slow, and cards waited two minutes in a queue of the engine. Three things were
wrong:

- **The connection pool.** Of the 25 connections 10 stayed open when idle. Under load the engine opened and closed about
  90 a second, and starting a session costs Postgres more than most queries. This alone took it from 911 to 1,375 cards/s
  and Postgres from 3 ms to 1.6 ms per card.
- **Workers.** An answer waits until it is on disk before the card goes on, so many must be able to wait together:
  1,024 instead of 64 and 128.
- **The writer of the message history** did not collect enough events per write when somebody waited for each.

`ENGINE_ACTIVATE_WORKERS` is now 192 instead of 64. With 64, 1 command and no answer: 4,895 cards/s, 0.09 / 0.17 s per
card. With 256: 6,119 cards/s, 0.16 / 0.55 s.

## Several engines

The same campaigns with 1, 2 and 4 engines, `simcard`, network delay 50 to 100 ms, no loss.

**Everything on one host with 4 vCPU.** The engines take CPU from each other and from Postgres.

| Engines | Commands, answer | Cards/s | Time per card 50 % / 99 % | Postgres per card | All engines per card |
|---|---|---|---|---|---|
| 1 | 1, none | 5,756 and 5,894 | 0.12 / 0.3 s | 0.40 ms | 0.25 ms |
| 2 | 1, none | 4,245 and 4,268 | 0.17 / 0.4 s | 0.50 ms | 0.39 ms |
| 4 | 1, none | 3,315 and 3,392 | 0.28 / 0.8 s | 0.58 ms | 0.55 ms |
| 1 | 2, SMS | 1,586 | 0.7 / 1.3 s | 1.33 ms | 0.86 ms |
| 2 | 2, SMS | 1,105 | 1.8 / 3.8 s | 1.74 ms | 1.49 ms |
| 4 | 2, SMS | 906 | 3.9 / 8.9 s | 1.94 ms | 2.04 ms |

**Postgres alone on its 4 dedicated vCPU, the engines and the SMSC on another host with 8 shared vCPU,** in the same
private network. The database grew from run to run, which cost about 8 % by the end.

| Engines | Commands, answer | Cards/s | Time per card 50 % / 99 % | Postgres per card | All engines per card |
|---|---|---|---|---|---|
| 1 | 1, none | 11,341 to 11,728 (four runs), later 10,437 and 10,671 | 0.09 / 0.15 s | 0.36 to 0.42 ms | 0.26 ms |
| 2 | 1, none | 9,146 to 10,232 (four runs), later 8,794 and 8,797 | 0.11 / 0.22 s | 0.46 to 0.53 ms | 0.39 ms |
| 4 | 1, none | 8,369 and 8,792 | 0.15 / 0.35 s | 0.56 ms | 0.49 ms |
| 1 | 2, SMS | 2,894 and 2,950 | 5 / 8 s | 1.32 ms | 0.95 ms |
| 2 | 2, SMS | 2,288 | 1.0 / 3.0 s | 1.78 ms | 1.6 ms |
| 4 | 2, SMS | 2,070 | 4 / 21 s | 1.95 ms | 1.9 ms |

**The same, each engine held to 1 vCPU.** Now the engines are what limits the campaign.

| Engines | Commands, answer | Cards/s | Time per card 50 % / 99 % |
|---|---|---|---|
| 1 | 1, none | 3,663 | 0.16 / 0.4 s |
| 2 | 1, none | 5,024 | 0.27 / 0.8 s |
| 4 | 1, none | 8,182 | 0.17 / 0.6 s |
| 1 | 2, SMS | 952 | 12 / 21 s |
| 2 | 2, SMS | 1,061 | 53 / 64 s |
| 4 | 2, SMS | 2,017 | 2.3 / 5.8 s |

What follows:

- **Postgres is the limit, from the first engine on.** With one engine that has the CPU it needs, 4 vCPU for Postgres
  are full at about 10,000 to 11,700 cards/s without answers and 2,900 with two commands and answers. A faster campaign needs more or faster
  cores for Postgres.
- **More engines make a campaign faster only if the engine's CPU is short.** A second engine costs Postgres 25 to 35 %
  more per card, because each engine stores its own, smaller batches, and passing on receipts and answers costs the
  engines 55 to 75 % more. Two engines are there for failover.
- An engine without CPU to spare starts cards faster than it handles their answers. They wait inside it: 53 s in the worst run,
  and at the response timeout (120 s) cards would be sent again.
- One engine is as fast as before this step.

`ENGINE_CHANNEL_BUFFER` 2,000 instead of 25,000 (Postgres on its own host): 10,910 and 11,134 against 10,808 cards/s. With 500:
10,053 and 10,116.

## Faults

### One engine

`tools/bench/faults.py` with `simcard`: 100,000 cards, two commands each, answers in SMS of their own, 1 % of the SMS
lost or without a receipt and answer. One engine works at a time, 8 shared vCPU, `synchronous_commit=off` on the server.
Each fault came when a quarter of the cards had ended. The cards' own record was compared with the engine's.

| Fault | Completed | Unknown | Commands sent again, same counter | Ran twice, in the wrong order or not at all | Totals equal the states |
|---|---|---|---|---|---|
| `kill -9` of the engine, a new one after 14 s | 98,383 | 1,617 | 9,400 | 0 | yes |
| Engine frozen past its claim, a second one takes over, the first one woken: it stops | 83,422 | 16,578 | 40,748 | 0 | yes |
| `kill -9` of Postgres | 94,526 | 5,474 | 6,404 | 0 | yes |
| The SMSC drops all links for 10 s | 99,025 | 975 | 2,017 | 0 | yes |
| `kill -9` of the engine with two campaigns over the same cards | 98,985 of the first | 1,015 | 2,013 | 0, and no card in both at once | yes |

"Unknown" is a card whose answer never came: it may have run the command, and the engine says so. About 1,000 to 1,600
follow from the lost SMS. The rest comes from the short response timeout of this test, 15 s: an answer that the SMSC had
given to an engine that died comes again after up to 30 s, too late. The default timeout is 120 s.

Before the change to the workers, 26 % were unknown after `kill -9`: answers had been acknowledged to the SMSC while they
waited in the engine's memory. Now an answer is acknowledged when a worker has it. What the workers have in hand at a crash, a few hundred answers at
this speed, is still lost: those cards get the same command with the same counter again, refuse it, and end as unknown.

### Two and four engines

The same campaign and checks with the engines sharing the cards. "Ran twice, in the wrong order or not at all", two
counters for one command and steps stored twice were 0 in every run, and the totals equalled the states.

| Fault | Engines | Unknown | Sent again, same counter | Others have the cards after | Shared again after |
|---|---|---|---|---|---|
| `kill -9` of one engine, started again | 2 | 2,099 | 3,120 | 13.5 s | 3.7 s |
| | 4 | 2,083 | 3,176 | 15.0 s | 3.4 s |
| One engine frozen past its claim, then woken: it stops and is started again | 2 | 1,467 | 2,605 | 13.7 s | 4.3 s |
| | 4 | 1,990 | 3,074 | 13.5 s | 3.4 s |
| One engine added, then one stopped normally | 2 | 956 | 1,953 | 0.3 s after the stop, which took 5.6 s | 4.4 s after the start |
| | 4 | 1,032 | 2,057 | 0.2 s after the stop, which took 2.6 s | 9.5 s after the start |
| One engine loses its link to the SMSC for 45 s | 2 | 1,027 | 4,284 | - | 22.0 s |
| | 4 | 1,024 | 4,331 | - | 18.5 s |
| The SMSC drops all links for 10 s | 2 | 1,018 | 2,134 | - | - |
| | 4 | 996 | 2,138 | - | - |
| `kill -9` of Postgres: all engines stop and are started again | 2 | 3,614 | 6,215 | - | - |
| | 4 | 8,599 | 16,005 | - | - |
| `kill -9` of one engine with two campaigns over the same cards | 2 | 1,022 | 2,017 | 12.2 s | 4.2 s |
| | 4 | 975 | 1,954 | 14.8 s | 4.8 s |

- **Pause** at one engine: with 2 engines 228 more SMS left (91 with 4 engines), none after 3 s. **Abort**: none after 1 s, and all
  cards ended as completed or skipped.
- **Rate cap** of 1,000 SMS/s: 991 to 1,003 with 2 engines. While one is dead the other sends its own half,
  500, until it has all cards. With 4 engines 1,000 to
  1,013, and 750 while one is dead.
- What the engines have on its way to the link when a cap is set still goes out: set in the
  middle of a campaign, 4 engines sent 1,750 SMS/s in the 5 s that began 6 s later.

**Through go-smsc** (main of 2026-12-30), both engines with the same account, go-smsc in front of `simcard`:

| Fault | Unknown | Others have the cards after | |
|---|---|---|---|
| `kill -9` of one engine | 5,928 and 7,505 | 12.5 and 12.7 s | more than without go-smsc: receipts and answers of the dead engine come later than the 15 s response timeout of this test |
| One engine frozen, go-smsc's defaults | - | - | **failed**: the campaign stood still for at least 120 s. The frozen session got every second receipt, and those waiting for it held up all others |
| One engine frozen, `GW_ENQUIRE_LINK_SEC=3`, `GW_IDLE_TIMEOUT_SEC=10` | 2,040 | 13.1 s | go-smsc closes the session within 15 s |

In these runs too no command ran twice.

A power failure of the server was not tested.
