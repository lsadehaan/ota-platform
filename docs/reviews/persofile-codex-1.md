# Codex review 1: perso import (parser, transport keys, secrets, HLR provisioning)

Date: 2026-12-08. Reviewer: `codex exec` (read-only), over ota-platform
`pkg/persofile`, `pkg/persofile/cli`, `cmd/persofile` (branch feat/perso-import)
and telco-lab `tools/hlr_import.py`, `tools/persoimport`, `mapgw` (imported
subscribers), `labapi` (subscriber endpoints), `tests/perso` (branch perso-import).
Scope: parser robustness, transport-key decryption, secrets handling end to
end, HLR provisioning, the lab-api endpoint.

## Findings (verbatim)

1. **High — `ota-platform/pkg/persofile/persofile.go:1036` — Row KVN resolution can silently overwrite keys.** Duplicate columns are checked before applying the row’s KVN. With `KVN,KIC,KIC2`, a row with KVN `2` passes that check, then both key columns resolve to `kic:2`; the later value overwrites the earlier one. Conversely, `KIC,KIC1` is rejected even when the row KVN makes them distinct. **Fix:** check duplicate effective fields per row, after resolving implicit versions, before assigning values.

2. **Medium — `ota-platform/pkg/persofile/validate.go:200` — Declared key length overrides algorithm constraints.** When the declared length is incompatible with the algorithm, `algLens` returns that incompatible length as acceptable. For example, `ALG=aes,KEYLEN=8` accepts an eight-byte key. **Fix:** reject incompatible algorithm/length declarations and validate key length against their intersection.

3. **High — `ota-platform/pkg/persofile/report.go:106` — Reports expose secrets held in OUT metadata.** Header and input-variable values are copied verbatim into the supposedly masked report. An input such as `var_In: OP=<secret>` appears in JSON reports and HTTP responses; secret-bearing header values also reach terminal output and the batch registry. **Fix:** allowlist safe metadata for reporting and persistence; redact secret-bearing and unknown values by default.

4. **Medium — `ota-platform/pkg/persofile/transport.go:188` — Malformed transport-key input leaks key fragments.** Supplying a bare hexadecimal key without `key=` causes `redactTok` to include its first 16 characters in the error. That exposes eight bytes of key material through CLI errors and potentially HTTP responses. **Fix:** never echo tokens from secret specifications; report only the parameter name or token position.

5. **High — `telco-lab/labapi/internal/web/subscribers.go:116` — Uploaded card secrets are written to disk.** Multipart parsing spills sufficiently large uploads to temporary files, and `save` subsequently writes every upload to disk, including clear Ki, OPc and PIN data. Cleanup removes filenames but does not erase their contents. **Fix:** stream uploads through bounded memory and pass the parser input through a pipe; avoid disk-backed multipart parsing and upload copies.

6. **High — `telco-lab/tools/hlr_import.py:454` — Concurrent imports and deletions are not serialized across processes.** Planning, MSISDN allocation and HLR mutations occur outside the registry lock. The API mutex cannot coordinate with CLI processes. Additionally, `Store.update` locks `batches.json` and then replaces that inode, allowing another process to lock the replacement while waiters still hold the old inode. This permits stale plans and lost registry updates. **Fix:** use a separate, stable lock file held across planning, HLR changes and registry persistence for both imports and deletions.

7. **High — `telco-lab/tools/hlr_import.py:401` — Failed updates leave partially changed authentication data.** Rollback deletes only subscribers created during this run. With `--existing update`, a failure after writing authentication data leaves existing subscribers changed despite the failed import. Confirmed with an in-memory CTRL mock. **Fix:** snapshot and restore affected existing state securely, or reject updates when transactional restoration is unavailable.

8. **High — `telco-lab/tools/hlr_import.py:454` — Failures after provisioning leave untracked subscribers.** SQN application, source hashing and registry persistence happen after `provision` finishes its rollback scope. Failure in any of these steps leaves HLR changes applied without a batch record. **Fix:** prepare fallible metadata before mutation and include finalization in a recoverable transaction, with durable recovery information and explicit reporting of incomplete rollback.

9. **High — `telco-lab/tools/hlr_import.py:547` — Batch deletion can delete a foreign replacement subscriber.** Deletion checks only that the IMSI exists, without verifying that the current HLR subscriber is the instance originally created by the batch. Already-deleted batches remain actionable: repeating deletion after that IMSI is recreated deletes the replacement. Confirmed with an in-memory mock. **Fix:** make deleted batches inert, persist the created subscriber’s HLR identity, and verify current ownership under the shared transaction lock before deleting.

10. **Medium — `ota-platform/pkg/persofile/cli/cli.go:133` — The CLI bypasses the parser’s resource limits before parsing.** `os.ReadFile` loads the entire source before `MaxFileSize` is enforced, and XML conversion builds an unbounded document and row collection before reaching parser limits. Oversized input can exhaust memory first. **Fix:** enforce the byte limit while reading and enforce record/column limits during conversion.

Overall verdict: changes required before importing real card secrets; review was read-only, with synthetic Python checks and no full Go test run.

## Resolution

| # | Fix |
|---|---|
| 1 | Per-row check on the effective field after the row's KVN (`effectiveField`): two columns that land on the same key in one row are an error. Test `TestReviewFindings`. |
| 2 | `algLens` returns no valid length when the declared length does not fit the algorithm. |
| 3 | Header and input values are masked in reports when the name looks secret (OP, key, PIN, PSK, ...) unless a short index, or when the value holds a long hex string with letters; decimal identities stay. The batch registry stores the masked header. |
| 4 | `redactTok` removed: a malformed transport key spec names only the word position. |
| 5 | lab-api parses the multipart form in memory (limit above the upload limit, so nothing spills to disk) and hands the file to the tool from a directory in /dev/shm (RAM), removed after the request. |
| 6 | One stable lock file (`batches.lock`, never replaced) held for the whole check/import (exclusive for import) and delete; `Store.update` requires it and writes atomically with fsync. |
| 7 | `--existing update` snapshots the subscriber's MSISDN and auth data (CTRL GET, memory only) before changing it and restores it on failure; the error says what could not be undone. |
| 8 | The batch is recorded (status pending, its planned subscribers) before any osmo-hlr change, finalised as done or failed; an SQN failure is reported and recorded, the subscribers stay. A pending batch can be deleted. |
| 9 | The osmo-hlr subscriber id returned by `subscriber.create` is stored; delete removes only a subscriber with that id; deleted batches are inert; a batch stays live while something is left that `--force` would remove. Unit tests `tests/perso/test_hlr_import.py` (fake CTRL). |
| 10 | The CLI reads at most `MaxFileSize`; the XML converter stops past `MaxRecords` key sets. |

## Re-review (round 2, verbatim)

Changes are still required. I found six remaining issues:

1. **High — Reports still expose PINs and other metadata secrets.** [report.go:322]   
   `isShortIndex` exempts every decimal value of four characters or fewer, including `PIN1: 1234`. Unknown names also remain visible unless their values contain long hexadecimal strings. These values reach reports, HTTP responses and, for headers, the batch registry. Restrict index exceptions to explicitly recognized index fields and allowlist safe metadata; mask other values by default.

2. **High — Uploads can still be written to persistent disk.** [subscribers.go:123]   
   If creating `/dev/shm/perso-*` fails, the endpoint falls back to the ordinary temporary directory and writes the complete upload there. On installations without accessible `/dev/shm`, this reproduces finding #5. Fail closed when RAM storage is unavailable, or pass bounded input through a pipe.

3. **High — Rollback can leave new authentication data while reporting success.** [hlr_import.py:392]   
   When the snapshot contains `none`, `restore` suppresses every `Fail` from clearing authentication data. If an update installs new authentication data, a later row fails, and clearing that data fails, the importer still reports `rolled back`. Confirmed with an in-memory CTRL mock. Verify that authentication data is already absent before suppressing an error; otherwise report incomplete restoration. The snapshot also omits CS/PS enable flags, which remain enabled after a failed update.

4. **High — Cleanup silently abandons a subscriber left by failed rollback.** [hlr_import.py:644]   
   If creation succeeds but provisioning fails before the row becomes `created`, its action remains `create`. If rollback deletion also fails, finalization records that row in a **failed** batch. Deletion only recognizes `create` rows in **pending** batches, so even `delete --force` ignores the surviving subscriber and marks the batch deleted. Confirmed with a mock. Persist an explicit cleanup-required state and retain the recorded HLR identity.

5. **Medium — Valid implicit/explicit key columns are still rejected.** [persofile.go:741]   
   The original duplicate check remains before row KVN resolution. `KVN,KIC,KIC1` with KVN `2` still produces a duplicate-field error, although its effective destinations are `kic:2` and `kic:1`. The new per-row check prevents overwrites but does not resolve this other half of finding #1. Defer ambiguous versioned collisions to the effective-field check.

6. **Medium — XML resource checks still run after document allocation.** [orders.go:103]   
   `Decode(&doc)` materializes every order, card, domain and keyset before the new record limit is checked. Compact XML can therefore allocate millions of objects before rejection. Identity-only rows also bypass the new check. Enforce counts while decoding, before growing collections.

Validation was read-only, including synthetic Python checks of rollback and cleanup. Full Go tests were not run; the supplied source snapshot contains no `go.mod`.

### Resolution of round 2

| # | Fix |
|---|---|
| 1 | Header/input values are shown only for an allowlist of plain metadata names, key-index names with a short number, and identity names with decimal values; everything else is masked (PINs included). |
| 2 | lab-api refuses (503) when /dev/shm is not available instead of falling back to disk. |
| 3 | The snapshot also holds the CS/PS flags; restoring "none" auth data reads it back and fails loudly if it is still there. |
| 4 | A row is "created" (with its HLR id) as soon as osmo-hlr has it; a failed rollback marks it "cleanup", and delete removes such rows; restored updates are "restored" or "update-not-restored". |
| 5 | Implicit-version key columns skip the header-level duplicate check; the per-row effective-field check decides (KVN 2 with KIC and KIC1 is two key sets). |
| 6 | The XML converter counts elements over raw tokens before decoding (at most 24 x MaxRecords) and limits identity-only rows too. |

## Re-review (round 3, verbatim)

1. **Partly resolved — secret metadata.** `report.go:323` masks PINs and unknown fields, but permits arbitrarily long decimal values under allowlisted names: `Comment: 00112233445566778899001122334455` still exposes a valid 128-bit hexadecimal key. Remove the `isDigits` exemption for ordinary metadata; retain it only for validated identities and indexes.

2. **Resolved — persistent upload fallback.** `subscribers.go:125` now returns HTTP 503 when `/dev/shm` is unavailable, without falling back to ordinary temporary storage.

3. **Resolved — rollback authentication and enable flags.** `hlr_import.py:387` verifies that cleared authentication data is absent and restores the captured CS/PS flags; failures produce `NOT rolled back`. The supplied provisioning tests pass.

4. **Resolved — abandoned subscriber cleanup.** `hlr_import.py:425` records creation immediately, preserves the HLR identity, and marks failed deletions `cleanup`; deletion recognizes that state in failed batches. An in-memory check confirmed these surviving subscribers can subsequently be deleted.

5. **Partly resolved — implicit/explicit columns.** `persofile.go:741` fixes `KVN,KIC,KIC1`, but `KIC_KCV,KIC1_KCV` still collide before row KVN resolution because the implicit flag resides on `Field.Target`. Apply the same deferral to KCV fields whose targets are implicit and versioned.

6. **Partly resolved — XML allocation limits.** Identity-only rows now count toward the limit, but `orders.go:270` replaces non-UTF-8 input with an empty reader during preflight, bypassing counting for supported ISO-8859-1 documents. Even UTF-8 uses a 24-million-element ceiling that cannot be reached within the 64 MiB input limit; enforce meaningful collection limits while streaming, using the actual charset conversion.

New problem introduced:

- **Medium — cleanup states disappear from batch listings.** At `hlr_import.py:615` and `:621`, listing recognizes only `created` and `updated`, excluding the new `cleanup` and `update-not-restored` states. A reproduced failed rollback left two subscribers while `batches` reported **“FAILED: 0 subscribers”**; include these states in listings and HLR presence checks.

Validation was read-only: five provisioning tests and in-memory cleanup checks passed, with `fcntl` stubbed for Windows. Go tests were not run; the installed toolchain is 1.23.4 versus the modules’ required 1.26.0.

**Verdict: Changes still required—three original findings remain partly resolved, and batch listing needs to expose incomplete rollback states.**

### Resolution of round 3

| # | Fix |
|---|---|
| 1 | Plain metadata names no longer exempt long decimal values: any 16+ hex/decimal run is masked unless the name is an identity (ICCID, IMSI, ...). |
| 5 | KCV columns whose target takes its version from the row are left to the per-row check too (KIC_KCV with KIC1_KCV). |
| 6 | The XML preflight uses the same charset handling as the decode and limits Order, CreateSubscription, MBCard, SecurityDomain and Keyset elements to MaxRecords each (16 x MaxRecords elements in all). |
| new | Batch listings, HLR presence checks and ownership count cleanup and update-not-restored rows as live. |

## Re-review (round 4, verbatim)

1. **Partly — secret metadata:** Decimal keys under `Comment` are now masked, but `report.go:328` still exposes arbitrary-length digit strings under identity names, including a 32-digit key labeled `IMSI`; validate identity lengths before exempting them.
2. **Resolved — upload fallback:** Previously verified as resolved and unchanged by these diffs; `subscribers.go` is absent from this snapshot.
3. **Resolved — rollback authentication and flags:** Restoration checks cleared authentication and restores both enable flags; all five provisioning tests pass.
4. **Resolved — abandoned subscriber cleanup:** Creation records the HLR identity immediately, and failed deletions retain the actionable `cleanup` state.
5. **Resolved — implicit/explicit columns:** Implicit KCV targets now defer duplicate detection until row KVN resolution.
6. **Resolved — XML allocation limits:** Preflight uses the actual charset conversion and bounds each allocated collection before decoding.
7. **Resolved — cleanup batch listings:** Both incomplete rollback states now receive subscriber counts and HLR presence checks.

**NEW — High, `tools/hlr_import.py:652`:** The later-batch deletion guard still excludes every failed batch, including those containing `update-not-restored`; an in-memory reproduction confirmed deleting the original batch removes that subscriber without `--force`. Include failed batches’ `LIVE` rows in the guard and apply the same correction to ownership lookup at line 190.

**Verdict: Changes required — identity metadata can still leak keys, and failed rollback states bypass deletion protection.**

### Resolution of round 4

| # | Fix |
|---|---|
| 1 | Identity names exempt only 6-20 digit values. |
| new | Failed batches take part in ownership and in the later-batch delete guard (their live rows are still in osmo-hlr). |

## Re-review (round 5, parser items)

Secret metadata: resolved (identity names show only 6-20 digit values). The remaining item was in the lab HLR import (private repo).
