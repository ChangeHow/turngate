# Host

`internal/server/` owns listeners, TLS, the outbound tunnel and worker lifecycle.
`internal/gateway/` serves both entry paths. Keep device and account management
in the local `cmd/turngate/` CLI, sharing `internal/devicekey/` and `internal/accounts/`.

## Dispatch and response handling

```text
Device -> auth -> decode and validate -> route -> plan -> vendor
                                                           |
Device <--------- forward and flush SSE bytes <-------------+
                         |
                  observe complete events
                         |
                  settle once -> bounded queue -> batch writer
```

- In `discovery.go` publish the catalog and routes together. Preserve known
  routes on per-account discovery failure and report `stale`. A successful
  empty result withdraws routes. Reject late results from replaced accounts.
  Eligible cold misses share discovery before dispatch.
- `gateway.go` matches the protocol path and base model ID. Recheck device
  authorization before dispatch. Bind billing to the route used at submission.
  Keep vendor credentials, fixed HTTPS endpoints and required field changes
  in `plans.go`. Never follow redirects or accept arbitrary targets.
- Add plans using the [design guide](../DESIGN.md#增加套餐). Keep quota failure
  isolated per vendor. Preserve explicit unavailable and unsupported states.
- Forward successful response bytes unchanged. In `usage.go` flush SSE chunks
  before observing complete events. Propagate cancellation upstream and settle
  already observed usage even on delivery failure.

## Accounting and Agent activity

- `observation.go` shares decoded frames across terminal state, usage, billing
  and tool analysis. Keep per-request observation lightweight and synchronous.
  Malformed tool fields must not invalidate usage or alter delivery.
- Count once when attempting vendor submission. Local rejection costs no call.
  Failures can have measured usage; missing measurements stay unknown.
  HTTP 200 alone does not establish successful generation.
- `tools.go` and `tool_week.go` count model-initiated calls across devices.
  Only complete observations contribute detailed distributions. Count the
  outer `execute` only. Keep Skill names in memory and persist category digests
  and counts only. Tool initiation does not prove execution succeeded.
- Send bounded settlement metadata to `writer.go`. Never wait for disk on
  model or quota requests. On overflow record drops; never replay requests
  to fill gaps. Reports may wait for prior writes. Drain on shutdown and handoff.
- Preserve the daily ledger, minute breakdown and activity aggregates.
  Surface unconfirmed writes as `unsaved`; retain unattributed differences.
  See [accounting semantics](../DESIGN.md#统计一致性). Run `make check-host`
  from the repository root.

## Updates

Follow the [SOP](../deploy/update-and-release.md). Apply staged accounts with
`turngate auth apply`. Use `turngate upgrade` for compatible workers. Listener,
TLS, tunnel and supervisor changes require a controlled restart.

```text
Supervisor retains listeners, device TLS and Relay registration
    current worker -> drain requests and writes -> verified handoff
    candidate      -> preflight without serving -> active worker
```

Keep one dispatcher and ledger owner. Candidates never listen or register.
Queue new requests briefly during handoff and verify configuration and ledger
before switching. On pre-handoff failure keep the current worker. After takeover,
recover from disk through the service manager if the worker dies. Never revive
stale in-memory totals. Protect ledger backups, retain rollback files and verify
the loaded build, remote models and usage.
