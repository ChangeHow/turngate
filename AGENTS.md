# Project scope

Turngate is a personal model gateway. `host/` and `relay/` are independently
buildable Go modules. `connector/` is the TypeScript OpenCode/OpenChamber
extension and owns the client transport. There is no standalone Go client.
Keep their wire contract in `protocol/` and exercise it across the real
applications on every protocol change.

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
