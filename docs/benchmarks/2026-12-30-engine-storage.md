# Engine storage, step by step (December 2026)

What each step of [engine-storage-and-scaling.md](../design/engine-storage-and-scaling.md) changed. Measured with
[tools/bench](../../tools/bench/README.md).

Host: one Hetzner CCX23 (4 dedicated x86 vCPU, 16 GB) with everything on it: engine, TimescaleDB 2.32.2 on Postgres 16,
mock SMSC. One engine, `synchronous_commit=on`, a campaign of one command over 200,000 cards, the campaign page read every
second.

- **Empty**: only the cards. **Full**: also 62 finished campaigns over the same cards, 49.6 million rows over 90 days.
- **Fast**: the receipt comes 50 ms after the SMS. **Slow**: after 5 s, so 5,000 and more cards wait at any time.
- Time per card: from the stored send to the stored end, 50 % and 99 % of the cards.
- CPU per card: milliseconds of one core. The host was always busy, so this is what limits the speed.

## Speed

| Step | Database | Receipts | Cards/s | Time per card 50 % / 99 % | Postgres CPU per card | Engine CPU per card | WAL per card |
|---|---|---|---|---|---|---|---|
| Before | empty | fast | 1,615 and 1,557 | 0.09 / 0.13 s | 1.57 ms | 0.82 ms | 4.2 KB |
| Before | empty | slow | 974 and 919 | 10.3 / 47 s | 2.76 ms | 1.27 ms | 4.0 KB |
| Before | full | fast | 949 and 945 | 0.10 / 0.15 s | 3.30 ms | 1.00 ms | 10.0 KB |
| Before | full | slow | 572 | 9.2 / 86 s | 5.79 ms | 1.22 ms | 11.2 KB |

`synchronous_commit=off` before the changes: 1,742 cards/s (empty, fast), 10 % more.

## Console

| Step | Database | Receipts | Start of the campaign | Campaign page 50 % / slowest |
|---|---|---|---|---|
| Before | empty | fast | 21 s | 0.53 / 1.9 s |
| Before | empty | slow | 21 s | 0.48 / 2.3 s |
| Before | full | fast | 71 s | 2.5 / 4.0 s |
| Before | full | slow | 70 s | 2.0 / 5.7 s |

## Where the time went before

The most expensive statements of a campaign, total time in seconds:

| Statement | Empty, fast | Full, fast |
|---|---|---|
| Lease: which campaign waits first, and which is next | 51 | 842 |
| Lease: take | 76 | 90 |
| Progress of campaigns | 86 | 260 |
| Card states | 67 | 159 |
| Receipts into the message history | below 29 | 96 and more |
