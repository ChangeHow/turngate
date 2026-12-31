# Connector

Connector owns the client side of the [wire contract](../protocol/README.md).
Keep model traffic independent of UI availability.

```text
OpenCode native adapter -> temporary loopback -> transport -> Host
OpenChamber UI -> service -> private IPC -> workspace plugin -> Host
```

## Model selection and transport

- In `src/compat/`, validate Host's catalog and filter by the client's native
  protocols. Add client adapters here. Register one `turngate` provider with
  the appropriate Responses or Chat Completions adapter per model.
- Keep selector IDs separate from upstream model IDs. Speed options use the
  base route plus `service_tier`; explicit routes take precedence. Derive
  reasoning variants from compatible client templates and ignore our own
  registrations on updates. See [model configuration](README.md).
- `src/plugin/` owns registration, lifecycle and local preferences. Renaming,
  hiding or limiting a model must not change Host routing or historical totals.
  Discovery may retry transient failures. Disable generation retries.
- In `src/transport.ts`, accept only model POSTs with an instance token on
  loopback. Reject requests with `Origin`. Replace the token with the device
  credential for Host. Keep device secrets out of native provider settings.
  Retire the listener and token on unload without aborting accepted requests.
- `src/compression.ts` uses the bundled `compress/` Go helper over private
  stdio. Negotiate remote request encoding via authenticated model discovery.
  Encode independently; fall back to plain bytes only before the first send.

## Management and usage

- `src/service.ts` uses per-workspace private IPC registrations. Remove only
  the closing workspace's entry. Share local preferences via atomic updates.
- `src/usage.ts` reads Host aggregates across devices, including Agent activity.
  Coalesce in-flight reads, load quotas independently and pause hidden panels.
  Replace today's group, reload history on Host date changes and clear it on
  auth rejection. Invalidate reads across workspaces for the same pairing
  after generation; late results must not repopulate stale caches.
- Keep local runtime diagnostics aggregate-only and independent of model
  delivery. Never parse prompts for diagnostics.
- Agent tools require `options: { codemode: true, pinned: false }` and JSON
  for success and failure. Verify Code Mode discovery and execution without
  exposing credentials. Run `make check-connector` from the repository root.

## Release

Default to the next compatible 0.x patch. Confirm breaking changes and larger
bumps. Keep source on `main`; publish a separate package commit under immutable
`vX.Y.Z`. Move `latest` with an explicit old-value lease. Verify Git installation
and upgrade from the previous release. Check each requested OpenChamber host
separately; publishing does not update installed copies. Follow the [SOP](../deploy/update-and-release.md).
