# Computing a card's PSK with a script (1 January 2027)

An AMD Ryzen 5 3600 (6 cores, 12 threads) with test and Postgres on it, and with other services running (load 7 to 10), so the
figures are on the low side. The script is `label-tlv-cmac.js`, the master key is in the key store.

| | Stored PSK | Computed by a script |
|---|---|---|
| TLS 1.2 handshake through `scp81-tlsd`, median | 0.9 ms | **1.5 ms** |
| The same, 95th percentile | 1.2 ms | 2.4 ms |
| PSK lookup with its database queries, one at a time | 0.37 ms | 0.98 ms |
| PSK lookups/s, 12 at a time | about 10,000 | **about 2,500** |

The script alone takes 0.65 ms, and the engine runs about 3,000/s. Most of that time goes into setting up a runtime for each run. Four scripts
compute at a time; the other handshakes wait.

No HSM is in these figures. Each operation in one adds its own time.

    go test -run xxx -bench ResolvePSK ./internal/scp81
    go test -run xxx -bench Derive ./internal/derive
    SCP81_HANDSHAKES=1000 go test -tags scp81interop -v -run TestInteropDerivedPSK ./internal/scp81
