# 5 million cards again, with all resources recorded (2 January 2027)

The campaign of [31 December](2026-12-31-five-million-cards.md) with the current engine (94620ee): one SMS per card, no answer from
the card. This time with CPU, memory, disk and network of everything over the whole run.

**5,563 SMS/s and cards/s: 5 million cards in 15 minutes.** That is 3.6 % more than on 31 December (5,368). Two runs of the same build in
December differed by as much (5,280 and 5,104), so this is no gain. But the changes since then, such as
[sending only as fast as the SMSC delivers](../design/load-control.md), did not make it slower either.

## Conditions

- One Hetzner CCX23 (4 dedicated AMD EPYC vCPU, 16 GB, 160 GB local disk) with everything on it: engine, TimescaleDB 2.32.2 on Postgres 16 and the
  simulated SMSC. `max_wal_size=4GB`, `wal_compression=on`, every send on disk before the SMS leaves.
- **The SMSC and the cards are simulated** ([simcard](../../tools/bench/README.md)). It accepts every SMS at once, the receipt comes 50 to 100 ms later, and it is
  never full. The cards are real in one respect: each deciphers and checks its command and runs it only if its counter is higher than before.
- No real SMSC, no go-smsc and no mobile network. Through these a campaign is slower ([measured](2027-01-01-sms-and-scp81.md)).
- One SMS per card, one command, one attempt, no rate cap. One run of each campaign, one after the other in the same database.

## Results

| | One engine | Two engines, one killed half way |
|---|---|---|
| Cards | 5,000,000 | 5,000,000 |
| SMS/s and cards/s | **5,563** | 4,293 |
| First SMS to last card | **14 min 59 s** | 19 min 25 s |
| 31 December | 5,368, 15 min 31 s | 4,253, 19 min 36 s |
| Slowest and fastest tenth of the time | 5,482 and 5,651 | 3,112 and 5,429 |
| Time per card 50 % / 99 % | 0.12 / 0.24 s | 0.15 / 0.41 s |
| Completed | 5,000,000 | 4,999,608 |
| Unknown | 0 | 392 |
| Ran a command twice | 0 | 0 |
| Shown as completed but not run | 0 | 0 |

Before the first SMS: create the campaign 3 min 37 s, start it 21 s. Import of the cards with their keys: 23 min 26 s, 3,556 cards/s.

After the last card the campaign stays "running" for about 1.5 minutes: the engine counts all 5 million cards once more from their states before it calls the
campaign completed.

## Resources while the SMS go out

One engine, averages and peaks of 10 seconds:

| | Average | Peak |
|---|---|---|
| CPU of the server, of 4 cores | 3.97 | 4.01 |
| Postgres | 1.90 cores | 2.19 |
| Engine | 1.36 cores | 1.48 |
| Simulated SMSC and cards | 0.49 cores | 0.83 |
| Memory in use on the server | 6.5 GB | 7.5 GB |
| Postgres, 4 GB of it buffers | 4.1 GB | 4.2 GB |
| Engine | 0.46 GB | 0.50 GB |
| Simulated SMSC and cards | 1.0 GB | 1.9 GB |
| Disk, written | 44 MB/s | 70 MB/s |
| Disk, read | 7 MB/s | 22 MB/s |
| Disk, share of the time busy | 16 % | 24 % |
| Waiting for the disk | 0.005 cores | 0.04 |
| Traffic between the processes (loopback) | 13 MB/s | 15 MB/s |

- **The CPU is the limit**, and it is full from the first minute to the last. Disk and memory have room.
- Per SMS: 0.34 ms of a core in Postgres, 0.24 ms in the engine, 0.09 ms in the simulation.
- All traffic stays on the server, so nothing was measured on the network card.

## Growth of the database

| | Database | Per card |
|---|---|---|
| 5 million cards imported | 4.5 GB | 0.9 KB |
| First campaign created and started | 6.5 GB | 0.4 KB |
| First campaign done | 14.6 GB | 1.6 KB |
| Second campaign done | 23.8 GB | 1.8 KB, creation included |

It grows evenly, by about 9 MB for each second of sending. The log of Postgres (WAL, at most about 4 GB) comes on top. Days older than 8 are compressed to
about a fifth ([measured on 31 December](2026-12-31-five-million-cards.md#disk)).

## The engine that dies

`kill -9` of one of two engines after 2.53 million cards:

- The other one had all cards assigned after 13.5 s. It loaded what the dead one had not finished, and sent 2,000 to 3,600 SMS/s meanwhile. About 2.5 minutes
  after the kill it was at full speed: 5,400 SMS/s.
- The longest time without a finished card was 0.2 s.
- 392 cards ended as unknown: their SMS were on the way when the engine died, and it had not stored the receipt. 270 of them had run the command, 122
  had not.
- Before the kill two engines did about 3,900 cards/s together, less than one alone, because both need the same 4 cores.

## Data

[Runs](data/2027-01-02-five-million-runs.csv) with averages and peaks, and the [series](data/2027-01-02-five-million-series.csv), a row every 10 seconds (the
import: one per 50,000 cards). `whole` is the campaign with one engine, `takeover` the one with the killed engine. CPU in cores, memory without the file cache. Repeat it
with `tools/bench/big.py`.
