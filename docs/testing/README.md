# Testing

Test tiers, from the test-tiers plan (2026-12-08):

| Tier | Trigger | Where | What |
|---|---|---|---|
| Fast | every PR, every merge to main | GitHub (`ci.yml`) | golangci-lint, vet, `go test -race` with a TimescaleDB service container, golden vectors, fuzz seed corpora. A skipped test fails the job. |
| Alpha | tag `vX.Y.Z-alpha.N` | GitHub + lab (`tiers.yml`) | fast + lab smoke |
| Beta | tag `vX.Y.Z-beta.N`, nightly on main | GitHub + lab | alpha + fuzzing 5 min per target + lab suites |
| Release | tag `vX.Y.Z` | GitHub + lab | beta + fuzzing 1 h per target + full lab run |

The lab parts run on the lab box from a poller that reports the commit
status `lab/alpha`, `lab/beta` or `lab/release` (telco-lab
`docs/ci-lab-runs.md`). For a tag, `tiers.yml` waits for that status.

## Database tests

`internal/testdb` gives the database tests a migrated Postgres/TimescaleDB:

    docker run -d --rm --name ota-test-pg -p 127.0.0.1:55432:5432 \
      -e POSTGRES_USER=ota -e POSTGRES_PASSWORD=ota -e POSTGRES_DB=ota_test \
      timescale/timescaledb:2.32.2-pg16
    TEST_DATABASE_URL='postgres://ota:ota@127.0.0.1:55432/ota_test?sslmode=disable' go test ./...

Without `TEST_DATABASE_URL` they skip locally; in CI that fails the job.

## Skipped tests

`tools/testreport` reads `go test -json` and fails on failed or skipped
tests. A test that may skip (for example one that needs hardware) goes in
`.github/test-skips.txt` with a reason.

## gsm0348 golden vectors

`pkg/gsm0348/testdata/vectors.json` holds command packets and response
packets (PoRs) computed by pySim, never by the Go code:
6 cipher suites (DES, 3DES 2-key and 3-key, AES-128/192/256) x the SPI
combinations of TS 102 225 (counter modes, CC/RC/none, ciphering, PoR
required/on error, PoR RC/CC, ciphered PoR, PoR via SMS-DELIVER-REPORT or
SMS-SUBMIT), plus PoRs the parser must reject (tampered, wrong key,
unsecured success, shortened CC). The file records the pySim commit.

Regenerate after changing the generator or moving to a newer pySim:

    git clone https://gitea.osmocom.org/sim-card/pysim && cd pysim
    git checkout <reference.commit from vectors.json, or the new one>
    python3 -m venv .venv && .venv/bin/pip install -r requirements.txt
    PYTHONPATH=$PWD .venv/bin/python <ota-platform>/tools/gen_gsm0348_vectors.py \
      > <ota-platform>/pkg/gsm0348/testdata/vectors.json

The output is deterministic. If Go and pySim disagree after a change, check
the spec (TS 102 225, TS 31.115) before changing either side; the generator
header lists the pySim gaps it works around.

## Key derivation vectors

`internal/derive/examples/*.json` and `internal/derive/testdata/primitives.json` are computed by Python `cryptography`, never
by the Go code:

    python3 tools/gen_derive_vectors.py

The SCP81 tests also compute a derived PSK with the `openssl` command, and the interop job runs TLS 1.2 handshakes with a
derived PSK through `scp81-tlsd`.

## Fuzzing

Fuzz targets: `FuzzParseResponsePacket` (never panics; never reports a PoR
as authenticated unless its CC verifies), `FuzzBuildCommandPacket` (packets
decode back with a valid RC/CC), `FuzzSplitResponseUD`,
`FuzzParseDeliverReport`. Their seeds run in every `go test`. To fuzz
longer:

    go test -run '^$' -fuzz '^FuzzParseResponsePacket$' -fuzztime 5m ./pkg/gsm0348

A failing input is written to `testdata/fuzz/<target>/`; commit it with the
fix so it stays a regression test.
