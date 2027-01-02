# Campaign benchmark

Runs the engine, TimescaleDB and simulated cards (`simcard`) on one Linux host and measures campaigns: cards per second, time
from SMS to final state, CPU of each process, the most expensive statements, and how long the console waits for the
progress of a campaign. With an empty database or with a history of about 74 million rows (12.4 million cards run, three states and three message events each).

Needs Docker, Python 3 and root (it reads the containers' CPU time and copies data directories). It uses the ports
2775, 5432 and 8080, so don't run it on a host where something else does. The history needs about 100 GB of disk.

```sh
tools/bench/build.sh bin                 # on any machine with Go; copy bin/ and tools/bench/ to the host
sudo ./bench.py prepare --bin bin --snapshot empty
sudo ./bench.py prepare --bin bin --snapshot full --history 62    # 12.4 million card runs, 74 million rows
sudo ./bench.py run --bin bin --snapshot empty --label empty-fast
sudo ./bench.py run --bin bin --snapshot full  --label full-slow --delay-ms 5000
```

| Option | |
|---|---|
| `--delay-ms` | time from submit to receipt. With 50 ms nearly every receipt comes before the message is written to the database; a real network takes 2 s and more |
| `--pg synchronous_commit=off` | a Postgres setting; repeat for more |
| `--env ENGINE_ACTIVATE_WORKERS=128` | an engine setting |
| `--por submit --commands 2` | the cards answer, in an SMS (`submit`) or in the delivery report (`report`), and get several commands one after the other |
| `--smsc=-lose=0.01` | an option of simcard |
| `--runs` | campaigns one after the other over the same cards. The first one is cold |

**simcard** is an SMSC with one card per number behind it. A card deciphers and checks each command with its own code, not
the engine's, runs it only if its counter is higher than any before, and notes what it ran. After every campaign the
benchmark compares that record with what the engine says. It reports that it is never full (`congestion_state` 0), so the engine sends
as fast as it can. Receipts and answers come over any link that is bound, and
again until they are acknowledged.

**faults.py** makes faults in the middle of campaigns and does the same comparison: no command ran twice, none is missing,
the totals are exact. With several engines it also measures how long the others take to have the cards.

```sh
sudo ./faults.py --bin bin --snapshot empty --engines 2
```

| Fault | |
|---|---|
| `kill`, `freeze` | the engine dies, or is stopped with SIGSTOP and continued after its claim ended |
| `answer` | an engine dies that has stored answers of cards and not their next states |
| `postgres` | Postgres dies |
| `smsc`, `away` | the SMSC drops all links for 10 s, or for 90 s |
| `overlap` | `kill` with two campaigns over the same cards |
| `link` | one engine loses its link for longer than 30 s |
| `join` | one more engine starts, and is stopped again |
| `pause`, `abort` | made at one engine, checked at the SMSC |
| `cap` | a rate cap, while an engine dies and comes back |

`link` and those after it need several engines. `bench.py run --engines N` measures with several. All run on this one host.

**big.py** runs campaigns over millions of cards and notes the time to import, create and start, the speed from the start to the end,
CPU, memory, disk and network over time (`big-series.csv`), and what happens when an engine dies half way. About 2 hours for 5 million cards, 60 GB of disk.

```sh
sudo ./big.py --bin bin --cards 5000000 --por-cards 1000000
sudo ./big.py --bin bin --imported --only takeover     # again, with the cards that are there
```

Results: [31 December 2026](../../docs/benchmarks/2026-12-31-five-million-cards.md) and
[2 January 2027](../../docs/benchmarks/2027-01-02-five-million-cards.md).

**sms.py and bipcard** measure what a customer runs through a whole SMS chain (engine, go-smsc and a simulated
network whose cards check every command; the network is not part of this project): several commands per card, a long command in several SMS, and the same commands by
SCP81 (BIP). The result has SMS per second and cards per second, the time of the campaign and per card, CPU per SMS, and what the
cards ran.

```sh
go build -o bipcard ./tools/bench/bipcard
./bipcard -listen 127.0.0.1:9081 -psk <hex> -open 2s -never 10     # beside the simulated network
API_KEY=... ./sms.py prepare --cards 100000 --groups 100000
API_KEY=... ./sms.py run --label ten --commands 10 --cards-url http://simulator:port/cards
./series.py --help     # CPU, memory, disk, network and Postgres over time, from Prometheus, to CSV
```

**bipcard** plays the data channel of many cards. It gets the triggers that the cards took from their SMS (`POST /trigger`, IMSI,
counter and secured data), waits for the time a phone needs to open the channel (`-open`), connects to the address in the trigger, does a
real TLS 1.2 handshake with PSK (AES-128-CBC, SHA-256, records of at most 512 bytes) and runs the HTTP admin session. It sends and
reads at most the buffer size of the trigger at a time. `-never` is the share of the cards without a data connection. `GET /stats`
says what every card ran. It does not model the time a card needs to run a command, nor the radio: give the path its delay with
`tc qdisc ... netem`. One address has only so many ports towards one server; for more than about 400 sessions a second set
`net.ipv4.tcp_tw_reuse=1` and `net.ipv4.ip_local_port_range="1024 65535"`.

bench.py and faults.py: every run starts from a fresh copy of the snapshot. `migrate` brings a snapshot to the schema of a newer build.

Results of the engine's storage work: [docs/benchmarks/2026-12-30-engine-storage.md](../../docs/benchmarks/2026-12-30-engine-storage.md).
