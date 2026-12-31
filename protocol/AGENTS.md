# Cross-application changes

[README.md](README.md) defines the wire contract. Update it alongside changes
to framing, authentication, routes, fields, errors or capability negotiation.
Keep client preferences and vendor-specific account details out of the contract.

- Identify the producer and consumers. Read the affected [Connector](../connector/AGENTS.md),
  [Host](../host/AGENTS.md) or [Relay](../relay/AGENTS.md) guides. Inner HTTP
  changes normally leave Relay untouched.
- Specify behavior for missing fields, unknown capabilities, partial failures
  and rollback. Preserve the distinction between zero, missing, stale and
  unconfirmed data. Negotiate capabilities before sending model requests.
- Exercise every wire change across real application processes using
  [contract fixtures](../bench/contract.test.mjs) and `make check` at the root.
  Cover local and remote paths, errors, cancellation and mixed old/new versions.
  Use synthetic vendors and temporary credentials.
- Follow the [release SOP](../deploy/update-and-release.md). Roll out compatible
  server support before dependent clients. If compatibility cannot be maintained,
  agree on a coordinated switch before deployment.
