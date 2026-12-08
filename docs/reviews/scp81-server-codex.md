# Codex review: SCP81 server side (feat/scp81 at c47014d)

Run: `codex exec -s read-only --skip-git-repo-check` (local Windows codex, default model) over cmd/scp81-tlsd, internal/scp81, internal/keystore, internal/migrate, pkg/scp81, pkg/globalplatform/putkey.go, pkg/expanded, the SCP81 API and executor parts, docs, with the spec texts (GP Amendment B v1.1.1, SGP.02, SGP.11, ETSI TS 102 225/102 226/102 223/103 481, 3GPP TS 31.111/31.124). Output verbatim below; the fixes are in commit 22ecffd and the residuals in [scp81-server-codex-rereview.md](scp81-server-codex-rereview.md).

---

Read-only static review against the supplied specifications. No files were modified. Tests were not run: this snapshot has no `go.mod`, and the interop suite requires external TLS clients and services.

**Findings**

1. **High — An unauthenticated client can fail another card’s pending campaign.**  
   `cmd/scp81-tlsd/scp81-tlsd.c:365`, `internal/scp81/keyservice.go:148`, `internal/scp81/manager.go:230`.

   A client submits a known PSK identity, receives the server’s handshake flight, and supplies an incorrect PSK proof. The terminator reports `FAIL`; the engine deletes that card’s pending session or fails its interrupted session. Knowing the identity is enough—successful authentication is never established. Repeating this can consume campaign retries and generate replacement SMS triggers.

   Amendment B §3.5 requires discarding an administration session after a security failure; it does not establish that an unauthenticated claimant owns an existing pending session.

   **Fix:** Treat failed handshakes as unauthenticated telemetry. Do not mutate a card’s campaign/session solely from a PSK lookup ticket. Apply rate limits and let authenticated session events or campaign deadlines drive state transitions.

2. **High — Resume accepts obsolete requests and reissues already completed scripts.**  
   `internal/scp81/handler.go:88`, `internal/scp81/handler.go:156`, `internal/scp81/handler.go:242`.

   Every answered URI remains replayable throughout the session. After scripts A and B have completed and C is outstanding, a new connection can resume at the initial admin URI and receive A again. The engine nevertheless retains C as its outstanding script. Cached replay also ignores whether the repeated POST’s body and result headers match the original request.

   Amendment B §3.5 permits repeating the **last** request or deliberately restarting the session. This implementation performs neither consistently: it replays arbitrary history without rewinding session state. Non-idempotent scripts can execute twice.

   **Fix:** Retain only the last replayable exchange, bind it to the original request body and relevant headers, and reject older URIs. Implement a deliberate restart as a separate state transition.

3. **High — Connection takeover is not atomic with request processing.**  
   `internal/scp81/handler.go:65`, `internal/scp81/handler.go:76`, `internal/scp81/handler.go:144`, `internal/scp81/handler.go:156`.

   An old connection can pass `sessionFor`, pause, and then continue after a new connection has taken over. On acquiring `s.mu`, the handler checks `done` but never rechecks `s.connID == ci.ID`. That old request can consume results, advance the script, or fail the session now owned by the new connection. The comment promising that old requests receive 409 is therefore only partially true.

   **Fix:** Validate the connection ID or ownership generation under the same lock used to process each request. Include protocol-error transitions in that check, and validate a resume request before committing takeover.

4. **High — Key activation can activate different keys from those delivered to the card.**  
   `internal/scp81/handler.go:367`, `internal/scp81/handler.go:325`, `internal/scp81/store.go:282`.

   PUT KEY materialization reads the pending keys, but activation later updates whatever rows are currently pending at that KVN. A concurrent upsert import can replace the pending set between those operations. The card installs set A; the engine activates set B and retires the old set, losing agreement on the PSK.

   **Fix:** Give each pending set an immutable revision. Bind the session to that revision and activate it with a transactional compare-and-swap. Reject replacement of an in-flight revision or retain both revisions explicitly for recovery.

5. **High — Rotation can retire the working key set without provisioning a usable replacement.**  
   `internal/scp81/handler.go:378`, `internal/scp81/handler.go:390`, `internal/scp81/store.go:284`, `internal/scp81/store.go:296`.

   Materialization checks only that the pending set is nonempty and its KIDs are consecutive. It does not require the configured PSK at `psk_kid` and a DEK at `psk_kid + 1`. For example, a pending set containing only an AES DEK can produce a successful PUT KEY, after which activation retires the working PSK and changes the configured KVN to a version with no PSK.

   Derived-PSK cards are also allowed through this path despite `docs/scp81.md` saying they cannot rotate from stored values. Installing a random stored PSK does not change `psk_source`, so subsequent handshakes continue deriving a different key.

   **Fix:** Before transmitting PUT KEY, validate the replacement against the card’s configured PSK/DEK identifiers and source. Reject this rotation path for derived PSKs unless it explicitly changes the derivation configuration. Require PUT KEY-specific success conditions before retiring the old set.

6. **Medium — An expired resume timer can fail an already resumed session.**  
   `internal/scp81/manager.go:265`, `internal/scp81/handler.go:158`.

   `resumeTimer.Stop()` does not guarantee that its callback has stopped. A callback already running and waiting for `s.mu` will call `finish` after takeover releases the lock, failing the resumed session with “did not resume.” The callback does not verify that the session remains interrupted or that it belongs to the same interruption.

   **Fix:** Associate each interruption with a generation and have the timer atomically verify that generation and `connID == 0` before marking the session failed.

7. **Medium — Custom plans can violate SGP.02’s mandatory indefinite-length command format.**  
   `internal/scp81/plan.go:72`, `internal/scp81/handler.go:364`.

   Plan validation accepts both `AA` definite-length and `AE` indefinite-length scripts. Materialization forwards either unchanged, including to SGP.02 cards. SGP.02 §2.4.4.4 expressly requires indefinite-length expanded command structures over HTTP. The built-in templates use the required format; custom scripts bypass that restriction.

   **Fix:** Enforce `expanded.Indefinite` for SGP.02 sessions, or decode and re-encode validated scripts before transmission. Keep definite-length support only for profiles that permit it.

8. **Medium — Post-handshake TLS failures are treated as resumable transport failures.**  
   `cmd/scp81-tlsd/scp81-tlsd.c:336`, `internal/scp81/manager.go:263`.

   After the handshake, `relay` returns for fatal TLS errors without reporting their classification. The engine sees only a closed Unix connection and places the administration session into its resume window. A bad-record-MAC or other TLS protocol failure therefore follows the same path as a broken TCP connection.

   Amendment B §§3.3.1 and 3.3.4 distinguish TLS failure, which terminates administration, from communication breakdown, which permits resume.

   **Fix:** Report authenticated connection termination reasons through a separate control mechanism bound to the established connection. Terminate administration on fatal TLS errors; retain resume only for qualifying transport failures.

9. **Medium — “Opaque” identities are not always matched byte for byte.**  
   `pkg/scp81/identity.go:90`, `internal/scp81/store.go:341`, `internal/scp81/keyservice.go:169`.

   `LookupKey` automatically classifies any syntactically valid SGP.02-looking identity as SGP.02, regardless of the configured `identity_format`. An opaque identity containing an uppercase SGP.02-shaped string consequently also accepts its lowercase spelling. For a deriver that uses the exact identity bytes, those spellings resolve to the same card but can derive different PSKs.

   The primary-key collision checks prevent the straightforward two-card overwrite; the defect is unexpected aliasing and inconsistent derivation, not a demonstrated cross-card authentication bypass.

   **Fix:** Index opaque identities by their exact bytes independently of SGP.02 normalization. Resolve both namespaces with an explicit ambiguity policy, or reject structured-looking opaque identities during provisioning.

10. **Medium — Configuring a separate sidecar UID does not grant it access to the sockets.**  
    `internal/scp81/sockets.go:15`, `internal/scp81/sockets.go:29`, `internal/scp81/config.go:31`.

    The directory is created/chmodded to 0700 and the sockets to 0600, owned by the engine user. `SCP81_SIDECAR_UID` changes only the credential check. A different, unprivileged sidecar UID cannot traverse the directory or connect to either socket, so the advertised configuration fails before `SO_PEERCRED` can authorize it.

    **Fix:** Establish explicit ownership or a dedicated group/ACL for the sidecar, while preserving the exact UID check. Validate effective socket accessibility at startup.

11. **Medium — The key-service line limit does not bound allocation or concurrent work.**  
    `internal/scp81/keyservice.go:124`, `internal/scp81/keyservice.go:135`, `internal/scp81/keyservice.go:170`.

    A 1024-byte `bufio.Reader` does not limit `ReadString`: it accumulates until newline or error. The 1000-byte check runs only afterward. An allowed-UID peer can send a large unterminated line and force allocation throughout the five-second deadline. Connections also create unbounded goroutines, and the socket deadline does not impose a deadline on `ResolvePSK`’s database/HSM work.

    This requires access to the trusted local socket, rather than an ordinary remote TLS client.

    **Fix:** Use a bounded line reader that fails immediately on overflow, cap concurrent key-service requests, and derive a per-request context deadline for resolution.

12. **Low — Content-Type comparison rejects equivalent valid MIME syntax.**  
    `internal/scp81/handler.go:286`, `internal/scp81/handler.go:355`.

    The comparison lowercases and removes spaces rather than parsing media types. A response with `version="1.0"` is rejected although its parameter value is equivalent to `version=1.0`. The resulting protocol error fails the whole administration session.

    **Fix:** Use `mime.ParseMediaType`; compare the media type and required version parameter semantically.

**Arguments against broader readings**

| Choice and location | Assessment |
|---|---|
| Generated Next-URI paths, `internal/scp81/manager.go:348` | Defensible. Amendment B does not require `?cmd=N`; its own examples use relative paths. The defect is accepting obsolete exchanges, not the URI spelling. |
| Restart after a fresh first POST, `internal/scp81/handler.go:170` | A careful reader can challenge the comment’s justification. §3.5 permits the **server** to restart after a resume request; it also requires the card to use resume after valid exchanges. Accepting a fresh POST is a recovery extension, not an explicitly specified card behavior. Make that policy explicit, particularly for non-idempotent plans. |
| 204 when no session is pending, `internal/scp81/handler.go:187` | Defensible for a valid initial request with nothing to do. Less defensible for an arbitrary stale continuation URI: §3.4.2 says an unexpected URI should receive an error. The blanket 204 masks expired or lost session state. |
| 400 outside the admin path, `internal/scp81/handler.go:58` | Supported by §3.4.2’s requirement to return an error for an unexpected URI. No basis to demand 204 universally. |
| Wrong-PSK failure marked retryable, `internal/scp81/manager.go:230`, `internal/executor/worker.go:1453` | A new trigger can reasonably represent a new administration attempt; that is different from resuming the failed TLS session. SGP.02 §2.4.4.5 also calls for retrying/fixing temporary errors. Neither reading justifies allowing an unauthenticated claimant to fail an existing card attempt. |
| AES-GCM preference, `cmd/scp81-tlsd/scp81-tlsd.c:507` | SGP.02 explicitly permits it. Amendment B v1.1.1 alone lists CBC-SHA256 and NULL-SHA256 for TLS 1.2, so calling GCM strictly conformant to that document alone overstates the case. `--allow-null` is incompatible with SGP.02’s stated minimum security. |
| MFL and exact TLS alerts | The requirement is to support negotiation down to 512 bytes, not to make every application write at most 512 bytes; OpenSSL performs record fragmentation. Exact alert numbers are not mandated by the cited SCP81 clauses, so interop expectations should not be elevated into additional specification requirements. |

The interop evidence also has a specific limit: `cmd/scp81-tlsd/interop/replay_adaptive.py:102` reads an entire response before applying a vector’s `partial_bytes` disconnect. That tests reconnect/replay after client-side discard, but does not establish behavior during an actual truncated TLS/HTTP response or concurrent takeover.