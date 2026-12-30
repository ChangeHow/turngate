# Project scope

Turngate is a personal model gateway. `host/` and `relay/` are independently
buildable Go modules. `connector/` is the TypeScript OpenCode/OpenChamber
extension and owns the client transport. There is no standalone Go client.
Keep their wire contract in `protocol/` and exercise it across the real
applications on every protocol change.

# Architecture

- OpenCode's native adapters send model requests to Connector's temporary
  loopback listener. Connector replaces the instance token with the device
  credential. OpenChamber's UI uses private IPC for management and usage.
- Remote path: Connector → Relay data TCP → authenticated yamux stream →
  home Host → vendor. Host initiates the outbound TLS control connection.
  Connector verifies Host over a separate end-to-end TLS session. Local mode
  bypasses Relay and uses Host loopback with the same auth, routes and ledger.
- Relay pairs each connection with the single registered Host. A replacement
  registration displaces the previous session. Never start a second live Host
  for a smoke test. Host alone handles device authorization, vendor accounts,
  model discovery, routing, quotas and accounting. Its CLI runs on Host.
- See [design](DESIGN.md) and [wire contract](protocol/README.md).

# Updates and releases

Follow the [SOP](deploy/update-and-release.md). Resolve targets from local
`.state/operations.md` when present and verify live state before acting.
Reuse confirmed decisions. Treat source pushes, service updates, plugin
publication and installation on specific machines as separate outcomes.

- **Host:** use `turngate auth apply` for staged account changes and
  `turngate upgrade` for compatible request workers. Listener, TLS, tunnel
  and supervisor changes require a controlled restart. Protect the ledger,
  verify the loaded build, remote models and usage, and retain rollback files.
- **Relay:** update only when its transport changes require it and deployment
  is explicitly approved. Restarting drops active remote streams. Drain first,
  keep independent access, verify Host registration and the remote data path.
- **Connector:** default to the next patch for compatible changes in the
  current 0.x line. Confirm breaking changes and larger bumps. Keep source on
  `main`; publish a separate package commit under immutable `vX.Y.Z` and
  move the `latest` tag with an explicit old-value lease. Verify installation
  from Git and upgrade from the previous release. Check each requested
  OpenChamber host separately; publishing does not update installed copies.

# Security and operations

- Run locally by default. Never expose a listener, alter a live network,
  purchase resources or deploy a relay without explicit approval. Check the
  hosting provider's permitted uses before deployment.
- Keep vendor credentials on the home server. Only paired devices receive
  gateway keys. The relay must never terminate the model API's TLS session.
- Never persist prompts, model output, tool arguments, attachments, request
  headers, secrets or raw upstream errors. Persist aggregate counts only.
- Use standard TLS verification. No retry of model POSTs, no protocol
  conversion, no shared compression state.
- Only Host understands model usage and persists aggregates. Relay forwards
  opaque bytes and may count transport events only. Do not import one
  application's implementation into another.

# Verification

All Connector agent tools must support Code Mode and remain unpinned
(`options: { codemode: true, pinned: false }`). Return JSON for both success
and failure. Verify discovery and execution without exposing credentials.

Run `gofmt`, `go vet ./...` and `go test -race ./...` in both Go modules.
Build the connector, run `node --test connector/test.mjs` and the cross-process
contract checks (`make check`). Use synthetic upstreams and temporary
credentials. Exercise streaming, cancellation, bad keys, partial quota
failure and usage accounting. Report live checks separately from fixtures.
Do not commit or push without confirmation.
