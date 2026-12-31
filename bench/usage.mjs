// Measure the Connector's data reads separately from OpenChamber IPC and rendering.
import assert from 'node:assert/strict';
import { setTimeout as delay } from 'node:timers/promises';
import { usageReader } from '../connector/dist/usage.js';
import { cluster, json } from './cluster.mjs';
import { sharedEgress } from './link.mjs';
import { quantiles } from './workload.mjs';

const samples = Number(process.env.SAMPLES ?? 8);
const mbps = Number(process.env.MBPS ?? 0);
assert.ok(Number.isSafeInteger(samples) && samples > 0 && samples <= 1000);
assert.ok(Number.isFinite(mbps) && mbps >= 0);
const link = mbps ? sharedEgress(mbps) : undefined;
const history = {};
const date = new Date();
for (let i = 1; i <= 365; i++) {
  date.setDate(date.getDate() - 1);
  const day = [date.getFullYear(), date.getMonth() + 1, date.getDate()].map(n => String(n).padStart(2, '0')).join('-');
  const counts = { Calls: 4, Failures: 0, Interrupted: 0, Measured: 4, Input: 2000 + 3 * i, Output: 300 + i, Cached: 1100, Bytes: 6100 };
  history[day] = { gpt: counts, glm: counts, deepseek: counts };
}
const c = await cluster({ history, via: link?.via });
try {
  const fresh = (request = fetch) => usageReader(c.key, undefined, request, c.baseURL);
  const plain = (url, options) => fetch(url, { ...options, headers: { ...options.headers, 'accept-encoding': 'identity' } });
  const reader = fresh();
  const expected = await fresh(plain).activity();
  assert.equal(expected.summary.unsaved, false);
  assert.equal(expected.days.at(-2).value, 12);
  const initial = await reader.activity();
  assert.deepEqual(initial, expected);
  const plans = await reader.quotas();
  assert.ok(plans.quotas.some(q => q.label === 'GLM' && q.status === 'unavailable'));
  assert.ok(plans.quotas.some(q => q.label === 'DeepSeek' && q.status === 'ok'));
  console.log(`Shared Relay egress=${mbps || 'uncapped'} Mbps, samples=${samples}, history=365 days`);
  console.log('read,p50_ms,p95_ms,relay_up_B,relay_down_B');
  async function measure(name, read, check, idleMs = 0) {
    const before = await c.metrics();
    const times = [];
    for (let i = 0; i < samples; i++) {
      if (idleMs) await delay(idleMs);
      const start = performance.now();
      const result = await read();
      times.push(performance.now() - start);
      check(result);
    }
    const after = await c.metrics();
    console.log([name, ...quantiles(times).slice(0, 2),
      Math.round((after.up - before.up) / samples), Math.round((after.down - before.down) / samples)].join(','));
  }
  for (const [name, request] of [['history-identity', plain], ['history-default', fetch]]) {
    await measure(name, () => fresh(request).activity(), data => assert.deepEqual(data, expected));
  }
  const checkToday = data => assert.deepEqual(data, expected.summary);
  await measure('today-only-cold', () => fresh().todayOnly(), checkToday);
  await measure('weekly-cold', () => fresh().week(), data => assert.equal(data.days.length, 7));
  await measure('agent-activity', reader.tools, data => assert.equal(data.tools.length, 7));
  await measure('quota-live', reader.quotas, data => assert.deepEqual(data.quotas, plans.quotas));
  await measure('quota-reuse', () => reader.quotas(true), data => assert.deepEqual(data.quotas, plans.quotas));
  await measure('today', reader.today, checkToday);
  // Exercise reuse after the event loop goes idle, outside the timed read.
  await measure('today-after-idle', reader.today, checkToday, 25);
  const panel = reuse => Promise.all([reader.activity(reuse), reader.quotas(reuse)]);
  for (const reuse of [false, true]) {
    await measure(reuse ? 'reopen' : 'refresh', () => panel(reuse), ([activity, quota]) => {
      assert.deepEqual(activity.summary, expected.summary);
      assert.deepEqual(activity.days, expected.days);
      assert.deepEqual(quota.quotas, plans.quotas);
    });
  }
  assert.deepEqual((await json(c.baseURL, '/usage', c.key)).days, history);
} finally {
  await c.close();
  link?.close();
}
