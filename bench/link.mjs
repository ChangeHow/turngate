import assert from 'node:assert/strict';
import { once } from 'node:events';
import { connect, createServer } from 'node:net';
import { Transform } from 'node:stream';

// One outbound clock for both Relay -> Host and Relay -> devices.
export function sharedEgress(mbps) {
  assert.ok(Number.isFinite(mbps) && mbps >= 1 && mbps <= 1000);
  const servers = [], sockets = new Set();
  let due = 0, sent = 0;
  async function via(address) {
    assert.match(address, /^127\.0\.0\.1:\d+$/);
    const server = createServer(peer => {
      const relay = connect(Number(address.split(':')[1]), '127.0.0.1');
      for (const socket of [relay, peer]) {
        sockets.add(socket);
        socket.on('error', () => socket.destroy());
        socket.once('close', () => {
          sockets.delete(socket);
          relay.destroy();
          peer.destroy();
        });
      }
      peer.pipe(relay);
      relay.pipe(new Transform({
        transform(data, _, done) {
          const now = performance.now();
          due = Math.max(due, now) + data.length * 8 / (mbps * 1000);
          sent += data.length;
          setTimeout(() => done(null, data), due - now);
        },
      })).pipe(peer);
    });
    servers.push(server);
    server.listen(0, '127.0.0.1');
    await once(server, 'listening');
    return `127.0.0.1:${server.address().port}`;
  }
  return {
    via,
    get sent() { return sent; },
    close() {
      for (const socket of sockets) socket.destroy();
      for (const server of servers) server.close();
    },
  };
}
