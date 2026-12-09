# Codex re-review: SCP81 server side (feat/scp81 at 22ecffd)

Run: `codex exec -s read-only --skip-git-repo-check` (local Windows codex, default model) over the
code after the first round of fixes (commit 22ecffd) and the same specification texts, asked to
check each finding of [scp81-server-codex.md](scp81-server-codex.md) and to look for new issues
(concurrency, the END protocol, the revision CAS, PUT KEY confirmation, the C changes, policies).

## Disposition (after this re-review)

First review, findings 1-12: Codex rated 1, 6, 9, 10, 11 and 12 fixed and 2, 3, 4, 5, 7 and 8
partly fixed at 22ecffd; the parts still open are its items B1-B8 below, all fixed in the commit
that adds this file.

| Item | Severity | Fix |
|---|---|---|
| B1 activation CAS vs inserted rows | medium | `ActivateKeyset` activates exactly the key IDs PUT KEY carried (`kid IN`, row count must match) after the revision check; a pending row inserted meanwhile stays pending. |
| B2 PUT KEY confirmation | medium | Status 9000 required and the data must be exactly KVN followed by every KCV sent; KVN-only and warning status words (6281) do not activate. Tests: `TestPutKeyActivationChecks` (kvn only), `TestPutKeyWarningStatusRefused`. |
| B3 invalid resume takes over | medium | `X-Admin-Protocol` is checked with the rest of the resume before takeover (`attach`); a bad resume gets 400 and the session is untouched. Test: `TestBadResumeDoesNotTakeOver`. |
| B4 END lost in races | high | Fatal TLS failure is sticky on the connection (`ConnInfo.setTLSFailure`); an END before bind is kept and applied at bind; closed connections stay resolvable for the ticket TTL; requests on a failed connection get 400; `connClosed` of a failed connection ends the session instead of interrupting it; the terminator logs an END the engine did not acknowledge. Tests: `TestEndBeforeBindAndAfterClose`, interop `tls-failure-ends-session`. |
| B5 SSL_shutdown after fatal errors | medium | `relay` returns how the connection ended; `SSL_shutdown` only after a close_notify or a local end (idle, admin side closed), never after SSL_ERROR_SSL/SYSCALL. |
| B6 manager stalls, persistence order | medium | Lock order is now session lock then manager lock; the manager lock is never held while waiting for a session (`sessionFor` revalidates, `PrepareTrigger`/`Release` abandon outside it). Backend work per request is bounded (15 s context). Session rows are written in snapshot order (`persistSeq`/`written`). Test: `TestPersistKeepsTheFinalState`. |
| B7 indefinite coding keyed on identity format | medium | Scripts go in the indefinite coding for every card (SGP.02 2.4.4.4 requires it; TS 102 226 recommends it over HTTPS). |
| B8 query/escaping aliases | low | Only exact handed-out URIs: a query or escaped path gets 400. Test: `TestRequestTargetMustBeExact`. |

Policies (part C):

- Restart on a fresh first POST: kept as a documented recovery extension (docs/scp81.md, Failures
  and recovery), including that executed scripts run again.
- 204 when no session: now only for a valid first POST with nothing pending, and for a
  well-formed resume of a session the server no longer holds (Amendment B 3.5 lets the RAS
  restart a resumed session; with no state that restart ends administration; the G4 A.4 and
  G6 `drop_before_first_response` vectors expect 204). A continuation without
  `X-Admin-Resume`, or a bad `X-Admin-Protocol`, gets 400 (Amendment B 3.4.2). Test:
  `TestRequestsAfterTheSessionEnded`.
- Failed handshake as telemetry only: Codex finds it defensible; kept.
- GCM and `--allow-null`: unchanged; GCM per SGP.02, NULL only behind the lab flag.

Gates after the fixes: gofmt, go vet (default, e2e, scp81interop tags), golangci-lint 0 issues,
`go test -race ./...`, interop 31/31 with the ASan/UBSan terminator, scp81-tlsd built with
`-Werror`.

---

## Codex output (verbatim)

# SCP81 server re-review

Read-only static review of the supplied snapshot; no files modified. The snapshot contains neither `.git` nor `go.mod`, so commit identity and test results were not independently verified. Regression and interop tests were inspected.

**A. Disposition of the original 12 findings**

| # | Status | Reason and location |
|---|---|---|
| 1 | **Fixed** | `FAIL` only increments telemetry and logs; it does not remove pending or interrupted sessions. `internal/scp81/manager.go:235`, `internal/scp81/keyservice.go:201`. |
| 2 | **Partly fixed** | Only `s.last` remains replayable; body, media type and script status are bound to it, and obsolete requests are rejected before takeover. However, “same URI” compares decoded path only, ignoring query and escaping. `internal/scp81/handler.go:61`, `:184`, `:191`, `:331`. See B8. |
| 3 | **Partly fixed** | Ownership and terminal transitions are now checked under `s.mu`; reporting occurs afterward. But takeover precedes validation of mandatory protocol headers. `internal/scp81/handler.go:87`, `:99`, `:216`, `:224`; `internal/scp81/manager.go:425`. See B3. |
| 4 | **Partly fixed** | Keys and revision share a repeatable-read snapshot; existing pending rows are locked during activation. Concurrent insertion of additional pending rows remains possible between revision comparison and update. `internal/scp81/store.go:290`, `:306`, `:310`, `:316`. See B1. |
| 5 | **Partly fixed** | Required PSK/DEK slots and derived-PSK rejection are implemented. Confirmation still accepts omitted KCVs and non-`9000` status words. `internal/scp81/handler.go:505`, `:529`, `:553`, `:403`, `:579`. See B2. |
| 6 | **Fixed** | Resume and interruption generations invalidate late callbacks; expiry checks both generation and disconnected ownership under the session lock. `internal/scp81/manager.go:290`, `:304`; `internal/scp81/handler.go:225`. |
| 7 | **Partly fixed** | Re-encoding works for `identity_format=sgp02`, but SGP.02 also permits dedicated PSK identity formats. Identity syntax is not a reliable compliance-profile discriminator. `internal/scp81/handler.go:500`. See B7. |
| 8 | **Partly fixed** | Fatal TLS errors are classified and reported, and connection ownership fences reports. Delivery/binding/closure races can still discard `END`. `cmd/scp81-tlsd/scp81-tlsd.c:328`, `:423`; `internal/scp81/keyservice.go:218`. See B4. |
| 9 | **Fixed** | Provisioning rejects structured-looking opaque identities. This prevents new ambiguous configurations; existing database rows would need validation during upgrade. `internal/scp81/store.go:204`. |
| 10 | **Fixed** | Group ownership and modes are applied, foreign UID configuration requires a group, and exact peer-UID checking remains. `internal/scp81/config.go:102`; `internal/scp81/sockets.go:16`, `:25`, `:41`, `:55`. |
| 11 | **Fixed** | `ReadSlice` bounds allocation, a semaphore bounds concurrent handlers, and lookup receives a five-second context. Backend implementations must honor cancellation. `internal/scp81/keyservice.go:155`, `:187`, `:192`. |
| 12 | **Fixed** | MIME parsing handles quoting, case-insensitive names and parameter ordering. `internal/scp81/handler.go:442`, `:457`. |

**B. Additional and residual findings**

1. **Medium — Activation CAS does not protect key-set membership.**  
   `internal/scp81/store.go:306`, `:310`, `:316`; `internal/keystore/store.go:131`.

   Under default read committed isolation: activation locks existing pending rows, verifies revision A, then a concurrent import inserts another pending KID and commits. The subsequent `UPDATE` sees and activates that unsent row. Existing row locks do not lock the predicate or prevent inserts. This is narrower than the original replacement race, but violates the promised exact-set CAS. [PostgreSQL row locking](https://www.postgresql.org/docs/16/explicit-locking.html), [isolation semantics](https://www.postgresql.org/docs/16/transaction-iso.html).

   **Fix:** Introduce a key-set parent/revision row and require every writer—including bulk import—to lock it before changing members. Compare and activate that immutable revision under the same lock.

   **SQL assessment:** The aggregate expression itself is valid on PostgreSQL 16: ordered `string_agg(bytea, bytea)` and `sha256(bytea)` exist. `FOR UPDATE` is applied in a separate, nonaggregate statement, so the aggregate-locking prohibition is not triggered. The read-only repeatable-read materialization snapshot is appropriate. [Aggregate functions](https://www.postgresql.org/docs/16/functions-aggregate.html), [binary functions](https://www.postgresql.org/docs/16/functions-binarystring.html).

2. **Medium — PUT KEY confirmation is weaker than its command and specification.**  
   `internal/scp81/handler.go:396`, `:403`, `:583`; `pkg/globalplatform/putkey.go:108`; `pkg/expanded/attribute.go:115`.

   The builder supplies KCVs for every component, but `confirmsPutKey` accepts a response containing only the KVN. GP §11.8.3 ties returned KCVs to those supplied in the command; their absence is not freely optional in this case. The implemented concatenation without length prefixes is correct.

   Additionally, `out.OK()` accepts warnings and continuation statuses. A matching KVN/KCV response with `6281`, for example, can reach activation despite PUT KEY requiring `9000` for successful execution. [GP Card Specification 2.2.1, §11.8.3](https://globalplatform.org/wp-content/uploads/2018/06/GPC_Specification-2.2.1.pdf#page=179).

   **Fix:** Require `last.SW == 0x9000` and exact equality with `KVN || all supplied KCVs`. Add rejection tests for KVN-only responses and warning/continuation status words.

3. **Medium — An invalid resume can take ownership and fail the session.**  
   `internal/scp81/handler.go:216`, `:224`, `:99`.

   A new authenticated connection repeats the correct last request but supplies an invalid `X-Admin-Protocol`. `resumeTarget` succeeds, ownership changes, and the later protocol check marks the existing session failed. Thus the documented “validated before takeover” guarantee covers only part of request validity.

   **Fix:** Validate mandatory headers and resume framing before changing ownership. Reject invalid candidates without mutating the existing session.

4. **High — `END` can be acknowledged and silently lost.**  
   `internal/scp81/frontend.go:139`, `:148`; `internal/scp81/keyservice.go:218`; `internal/scp81/manager.go:255`, `:277`; `cmd/scp81-tlsd/scp81-tlsd.c:418`, `:430`.

   Ordering across the two Unix sockets is not guaranteed:

   - The terminator writes the admin header but receives no binding acknowledgment. `END` can arrive before `bind`.
   - Even after binding, `connTLSFailed` returns when the HTTP handler has not yet created the session. Buffered HTTP can subsequently create it.
   - `connClosed` removes the live ticket before entering interrupted state. A delayed `END` then becomes unresolvable, despite the manager’s `lastConnID` fallback.
   - The C caller ignores failure of the control request.

   These schedules convert a fatal TLS failure into a resumable interruption.

   **Fix:** Acknowledge binding; record fatal termination as sticky connection state before invoking session callbacks; check that state when attaching/creating a session. Retain bounded closed-connection records long enough to reconcile delayed reports, and handle failed reporting explicitly.

   **Trust assessment:** I found no direct remote unauthenticated `END` forgery: ticket secrecy, peer UID checking and exact connection IDs protect it. Reports from an old connection cannot terminate a session already owned by another connection (`manager.go:263`). The live table intentionally outlives the issuance TTL and normally clears on close; that alone is not a leak.

5. **Medium — Transport classification incorrectly authorizes `SSL_shutdown`.**  
   `cmd/scp81-tlsd/scp81-tlsd.c:331`, `:334`, `:432`.

   Mapping `SSL_R_UNEXPECTED_EOF_WHILE_READING` to a resumable transport loss is consistent with the application’s recovery policy. However, it is still OpenSSL’s fatal `SSL_ERROR_SSL` result. The common transport exit then calls `SSL_shutdown`; it also does so after `SSL_ERROR_SYSCALL`. OpenSSL prohibits further I/O, including shutdown, after either result. [OpenSSL 3.0 error contract](https://docs.openssl.org/3.0/man3/SSL_get_error/).

   **Fix:** Return separate classifications for administration recovery and whether TLS shutdown is permissible. Close the socket directly after fatal SSL/SYSCALL results. Handle retryable WANT results separately.

   Error queues are cleared before TLS I/O and inspected in the same thread; I found no stale-queue defect or buffer-overflow/use-after-free introduced by the new reporting buffers.

6. **Medium — Slow session work can stall the entire manager; persistence can regress.**  
   `internal/scp81/handler.go:201`, `:204`, `:298`, `:409`; `internal/scp81/manager.go:294`, `:473`; `internal/scp81/store.go:481`.

   Two distinct concurrency problems remain:

   - A request holds `s.mu` during database/HSM work. Another request takes `m.mu` and waits for that session lock, blocking unrelated cards, releases and triggers. HTTP socket timeouts do not themselves impose a backend-operation context deadline.
   - Asynchronous persistence snapshots are written without ordering. An earlier “interrupted” snapshot can commit after the final “completed” write, leaving inconsistent session history.

   **Fix:** Avoid waiting for session locks while holding `m.mu`, with map/ownership revalidation afterward; explicitly bound backend work. Serialize persistence per session or add a monotonically increasing state revision and conditional updates.

   I found no demonstrated `s.mu` → `m.mu` inversion: terminal callbacks release `s.mu` before `afterFinish`, and publisher callbacks run outside those locks.

7. **Medium — SGP.02 formatting is selected by identity syntax.**  
   `internal/scp81/handler.go:500`; `specs/sgp02.txt:1635`, `:1781`.

   SGP.02 §2.4.4.1 permits dedicated PSK identity formats, particularly for derived keys. Such a card is represented here as opaque and can still receive a definite-length custom script, contrary to §2.4.4.4.

   **Fix:** Track the card’s protocol profile independently of identity format, or emit indefinite-length scripts universally.

8. **Low — Resume equality ignores part of the request target.**  
   `internal/scp81/handler.go:61`, `:191`.

   `/scp81/admin?x=1` and `/scp81/admin?x=2` compare equal; escaped path aliases also collapse. This does not restore arbitrary historical replay, but contradicts exact request-URI binding and unexpected-URI handling.

   **Fix:** Compare the complete request target, or reject queries and noncanonical escaped paths for these generated endpoints.

**C. Disputable documented policies**

| Policy | Specification assessment |
|---|---|
| **Restart after a fresh first POST** — `handler.go:239` | Correctly documented now as an extension. Amendment B §3.5 requires the card to resume after valid exchanges; server-directed restart is permitted in response to that resume. A fresh POST is not the specified recovery sequence. It can repeat already executed non-idempotent operations. |
| **204 when no session exists** — `handler.go:260`, `:264` | Defensible for a valid initial request with nothing to deliver. Blanket 204 for a stale continuation, resume or invalid protocol header conflicts with §3.4.2’s error-response requirement for unexpected URIs/invalid headers. Validate first; distinguish an empty work queue from lost session state. |
| **Failed handshake is telemetry only** — `manager.go:235` | Defensible server policy. Section 3.5 requires discarding an administration attempt after a security/authorization failure, particularly at the card. It does not authenticate an identity claimant or authorize that claimant to destroy an existing server-side pending attempt. Terminating the failed TLS connection while retaining unrelated pending state preserves that distinction. |

The earlier cipher-suite qualification still applies: GCM is supported by SGP.02, but is not listed in Amendment B v1.1.1 alone; `--allow-null` is not suitable for SGP.02’s minimum security profile.