import assert from 'node:assert/strict';
import { cpus } from 'node:os';
import { promisify } from 'node:util';
import { gzip } from 'node:zlib';
import { openTransport } from '../connector/dist/transport.js';
import { cluster, json, total } from './cluster.mjs';
import { measure, payload, quantiles } from './workload.mjs';

const compress = promisify(gzip);
const samples = Number(process.env.SAMPLES ?? 100);
const kind = process.env.KIND ?? 'code';
assert.ok(Number.isSafeInteger(samples) && samples >= 4 && samples <= 10000);
const c = await cluster();
let plain;
try {
  const expected = await (await fetch(c.upstream + '/direct', { method: 'POST', body: '{}' })).text();
  assert.ok(expected.endsWith('data: [DONE]\n\n'));
  plain = await openTransport({ ...c.options, gzip: false }, c.key);
  await json(c.baseURL, '/models', c.key);
  const host = c.local + '/v1/chat/completions';
  const paths = [
    ['direct', c.upstream + '/direct'], ['host', host], ['gzip', host],
    ['relay-raw', plain.baseURL + '/chat/completions'], ['relay-zstd', c.baseURL + '/chat/completions'],
  ];
  let calls = 0, bytes = 0, direct = 1, compressed = 0;
  const records = [];
  console.log(`CPU=${cpus()[0].model} node=${process.version} samples=${samples} synthetic=${kind}`);
  console.log('bytes,c,route,first_p50,first_p95,first_p99,full_p50,full_p95,full_p99,relay_up_B,relay_down_B');
  for (const size of [662472, 1477544, 3174568]) {
    const raw = payload(size, kind);
    for (const concurrency of [1, 2, 4]) {
      for (const [mode, url] of paths) {
        const send = () => measure(url, mode === 'direct' ? undefined : c.key, raw, expected,
          mode === 'gzip' ? data => compress(data, { level: 3 }) : undefined);
        // Warm up one request per worker; include them in the persisted totals.
        await Promise.all(Array.from({ length: concurrency }, send));
        const before = await c.metrics();
        const times = [];
        await Promise.all(Array.from({ length: concurrency }, async (_, index) => {
          for (let i = index; i < samples; i += concurrency) times.push(await send());
        }));
        const after = await c.metrics();
        const first = quantiles(times.map(t => t.first));
        const full = quantiles(times.map(t => t.full));
        console.log([size, concurrency, mode, ...first, ...full,
          Math.round((after.up - before.up) / samples), Math.round((after.down - before.down) / samples)].join(','));
        if (mode === 'direct') direct += samples + concurrency;
        else {
          calls += samples + concurrency;
          if (mode === 'relay-zstd') compressed += samples + concurrency;
          bytes += size * (samples + concurrency);
        }
        if (size === 1477544 && concurrency === 4) records.push([mode, first[1]]);
      }
    }
  }
  const stats = await (await fetch(c.upstream + '/stats')).json();
  assert.equal(stats.requests, calls + direct);
  assert.equal(stats.zstdPosts, compressed, 'Unexpected request compression fallback');
  await c.restartHost();
  const { days, unsaved } = await json(c.baseURL, '/usage', c.key);
  assert.equal(unsaved, false);
  const sum = total(days, 'deepseek');
  assert.deepEqual(sum, {
    Calls: calls, Measured: calls, Failures: 0, Interrupted: 0, Bytes: bytes,
    Input: 12345 * calls, Output: 279 * calls, Cached: 9000 * calls,
  });
  const p95 = Object.fromEntries(records);
  console.log('verified_after_restart', JSON.stringify(sum));
  console.log('1.48MB c4 p95 delta ms', JSON.stringify(Object.fromEntries(
    records.slice(1).map(([mode, ms]) => [mode, +(ms - p95.direct).toFixed(2)]))));
  assert.ok(p95.host - p95.direct < 100, 'Host exceeded the 100 ms incremental p95 target');
} finally {
  await plain?.close();
  await c.close();
}
