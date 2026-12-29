// Reproduce a shared outbound cap without changing system networking. The
// Relay -> Host control socket and all Relay -> device sockets share one clock.
import assert from 'node:assert/strict';
import { openTransport } from '../connector/dist/transport.js';
import { cluster, json, total } from './cluster.mjs';
import { sharedEgress } from './link.mjs';
import { measure, payload, quantiles } from './workload.mjs';

const mbps = Number(process.env.MBPS ?? 3);
const rounds = Number(process.env.ROUNDS ?? 5);
assert.ok(Number.isFinite(mbps) && mbps >= 1 && mbps <= 1000);
assert.ok(Number.isSafeInteger(rounds) && rounds > 0 && rounds <= 100);
const link = sharedEgress(mbps);

let c, raw;
try {
  c = await cluster({ via: link.via });
  raw = await openTransport({ ...c.options, gzip: false }, c.key);
  const expected = await (await fetch(c.upstream + '/direct', { method: 'POST', body: '{}' })).text();
  assert.ok(expected.endsWith('data: [DONE]\n\n'));
  console.log(`Loopback, shared Relay egress=${mbps} Mbps, synchronized bursts=${rounds}`);
  console.log('bytes,c,input,encoding,egress_B_per_call,first_median_ms,first_max_ms,full_max_ms');
  let requests = 0, bytes = 0, compressed = 0;
  async function burst(size, concurrency, kind, compress) {
    const client = compress ? c : raw;
    const data = payload(size, kind);
    await Promise.all(Array.from({ length: concurrency }, () => json(client.baseURL, '/models', c.key)));
    const before = link.sent, times = [];
    for (let round = 0; round < rounds; round++) {
      const send = () => measure(client.baseURL + '/chat/completions', c.key, data, expected);
      times.push(...await Promise.all(Array.from({ length: concurrency }, send)));
    }
    requests += times.length;
    if (compress) compressed += times.length;
    bytes += times.length * size;
    const first = times.map(t => t.first);
    console.log([size, concurrency, kind, compress ? 'zstd' : 'identity', Math.round((link.sent - before) / times.length),
      quantiles(first)[0], Math.round(Math.max(...first)), Math.round(Math.max(...times.map(t => t.full)))].join(','));
  }
  for (const n of [662472, 1477544, 3174568]) {
    for (const k of [1, 2, 4]) await burst(n, k, 'code', true);
  }
  await burst(1477544, 1, 'code', false);
  await burst(1477544, 1, 'binary', true);
  const stats = await (await fetch(c.upstream + '/stats')).json();
  assert.equal(stats.requests, requests + 1);
  assert.equal(stats.zstdPosts, compressed, 'Unexpected request compression fallback');
  await c.restartHost();
  const { days, unsaved } = await json(c.baseURL, '/usage', c.key);
  assert.equal(unsaved, false);
  const sum = total(days, 'deepseek');
  assert.deepEqual(sum, {
    Calls: requests, Measured: requests, Failures: 0, Interrupted: 0, Bytes: bytes,
    Input: 12345 * requests, Output: 279 * requests, Cached: 9000 * requests,
  });
  console.log('verified_after_restart', JSON.stringify(sum));
} finally {
  try {
    await raw?.close();
    await c?.close();
  } finally {
    link.close();
  }
}
