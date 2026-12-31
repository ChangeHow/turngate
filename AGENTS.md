# Turngate

Turngate is a personal model gateway. All vendor calls leave through the home
Host. The three applications build and ship independently.

```text
OpenCode -> Connector -- TCP --> Relay <-- TLS + yamux -- Host -> Vendor
                |                                          |
                +--------- end-to-end TLS via Relay -------+
                +--------- loopback HTTP when local -------+
```

Host opens the outbound tunnel. Connector verifies Host independently.
Local mode bypasses Relay and uses the same device auth, routes and ledger.

## Where to work

Before changing or operating a component, read its guide, even for commands
run from the repository root. For cross-component work, read each affected guide.

- [Connector](connector/AGENTS.md): TypeScript OpenCode/OpenChamber extension,
  client compatibility, transport, UI and agent tools. No standalone Go client.
- [Relay](relay/AGENTS.md): Go TCP and yamux pairing, opaque forwarding and
  transport diagnostics.
- [Host](host/AGENTS.md): Go server and local CLI, device authorization,
  accounts, discovery, routing, vendor requests, quotas and accounting.
- [Wire changes](protocol/AGENTS.md): compatibility and cross-process checks.
  Share the [wire contract](protocol/README.md) only. Never import another
  application's implementation. See [design](DESIGN.md) for rationale.

## Shared constraints

- Verify TLS normally. Never terminate model API TLS at Relay. Only paired
  devices receive gateway keys. Keep vendor credentials on Host.
- Preserve native protocols, stream promptly and propagate cancellation.
  Never replay a model POST or share compression state across requests.
- Use the model's display name for every user-facing model label. Never fall
  back to the model ID when the display name is missing.
- Persist only aggregates for telemetry. Never log or store prompts, outputs,
  tool arguments, attachments, request headers, secrets or raw upstream errors
  in diagnostics or statistics.
- Run locally by default. Never start a second Host against the live Relay:
  registration displaces the current session. Require explicit approval before
  exposing listeners, changing live networks, buying resources or deploying Relay.

## Updates and releases

Follow the [SOP](deploy/update-and-release.md) and target component guide.
Use `.state/operations.md` when present, verify live state and reuse confirmed
decisions. Treat source pushes, service updates, plugin publication and each
installation separately. Do not commit or push without confirmation.

## Verification

For implementation and release checks, run `gofmt` on Go changes and `make check`
from the root (Go vet and race tests, Connector build and tests, cross-process
contracts). Use synthetic upstreams and temporary credentials. Exercise streaming,
cancellation, bad keys, partial quota failure and accounting. Report live results
separately from fixtures.
