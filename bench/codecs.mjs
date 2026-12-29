// Compare the original Node gzip and both Go codecs through the same native
// adapter, TLS connection, Relay, Host, ledger and streaming synthetic vendor.
import assert from 'node:assert/strict';
import { promisify } from 'node:util';
import { gzip } from 'node:zlib';
import { compressor } from '../connector/dist/compression.js';
import { openTransport } from '../connector/dist/transport.js';
import { cluster, json, total } from './cluster.mjs';
import { sharedEgress } from './link.mjs';
import { measure, payload, quantiles } from './workload.mjs';

const mbps = Number(process.env.MBPS ?? 0);
const rounds = Number(process.env.ROUNDS ?? (mbps ? 3 : 30));
const size = 1477544;
const kinds = process.env.KIND ? [process.env.KIND] : ['code', 'stdlib', 'binary', 'history'];
assert.ok(Number.isFinite(mbps) && mbps >= 0);
assert.ok(Number.isSafeInteger(rounds) && rounds >= 1 && rounds <= 1000);
const nodeGzip = promisify(gzip);
const link = mbps ? sharedEgress(mbps) : undefined;
const clients = [];
let c;
try {
  c = await cluster(link ? { via: link.via } : {});
  const expected = await (await fetch(c.upstream + '/direct', { method: 'POST', body: '{}' })).text();
  assert.ok(expected.endsWith('data: [DONE]\n\n'));
  for (const name of ['raw', 'node-gzip', 'go-gzip', 'go-zstd']) {
    const go = compressor();
    const timings = [];
    const transport = await openTransport({ ...c.options, gzip: name !== 'raw' }, c.key, undefined, {
      close: go.close,
      async encode(data, encoding, signal) {
        const start = performance.now();
        const result = name === 'node-gzip' ? await nodeGzip(data, { level: 3 }) : await go.encode(data, encoding, signal);
        assert.equal(encoding, name === 'go-zstd' ? 'zstd' : 'gzip');
        assert.ok(result && result.length < data.length, `Unexpected compression fallback: ${name}`);
        timings.push({ ms: performance.now() - start, bytes: result.length });
        return result;
      },
    });
    clients.push({ name, transport, timings });
  }
  let calls = 0;
  console.log(`Shared Relay egress=${mbps || 'uncapped'} Mbps, rounds=${rounds}, raw=${size} B`);
  console.log('kind,c,route,n,body_B,relay_up_B,relay_down_B,encode_p50_ms,encode_p95_ms,first_p50_ms,first_p95_ms,full_p95_ms,raw_MB_s,under_2s');
  for (const kind of kinds) {
    const data = payload(size, kind);
    for (const concurrency of [1, 2, 4]) {
      for (const { name, transport, timings } of clients) {
        // Only /models negotiates zstd. A client without the advertisement
        // takes the exact gzip compatibility route used with older Hosts.
        const warmup = name === 'go-zstd' ? '/models' : '/usage';
        const burst = fn => Promise.all(Array.from({ length: concurrency }, fn));
        const send = () => measure(transport.baseURL + '/chat/completions', c.key, data, expected);
        await burst(() => json(transport.baseURL, warmup, c.key));
        if (!link) {
          await burst(send);
          calls += concurrency;
        }
        timings.length = 0;
        const before = await c.metrics();
        const results = [];
        const start = performance.now();
        for (let i = 0; i < rounds; i++) results.push(...await burst(send));
        const duration = performance.now() - start;
        const after = await c.metrics();
        const n = results.length;
        calls += n;
        assert.equal(timings.length, name === 'raw' ? 0 : n);
        const body = timings[0]?.bytes ?? size;
        assert.ok(timings.every(t => t.bytes === body));
        const encode = timings.length ? quantiles(timings.map(t => t.ms)) : [0, 0];
        const first = quantiles(results.map(t => t.first));
        const full = quantiles(results.map(t => t.full));
        console.log([kind, concurrency, name, n, body,
          Math.round((after.up - before.up) / n), Math.round((after.down - before.down) / n),
          encode[0], encode[1], first[0], first[1], full[1], (size * n / duration / 1000).toFixed(2),
          results.filter(t => t.first <= 2000).length].join(','));
      }
    }
  }
  const stats = await (await fetch(c.upstream + '/stats')).json();
  assert.equal(stats.requests, calls + 1);
  assert.equal(stats.zstdPosts, calls / clients.length, 'Unexpected request compression fallback');
  await c.restartHost();
  const { days, unsaved } = await json(c.baseURL, '/usage', c.key);
  assert.equal(unsaved, false);
  const sum = total(days, 'deepseek');
  assert.deepEqual(sum, {
    Calls: calls, Measured: calls, Failures: 0, Interrupted: 0, Bytes: size * calls,
    Input: 12345 * calls, Output: 279 * calls, Cached: 9000 * calls,
  });
  console.log('verified_after_restart', JSON.stringify(sum));
} finally {
  try {
    await Promise.allSettled(clients.map(({ transport }) => transport.close()));
    await c?.close();
  } finally { link?.close(); }
}
