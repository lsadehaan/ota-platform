# A campaign of 5 million cards (31 December 2026)

One Hetzner CCX23 (4 dedicated x86 vCPU, 16 GB, 160 GB) with everything on it: engine, TimescaleDB 2.32.2 on Postgres 16 with the
image's settings for this memory, `max_wal_size=4GB` and `wal_compression=on`, and [simcard](../../tools/bench/README.md), an SMSC with simulated cards. The receipt comes 50 to 100 ms
after the SMS. The campaign page is read every 10 seconds. Measured with `tools/bench/big.py`, one campaign after the other
in the same database.

| | One command, no answer | The same, an engine dies | One command, answer in an SMS |
|---|---|---|---|
| Cards | 5,000,000 | 5,000,000 | 1,000,000 |
| Engines | 1 | 2, then 1 | 1 |
| Create the campaign | 215 s | 240 s | 50 s |
| Start | 23 s | 24 s | 5 s |
| Cards/s | **5,368** | 4,253 | **2,649** |
| First to last SMS | 15 min 31 s | 19 min 36 s | 6 min 18 s |
| Cards/s in the first and the last tenth | 5,256 and 5,323 | 3,579 and 5,304 | 2,331 and 2,751 |
| Time per card 50 % / 99 % | 0.12 / 0.26 s | 0.14 / 0.39 s | 0.39 / 0.98 s |
| Campaign page, median and slowest | 18 and 282 ms | 23 and 441 ms | 28 and 88 ms |
| Engine memory, highest while sending | 0.9 GB | 0.8 GB each | 0.3 GB |
| Postgres memory, highest | 4.0 GB of buffers and 0.2 GB | 4.0 and 0.3 GB | 4.0 and 0.1 GB |
| Database grows by | 9.2 GB | 9.0 GB | 3.3 GB |

**The speed is the same from the first card to the last.** A second engine on the same 4 vCPU takes CPU from Postgres, so two are slower
than one ([several engines](2026-12-30-engine-storage.md#several-engines)).

After every campaign the cards' own record was compared with the engine's: no command ran twice, none that is shown
as completed is missing.

## Import

5 million cards with keys in files of 50,000: 23 min 58 s, 3,477 cards/s. The first files took 13.5 s, the last ones 14.5 s. The engine used up to
0.3 GB. The database had 4.5 GB afterwards, 0.9 KB per card. One import at a time uses about one core of Postgres.

## The engine that dies

One of the two engines was killed (`kill -9`) after 2.53 million cards.

- After 13 s the other one had all cards assigned. It then needed 88 s to load the 1.23 million that the dead engine had not finished.
- It went on with its own cards all the time, at 2,200 to 4,400 cards/s, and at 5,000 to 5,600 afterwards. The longest time without a finished card was 0.2 s.
- 329 cards ended as unknown: their SMS were on the way when the engine died, and it had not stored the
  receipt. 250 of them had run the command, 79 had not. None ran it twice.

## Disk

After 16 million card runs (these three campaigns and 5 million cards of one that was aborted) all days were compressed, as the database does
itself after 8 days:

| | Before | Compressed |
|---|---|---|
| Card states, 44 million | 12.5 GB | 0.9 GB |
| Messages, 36 million events | 10.6 GB | 1.3 GB |
| Cards of the campaigns | 2.6 GB | not compressed |

So a campaign of one command without an answer takes 1.8 KB per card in its first days and about 0.35 KB later (inferred: 165 bytes for the card in the
campaign, 3 states of 20, 3 events of 37).

## What broke and is fixed

| At 5 million cards | Before | Now |
|---|---|---|
| Create a campaign | no answer: it took longer than the server's 5 minutes | 215 s, and up to 30 minutes are allowed |
| A page of the card list, which the campaign page reads every 2 s | 169 s | 0.1 s |
| The same, 1 million of the 5 million cards, new campaign | 8.2 s | 0.1 s |
| Export of the results | sorted all cards again for every 2,000 rows; not run to the end | 117 s |
| Memory of the engine when the campaign starts | 3.3 GB | 0.6 GB |

The numbers in the first table are from the engine with the fixes, except that the first campaign started with the old loading (3.3 GB for
some seconds) and the third had the slow card list.

Still slow: the last page of the card list takes 9 s, the list of all completed cards 18 s, an abort 31 s, and the first SMS
leaves about 13 s after the start.

## Again with a newer engine

[2 January 2027](2027-01-02-five-million-cards.md): 5,563 cards/s, with CPU, memory, disk and network over time.

## Not measured

A network that takes seconds to answer, SMS through a real SMSC at this size, and Postgres on its own server.
