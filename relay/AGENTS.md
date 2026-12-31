# Relay

Keep `internal/relay/` limited to connection pairing and byte transport.

```text
Connector -- data TCP --> Relay <-- authenticated TLS control -- Host
             one TCP connection <-> one yamux stream
```

- Host initiates the control connection. After registration Relay opens
  streams as the yamux client. Only one Host session is current. Replacement
  closes displaced streams; disconnects never trigger replay.
- Pair each data connection only with the registered Host. Never accept a
  client-supplied destination. The first data bytes belong to inner TLS.
  No HTTP, WebSocket, proxy headers or extra authentication prefix.
- Preserve bidirectional streaming and TCP half-close: a device that finishes
  writing may still need the rest of the response. Release streams on teardown.
- Keep registration credentials separate from device keys. Treat the control
  digest as a secret. Relay needs no Host private key or vendor credentials.
  Count transport events only. Never inspect payloads or collect model usage.

Run `make check-relay` from the repository root. Check replacement, disconnects
and half-close with isolated endpoints against the [contract](../protocol/README.md).

Deploy only for required transport changes with explicit approval. Check the
hosting provider's permitted uses first. Restart drops active remote streams:
drain requests, retain independent access, then verify Host registration and
the remote data path using the [SOP](../deploy/update-and-release.md).
