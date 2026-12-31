import assert from 'node:assert/strict';
import { createHash, randomBytes, X509Certificate } from 'node:crypto';
import { once } from 'node:events';
import { chmod, readdir, readFile, rename } from 'node:fs/promises';
import { get as httpsGet } from 'node:https';
import { connect, createServer } from 'node:net';
import { test } from 'node:test';
import { gzipSync, zstdCompressSync } from 'node:zlib';
import { getJSON } from '../connector/dist/gateway.js';
import { catalog } from '../connector/dist/compat/catalog.js';
import { openCode } from '../connector/dist/compat/opencode.js';
import { openTransport } from '../connector/dist/transport.js';
import { readUsage, toolReport, usageReader } from '../connector/dist/usage.js';
import { cluster, eventually, get, json, total } from './cluster.mjs';

const chat = '/chat/completions';
const body = (extra = {}) => JSON.stringify({ model: 'fixture-deepseek', stream: true, messages: [], ...extra });
const post = (c, data, path = chat, signal = AbortSignal.timeout(8000)) => fetch(c.baseURL + path, {
  method: 'POST', body: data, signal, redirect: 'error', headers: {
    authorization: `Bearer ${c.key}`, 'content-type': 'application/json',
    ...(Buffer.isBuffer(data) ? { 'content-encoding': 'gzip' } : {}),
  },
});
const stats = async c => (await fetch(c.upstream + '/stats')).json();
const usage = c => json(c.baseURL, '/usage', c.key);

test('sequential requests reuse the authenticated TLS stream', async t => {
  const c = await cluster({ production: true });
  t.after(c.close);
  for (let i = 0; i < 4; i++) {
    assert.equal((await json(c.baseURL, '/models', c.key)).data.length, 1);
    await c.metrics();
  }
  const { active, closed } = await c.metrics();
  assert.deepEqual({ active, closed }, { active: 1, closed: 0 });
});

test('production Host and Relay serve the compiled connector over verified end-to-end TLS', async t => {
  const c = await cluster({ production: true });
  t.after(c.close);
  const list = await json(c.baseURL, '/models', c.key);
  assert.deepEqual(list.data, [{ id: 'smoke', path: chat, vendor: 'deepseek' }]);
  assert.deepEqual(await json(c.local, '/health', c.key), { ok: true });
  assert.equal((await get(c.local, '/health', 'invalid')).status, 401);
  assert.equal((await get(c.local, '/v1/tools', 'invalid')).status, 401);
  assert.deepEqual(await json(c.local, '/v1/tools', c.key), await json(c.baseURL, '/tools', c.key));
  for (const override of [{ gatewayServerName: 'other.test' }, { gatewayCA: c.relayCA }]) {
    const invalid = await openTransport({ ...c.options, ...override }, c.key);
    try {
      assert.equal((await get(invalid.baseURL, '/models', c.key)).status, 502);
    } finally { await invalid.close(); }
  }
  const revoked = 'revoked'.repeat(6);
  const invalid = await openTransport(c.options, revoked);
  try {
    assert.equal((await get(invalid.baseURL, '/models', revoked)).status, 401);
  } finally { await invalid.close(); }
});

test('Host-issued domain and key pair without a client file; live revocation preserves the other device and usage', async t => {
  const c = await cluster({ paired: true });
  t.after(c.close);
  const keys = (...args) => c.manage('keys', ...args);
  const [id, , label] = keys('list').split('\t');
  assert.equal(label, 'Laptop');
  assert.ok(/^[a-f0-9]{16}$/.test(id) && !keys('list').includes('sk-turngate-'));
  assert.deepEqual(Object.keys(c.options), ['gatewayURL']);
  // A valid pairing must not mask an invalid destination or enable plaintext.
  for (const gatewayURL of ['', 'local', undefined, 'http://relay.test', 'relay.test:0', 'relay.test:70000',
    'relay.test/path', 'https://user@relay.test/v1', '127.0.0.1', 'relay.test?query']) {
    await assert.rejects(openTransport({ gatewayURL }, c.key), error => !error.message.includes(c.key.split('.')[0]));
  }
  assert.equal((await json(c.baseURL, '/models', c.key)).data.length, 3);
  const key = keys('issue', 'Second device');
  const second = await openTransport({ gatewayURL: `https://${c.options.gatewayURL}/v1` }, key);
  t.after(second.close);
  const other = { baseURL: second.baseURL, key };
  const wrongCA = new X509Certificate(await readFile(c.relayCA)).raw.toString('base64url');
  const bad = `${key.split('.')[0]}.${wrongCA}`;
  const rejected = await openTransport(c.options, bad);
  t.after(rejected.close);
  assert.equal((await get(rejected.baseURL, '/models', bad)).status, 502);
  assert.match(await (await post(c, body())).text(), /data: \[DONE\]/);
  keys('revoke', id);
  assert.equal((await post(c, body())).status, 401);
  assert.equal((await get(c.baseURL, '/usage', c.key)).status, 401);
  assert.match(await (await post(other, body())).text(), /data: \[DONE\]/);
  assert.equal((await stats(c)).requests, 2);
  assert.equal(total((await usage(other)).days, 'deepseek').Measured, 2);
  const report = c.manage('usage');
  assert.match(report, /All time\s+deepseek\s+2\s+0\s+0\s+2\s+24690\s+558\s+18000/);
  assert.ok(!report.includes('sk-turngate-') && !report.includes('Laptop'));
  assert.equal((await get(c.local, '/health', keys('issue-local', 'Home'))).status, 200);
});

test('revoking one paired device blocks its next POST and preserves the shared ledger for the other', async t => {
  const c = await cluster();
  t.after(c.close);
  const key = randomBytes(32).toString('hex');
  await c.restartHost([c.key, key]);
  const adapter = await openTransport(c.options, key);
  t.after(adapter.close);
  const other = { baseURL: adapter.baseURL, key };
  for (const device of [c, other]) assert.match(await (await post(device, body())).text(), /data: \[DONE\]/);
  const saved = await usage(other);
  assert.equal(total(saved.days, 'deepseek').Calls, 2);
  await c.restartHost([key]);
  assert.equal((await post(c, body())).status, 401);
  assert.equal((await get(c.baseURL, '/usage', c.key)).status, 401);
  assert.deepEqual((await usage(other)).days, saved.days);
  assert.match(await (await post(other, body())).text(), /data: \[DONE\]/);
  assert.equal((await stats(c)).requests, 1);
  assert.equal(total((await usage(other)).days, 'deepseek').Measured, 3);
});

test('only TLS records traverse the Relay data socket, including with gzip disabled', async t => {
  const c = await cluster();
  t.after(c.close);
  const seen = [];
  const tap = createServer(device => {
    const relay = connect(Number(c.options.relayAddress.split(':')[1]), '127.0.0.1');
    for (const [src, dst] of [[device, relay], [relay, device]]) {
      src.on('data', chunk => seen.push(chunk));
      src.on('error', () => dst.destroy());
      src.pipe(dst);
    }
  });
  tap.listen(0, '127.0.0.1');
  await once(tap, 'listening');
  const client = await openTransport({ ...c.options, relayAddress: `127.0.0.1:${tap.address().port}`, gzip: false }, c.key);
  t.after(async () => { await client.close(); await new Promise(resolve => tap.close(resolve)); });
  const marker = 'private-fixture-body'.repeat(100);
  const res = await post({ ...client, key: c.key }, body({ messages: [{ role: 'user', content: marker }] }));
  assert.match(await res.text(), /data: \[DONE\]/);
  const onWire = Buffer.concat(seen);
  assert.equal(onWire[0], 0x16); // TLS handshake record
  assert.ok(onWire.length > marker.length);
  for (const plain of [marker, c.key, 'Authorization:', 'fixture-vendor-only', 'data: [DONE]', 'chat.completion.chunk']) {
    assert.equal(onWire.includes(plain), false);
  }
});

test('managed inventory expands a saved Luna profile and routes every advertised protocol', async t => {
  const c = await cluster({ managed: true });
  t.after(c.close);
  const configured = await json(c.local, '/v1/models?configured=1', c.key);
  assert.deepEqual(configured.data.filter(m => m.vendor === 'gpt').map(m => m.id), ['gpt-5.6-luna']);
  const list = await json(c.baseURL, '/models', c.key);
  assert.equal(list.stale, undefined);
  assert.equal(list.data.find(m => m.id === 'gpt-6.2-astra').inputLimit, 272000);
  assert.equal(list.data.find(m => m.id === 'gpt-6.1-sol').inputLimit, 500000);
  const provider = openCode(catalog(list.data), c.baseURL);
  assert.deepEqual(provider.models.map(m => m.id), [
    'gpt-5.6-luna', 'gpt-6-astra', 'gpt-6-luna', 'gpt-6-sol', 'gpt-6.1-sol', 'gpt-6.1-terra',
    'gpt-6.2-astra', 'gpt-6.2-sol', 'gpt-6.3-astra', 'glm-5.3', 'glm-5.3-flash', 'glm-5.4', 'deepseek-flash', 'deepseek-v4-pro',
  ]);
  for (const model of provider.models) {
    const responses = model.package.endsWith('/responses');
    const speed = model.id === 'gpt-6.2-astra' ? { service_tier: 'ultrafast' } : {};
    const res = await post(c, body({ model: model.id, ...speed }), responses ? '/responses' : chat);
    assert.equal(res.status, 200);
    assert.equal(res.headers.get('turngate-model'), null);
    assert.equal(res.headers.get('turngate-service-tier'), null);
    assert.match(await res.text(), responses ? /response.completed/ : /data: \[DONE\]/);
  }
  assert.equal((await post(c, body({ model: 'gpt-internal' }), '/responses')).status, 404);
  assert.equal((await post(c, body({ model: 'gpt-6.2-astra-fast' }), '/responses')).status, 404);
  assert.equal((await stats(c)).requests, 14);
});

test('a managed provider reload preserves a live tool stream, discovered routes, pairing and accounting', async t => {
  const c = await cluster({ managed: 'reload', paired: true, upgrade: true });
  t.after(c.close);
  const localKey = c.manage('keys', 'issue-local', 'Receipt');
  const receipt = () => json(c.local, '/v1/models?configured=1', localKey);
  const before = await receipt();
  assert.ok(before.pid > 0);
  const initial = await json(c.baseURL, '/models', c.key);
  assert.deepEqual(initial.data.map(m => m.id), ['deepseek-flash', 'deepseek-v4-pro']);
  assert.equal(initial.pid, undefined);
  assert.equal(initial.revision, undefined);
  assert.equal(initial.reloads, undefined);
  const request = body({ model: 'deepseek-v4-pro', _fixture: 'tool', tools: [{ name: 'read' }] });
  const stream = await post(c, request);
  assert.equal(stream.status, 200);
  const reader = stream.body.pipeThrough(new TextDecoderStream()).getReader();
  assert.match((await reader.read()).value, /tool_calls/);
  const pending = await c.upgrade();
  await pending('draining');
  assert.equal((await fetch(c.upstream + '/stage-providers', { method: 'POST' })).status, 204);
  assert.equal((await post(c, body({ model: 'glm-5.4' }))).status, 404);
  c.reloadAccounts();
  await pending('rejected');
  const afterReload = await eventually(async () => {
    const next = await receipt();
    return next.revision === 'b'.repeat(32) && next.reloads > before.reloads && next;
  }, 'reload receipt');
  assert.equal(afterReload.pid, before.pid);
  for (const model of ['glm-5.4', 'deepseek-v4-pro']) {
    const res = await post(c, body({ model }));
    assert.equal(res.status, 200);
    assert.match(await res.text(), /data: \[DONE\]/);
  }
  const after = await json(c.baseURL, '/models', c.key);
  assert.equal(after.data.length, 14);
  assert.equal(after.revision, undefined);
  assert.equal((await json(c.baseURL, '/quota', c.key)).gpt.status, 'ok');
  assert.equal((await fetch(c.upstream + '/release-tool', { method: 'POST' })).status, 204);
  let rest = '';
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    rest += value;
  }
  assert.match(rest, /data: \[DONE\]/);
  const { days } = await usage(c);
  assert.equal(total(days, 'deepseek').Measured, 2);
  assert.equal(total(days, 'deepseek').Interrupted, 0);
  assert.equal(total(days, 'glm').Measured, 1);
  assert.equal((await stats(c)).requests, 3);
});

const adopting = c => eventually(async () => (await stats(c)).activating, 'candidate at final handoff');
async function activate(c) {
  const res = await fetch(c.upstream + '/activate', { method: 'POST', signal: AbortSignal.timeout(3000) });
  assert.equal(res.status, 204);
}

async function upgradeReceipt(c, key = c.key) {
  const res = await get(c.local, '/v1/models?configured=1', key);
  await res.arrayBuffer();
  return res.headers.get('turngate-upgrade');
}

test('Host upgrade drains a live tool call, preserves the tunnel and transfers the final ledger once', async t => {
  const c = await cluster({ managed: 'upgrade', upgrade: true });
  t.after(c.close);
  const receipt = () => json(c.local, '/v1/models?configured=1', c.key);
  const before = await receipt();
  assert.equal(await upgradeReceipt(c), 'worker-v1 0 initial');
  const gpt = body({ model: 'gpt-6.3-astra', stream: true });
  // A cached picker can submit the first POST before any catalog GET.
  const tool = body({ model: 'deepseek-v4-pro', _fixture: 'tool', tools: [{ name: 'read' }] });
  const old = await post(c, tool);
  assert.equal(old.status, 200);
  const reader = old.body.pipeThrough(new TextDecoderStream()).getReader();
  const first = await reader.read();
  assert.match(first.value, /tool_calls/);
  const wait = await c.upgrade();
  await wait('draining');
  // A long stream must not block another device or require an idle traffic timer.
  assert.equal((await json(c.baseURL, '/quota', c.key)).gpt.status, 'ok');
  assert.match(await (await post(c, gpt, '/responses')).text(), /response.completed/);
  assert.equal(total((await usage(c)).days, 'deepseek').Calls, 0);
  assert.equal((await fetch(c.upstream + '/release-tool', { method: 'POST' })).status, 204);
  let text = first.value;
  for (;;) {
    const { done, value } = await reader.read();
    if (done) break;
    text += value;
  }
  assert.match(text, /turngate-fixture\.txt[\s\S]*data: \[DONE\]\n\n$/);
  await adopting(c);
  const tunnels = await c.metrics();
  const during = post(c, gpt, '/responses');
  await eventually(async () => (await c.metrics()).up > tunnels.up, 'new POST sent on existing TLS connection');
  assert.equal((await stats(c)).requests, 2);
  await activate(c);
  await wait('applied');
  assert.match(await (await during).text(), /response.completed/);
  const active = await stats(c);
  assert.ok(active.vendorPID > 0 && active.vendorPID !== before.pid);
  assert.equal(active.vendorPID, c.workerPID);
  assert.equal(active.requests, 3);
  assert.equal(active.catalogs, 1, 'warm dynamic catalog was lost');
  const after = await receipt();
  assert.deepEqual(after, before);
  const digest = createHash('sha256').update(await readFile(c.installed + '.next')).digest('hex');
  assert.equal(await upgradeReceipt(c), `worker-v1 1 ${digest}`);
  assert.equal(await upgradeReceipt(c, 'invalid'), null);
  const reused = await c.metrics();
  assert.deepEqual([reused.active, reused.closed], [tunnels.active, 0]);
  // Bypass the adapter's header filtering. A remote device cannot claim
  // local ingress on the worker hop or read the process receipt.
  const ca = await readFile(c.options.gatewayCA);
  const remote = await new Promise((resolve, reject) => {
    httpsGet(`https://${c.options.relayAddress}/v1/models?configured=1`, {
      agent: false, ca, servername: c.options.gatewayServerName, signal: AbortSignal.timeout(5000),
      headers: { authorization: `Bearer ${c.key}`, host: 'local', 'x-forwarded-host': 'local' },
    }, resolve).on('error', reject);
  });
  assert.equal(remote.statusCode, 200);
  assert.equal(remote.headers['turngate-upgrade'], undefined);
  let remoteBody = '';
  for await (const chunk of remote) remoteBody += chunk;
  assert.deepEqual(Object.keys(JSON.parse(remoteBody)), ['data']);
  assert.equal((await get(c.local, '/health', 'invalid')).status, 401);
  const held = body({ model: 'deepseek-flash', _fixture: 'hold' });
  const ctrl = new AbortController();
  const stream = await post(c, held, chat, AbortSignal.any([ctrl.signal, AbortSignal.timeout(8000)]));
  const pending = stream.body.getReader();
  assert.ok((await pending.read()).value.length);
  const again = await c.upgrade();
  await again('draining');
  ctrl.abort();
  await assert.rejects(pending.read());
  await adopting(c);
  await activate(c);
  await again('applied');
  assert.equal(await upgradeReceipt(c), `worker-v1 2 ${digest}`);
  await eventually(async () => (await stats(c)).cancellations === 1, 'original vendor canceled exactly once');
  assert.match(await (await post(c, gpt, '/responses')).text(), /response.completed/);
  const last = await stats(c);
  assert.ok(last.vendorPID > 0 && last.vendorPID !== active.vendorPID && last.vendorPID !== before.pid);
  assert.equal(last.requests, 5);
  c.reloadAccounts();
  await eventually(async () => {
    const r = await receipt();
    return r.pid === before.pid && r.reloads > before.reloads;
  }, 'account reload on new worker');
  const { days, unsaved } = await usage(c);
  assert.equal(unsaved, false);
  assert.deepEqual(total(days, 'gpt'), {
    Calls: 3, Measured: 3, Failures: 0, Interrupted: 0, Input: 300, Output: 6, Cached: 30, Bytes: 3 * gpt.length,
  });
  assert.deepEqual(total(days, 'deepseek'), {
    Calls: 2, Measured: 1, Failures: 1, Interrupted: 1, Input: 19, Output: 4, Cached: 12, Bytes: tool.length + held.length,
  });
  assert.deepEqual(JSON.parse(await readFile(c.ledger, 'utf8')), days);
  assert.match(c.report('--provider', 'codex', '--model', 'gpt-6.3-astra').replace(/\s+/g, ' '), /promax\) gpt-6.3-astra standard 3 0 0 3 300 6 30 306/);
});

test('a live worker retains unsaved counts and resumes when the successor cannot reopen the ledger', async t => {
  const c = await cluster({ managed: 'upgrade', upgrade: true });
  t.after(c.close);
  const send = async () => {
    const res = await post(c, body({ model: 'deepseek-v4-pro' }));
    assert.match(await res.text(), /data: \[DONE\]\n\n$/);
    return (await stats(c)).vendorPID;
  };
  const initial = await send();
  const first = await c.upgrade();
  await adopting(c);
  await activate(c);
  await first('applied');
  // An unsafe details directory lets totals commit but keeps the minute
  // breakdown dirty in the live worker. Discarding it would lose usage.
  await chmod(c.ledger + '.d', 0o755);
  const active = await send();
  assert.ok(active > 0 && active !== initial);
  assert.equal((await usage(c)).unsaved, true);
  const dirty = await c.upgrade();
  await dirty('draining');
  await dirty('rejected');
  assert.equal((await usage(c)).unsaved, true);
  await chmod(c.ledger + '.d', 0o700);
  assert.equal(await send(), active);
  assert.equal((await usage(c)).unsaved, false);

  const missing = await c.upgrade();
  await adopting(c);
  // Remove the synthetic totals only between preflight and the final read.
  // The running generation still owns its in-memory ledger.
  await rename(c.ledger, c.ledger + '.held');
  try {
    await activate(c);
    await missing('rejected');
  } finally {
    await rename(c.ledger + '.held', c.ledger);
  }
  assert.equal(await send(), active);
  const { days, unsaved } = await usage(c);
  assert.equal(unsaved, false);
  assert.equal(total(days, 'deepseek').Measured, 4);
  assert.deepEqual(JSON.parse(await readFile(c.ledger, 'utf8')), days);
  assert.match(c.report('--model', 'deepseek-v4-pro').replace(/\s+/g, ' '), /standard 4 0 0 4 49380 1116 36000/);
  assert.equal((await stats(c)).requests, 4);
  assert.equal((await c.metrics()).closed, 0);
});

test('a stalled adoption releases queued reads and POSTs to the original worker before client timeout', async t => {
  const c = await cluster({ managed: 'upgrade', upgrade: true });
  t.after(c.close);
  const first = await c.upgrade();
  await adopting(c);
  await activate(c);
  await first('applied');
  const serving = c.workerPID;
  const before = await json(c.baseURL, '/models', c.key);
  const stalled = await c.upgrade();
  await adopting(c);
  // Leave the second candidate blocked in its final read. Use the real
  // Connector deadline and require the previous worker to resume dispatch.
  const [models, answer] = await Promise.all([
    getJSON('/models', c.key, t.signal, fetch, c.baseURL),
    post(c, body({ model: 'deepseek-v4-pro' })),
  ]);
  assert.deepEqual(models.data, before);
  assert.match(await answer.text(), /data: \[DONE\]\n\n$/);
  await stalled('rejected');
  const { requests, vendorPID } = await stats(c);
  assert.equal(vendorPID, serving);
  assert.equal(requests, 1);
  assert.equal(total((await usage(c)).days, 'deepseek').Measured, 1);
  assert.equal((await c.metrics()).closed, 0);
});

test('canceling a queued POST or revoking its device during handoff prevents dispatch and billing', async t => {
  const c = await cluster({ managed: 'upgrade', upgrade: true, paired: true });
  t.after(c.close);
  const secondKey = c.manage('keys', 'issue', 'Second');
  const adapter = await openTransport(c.options, secondKey);
  t.after(adapter.close);
  await json(c.baseURL, '/models', c.key);
  await json(adapter.baseURL, '/models', secondKey);
  const wait = await c.upgrade();
  await adopting(c);
  const ctrl = new AbortController();
  const request = body({ model: 'deepseek-v4-pro' });
  const before = await c.metrics();
  const canceled = assert.rejects(post(c, request, chat, ctrl.signal), { name: 'AbortError' });
  await eventually(async () => (await c.metrics()).up > before.up, 'queued request sent');
  ctrl.abort();
  await canceled;
  await eventually(async () => (await c.metrics()).closed > before.closed, 'canceled tunnel closed');
  const sent = (await c.metrics()).up;
  const revoked = post({ baseURL: adapter.baseURL, key: secondKey }, request);
  await eventually(async () => (await c.metrics()).up > sent, 'second device POST sent');
  const id = c.manage('keys', 'list').split('\n').find(s => s.endsWith('\tSecond')).split('\t')[0];
  c.manage('keys', 'revoke', id);
  await activate(c);
  await wait('applied');
  assert.equal((await revoked).status, 401);
  assert.match(await (await post(c, request)).text(), /data: \[DONE\]\n\n$/);
  assert.equal((await stats(c)).requests, 1);
  assert.equal(total((await usage(c)).days, 'deepseek').Calls, 1);
});

test('production Host rejects a failed candidate and upgrades on the original TLS connection', async t => {
  const c = await cluster({ production: true, upgrade: true });
  t.after(c.close);
  const models = () => json(c.baseURL, '/models', c.key);
  const initial = await models();
  const failed = await c.upgrade({ invalid: true });
  await failed('rejected');
  assert.equal(await upgradeReceipt(c), 'worker-v1 1 rejected');
  assert.deepEqual(await models(), initial);
  const ready = await c.upgrade();
  await ready('applied');
  assert.deepEqual(await models(), initial);
  assert.deepEqual(await json(c.local, '/health', c.key), { ok: true });
  const { active, closed } = await c.metrics();
  assert.deepEqual({ active, closed }, { active: 1, closed: 0 });
});

test('an exited worker never falls back to the retired ledger or replays an in-flight POST', async t => {
  const c = await cluster({ managed: true, upgrade: true });
  t.after(c.close);
  const request = body({ model: 'deepseek-v4-pro' });
  await (await c.upgrade())('applied');
  assert.match(await (await post(c, request)).text(), /data: \[DONE\]\n\n$/);
  // HTTP completion no longer acknowledges the asynchronous ledger write.
  // Establish the durable baseline that must survive killing this worker.
  const baseline = await usage(c);
  assert.equal(baseline.unsaved, false);
  assert.equal(total(baseline.days, 'deepseek').Measured, 1);
  assert.deepEqual(JSON.parse(await readFile(c.ledger, 'utf8')), baseline.days);
  const held = await post(c, body({ model: 'deepseek-v4-pro', _fixture: 'hold' }));
  const reader = held.body.getReader();
  assert.ok((await reader.read()).value.length > 0);
  const interrupted = assert.rejects(reader.read());
  const s = await stats(c);
  assert.equal(s.requests, 2);
  assert.ok(c.workerPID > 0 && c.workerPID === s.vendorPID);
  process.kill(c.workerPID, 'SIGKILL');
  await interrupted;
  await eventually(() => c.stopped, 'supervisor exited with the worker');
  await c.restartHost();
  assert.equal((await stats(c)).requests, 0);
  assert.equal(total((await usage(c)).days, 'deepseek').Measured, 1);
  assert.match(await (await post(c, request)).text(), /data: \[DONE\]\n\n$/);
  assert.equal(total((await usage(c)).days, 'deepseek').Measured, 2);
});

test('plugin discovery, native streams, partial quota and shared persisted accounting', async t => {
  const c = await cluster();
  t.after(c.close);
  const signal = AbortSignal.timeout(15000);
  const models = await getJSON('/models', c.key, signal, fetch, c.baseURL);
  const published = catalog(models.data.data, c.key);
  const provider = openCode(published, c.baseURL);
  assert.equal(provider.info.id, 'turngate');
  assert.deepEqual(provider.models.map(m => m.modelID), ['fixture-gpt', 'fixture-glm', 'fixture-deepseek']);
  assert.equal(provider.info.settings.baseURL, c.baseURL);
  const gpt = body({ model: 'fixture-gpt', input: 'test' });
  const glm = body({ model: 'fixture-glm' });
  const data = body({ messages: [{ role: 'user', content: 'data'.repeat(10000) }] });
  const [a, b, d, local] = await Promise.all([
    post(c, gpt, '/responses'), post(c, glm), post(c, data), post({ key: c.key, baseURL: c.local + '/v1' }, gzipSync(data)),
  ]);
  assert.match(await a.text(), /response.output_text.delta[\s\S]*response.completed/);
  assert.match(await b.text(), /data: \[DONE\]/);
  const stream = await d.text();
  assert.match(stream, /data: \[DONE\]\n\n$/);
  assert.equal(stream, await local.text());
  assert.equal((await stats(c)).requests, 4);
  const { deepseek, gpt: codex, glm: zhipu } = await readUsage(c.key, signal, fetch, c.baseURL);
  assert.equal(deepseek.usage.windows.today.value.count, 2);
  assert.match(deepseek.usage.windows.tokens.valueLabel, /24690.*558.*18000/);
  assert.equal(deepseek.usage.windows.quota_CNY.valueLabel, '10.00 CNY');
  assert.equal(codex.usage.windows.quota_5h.usedPercent, 12);
  assert.match(zhipu.planLabel, /Quota unavailable/);
  assert.equal(zhipu.usage.windows.today.value.count, 1);
  const reads = [];
  const reader = usageReader(c.key, signal, (url, options) => {
    reads.push(url.slice(c.baseURL.length));
    return fetch(url, options);
  }, c.baseURL);
  const week = await reader.week();
  assert.equal(week.days.length, 7);
  assert.equal(week.days.at(-1).vendors.deepseek.tokens, 24690 + 558);
  assert.ok(week.days.at(-1).vendors.deepseek.metrics[2] >= 1);
  const modelsByCache = await reader.weeklyModelCache();
  assert.deepEqual(modelsByCache.rows.find(row => row.vendor === 'deepseek'), {
    date: week.days.at(-1).date, vendor: 'deepseek', model: 'fixture-deepseek',
    inputTokens: 24690, cachedTokens: 18000, cacheHitPercent: 100 * 18000 / 24690,
  });
  assert.deepEqual(modelsByCache.coverageGaps, []);
  assert.deepEqual(await reader.week(), week);
  assert.deepEqual(await reader.activity(), await reader.activity());
  const [daily, projected] = await Promise.all([reader.today(), reader.vendors()]);
  assert.equal(daily.today.Calls, 4);
  assert.deepEqual(projected.deepseek, deepseek);
  assert.deepEqual(reads, ['/week', '/week/today', '/week/today', '/usage', '/usage/today', '/usage/today', '/quota']);
  assert.equal((await get(c.baseURL, '/week', 'invalid')).status, 401);
  const chart = await reader.chart();
  assert.equal(chart.separate, true);
  const date = chart.days.at(-1).date;
  assert.deepEqual(chart.days.at(-1).vendors.deepseek, { tokens: 24690 + 558, metrics: [] });
  const [day, modelDay] = await Promise.all([
    reader.dayVendor(date, 'deepseek', 6), reader.dayModels(date, 'deepseek'),
  ]);
  assert.equal(day.tokens, 24690 + 558);
  assert.ok(day.medianQPM >= 1);
  assert.equal(day.buckets.length, 24);
  assert.ok(day.buckets.some(bucket => bucket.metrics.every(metric => metric === null)));
  assert.equal(modelDay.items.length, 1);
  assert.equal(modelDay.items[0].id, 'fixture-deepseek');
  assert.equal(modelDay.items[0].tokens, day.tokens);
  const localDay = await usageReader(c.key, signal, fetch, `${c.local}/v1`).dayModels(date, 'deepseek');
  assert.deepEqual(localDay, modelDay);
  assert.deepEqual(reads.slice(-3), ['/week/chart', `/week/vendor?date=${date}&vendor=deepseek&hours=6`,
    `/week/models?date=${date}&vendor=deepseek`]);
  assert.equal((await get(`${c.local}/v1`, `/week/vendor?date=${date}&vendor=deepseek&hours=12`, c.key)).status, 400);
  assert.equal((await get(c.baseURL, `/week/models?date=${date}&vendor=deepseek`, 'invalid')).status, 401);
  const { days, unsaved } = await usage(c);
  assert.equal(unsaved, false);
  assert.deepEqual(total(days, 'gpt'), {
    Calls: 1, Measured: 1, Failures: 0, Interrupted: 0, Input: 100, Output: 2, Cached: 10, Bytes: Buffer.byteLength(gpt),
  });
  assert.deepEqual(total(days, 'deepseek'), {
    Calls: 2, Measured: 2, Failures: 0, Interrupted: 0, Input: 24690, Output: 558, Cached: 18000, Bytes: data.length * 2,
  });
  assert.deepEqual(JSON.parse(await readFile(c.ledger, 'utf8')), days);
  await c.restartHost();
  assert.deepEqual((await usage(c)).days, days);
});

test('remote history opts in to gzip across worker upgrades; deltas and failed auth stay uncompressed', async t => {
  const counts = { Calls: 1, Failures: 0, Interrupted: 0, Measured: 1, Input: 10, Output: 2, Cached: 0, Bytes: 50 };
  const history = Object.fromEntries(Array.from({ length: 50 }, (_, i) =>
    [new Date(Date.UTC(2025, 0, i + 1)).toISOString().slice(0, 10), { deepseek: counts }]));
  const c = await cluster({ history, upgrade: true });
  t.after(c.close);
  async function check() {
    const response = await get(c.baseURL, '/usage', c.key);
    assert.equal(response.headers.get('content-encoding'), 'gzip');
    assert.equal(response.headers.get('turngate-usage-delta'), 'today');
    const data = await response.json();
    assert.deepEqual(data.days, history);
    const plain = await fetch(c.baseURL + '/usage', {
      headers: { authorization: `Bearer ${c.key}`, 'accept-encoding': 'identity, gzip;q=0' },
    });
    assert.equal(plain.headers.get('content-encoding'), null);
    assert.deepEqual(await plain.json(), data);
    const local = await fetch(c.local + '/v1/usage', {
      headers: { authorization: `Bearer ${c.key}`, 'accept-encoding': 'gzip' },
    });
    assert.equal(local.headers.get('content-encoding'), null);
    assert.deepEqual(await local.json(), data);
    const today = await get(c.baseURL, '/usage/today', c.key);
    assert.equal(today.headers.get('content-encoding'), null);
    assert.deepEqual((await today.json()).days, { [data.today]: {} });
  }
  await check();
  const upgrade = await c.upgrade();
  await upgrade('applied');
  await check();
  const denied = await get(c.baseURL, '/usage', 'invalid');
  assert.equal(denied.status, 401);
  assert.equal(denied.headers.get('content-encoding'), null);
  assert.equal(denied.headers.get('turngate-usage-delta'), null);
});

test('an existing Connector keeps its history when Host adds Codex model and tier accounting', async t => {
  const previous = new Date();
  previous.setDate(previous.getDate() - 2);
  const date = [previous.getFullYear(), previous.getMonth() + 1, previous.getDate()].map(n => String(n).padStart(2, '0')).join('-');
  const history = { [date]: {
    gpt: { Calls: 2, Failures: 2, Measured: 0, Input: 0, Output: 0, Cached: 0, Bytes: 800 },
    deepseek: { Calls: 1, Failures: 0, Measured: 1, Input: 20, Output: 3, Cached: 10, Bytes: 50 },
  } };
  const c = await cluster({ history, managed: true, paired: true });
  t.after(c.close);
  const plugin = usageReader(c.key, undefined, fetch, c.baseURL);
  const day = async () => (await plugin.activity()).days.find(d => d.date === date);
  const old = await day();
  assert.deepEqual(old, { date, known: true, value: 3, tokens: 23, measured: 1 });
  await json(c.baseURL, '/models', c.key);
  const quota = await json(c.baseURL, '/quota', c.key);
  const resetAt = quota.gpt.windows[0].resetAt;
  assert.ok(resetAt > Date.now());
  assert.deepEqual(quota.gpt, { status: 'ok', windows: [{ name: 'weekly', usedPercent: 37.5, resetAt }] });
  for (const speed of [{}, { service_tier: 'priority' }]) {
    const res = await post(c, body({ model: 'gpt-6.1-terra', ...speed }), '/responses');
    assert.match(await res.text(), /response.completed/);
  }
  const current = await plugin.today();
  assert.deepEqual(current, { today: { Calls: 2, Measured: 2, Failures: 0, Interrupted: 0, Input: 200, Output: 4, Cached: 20 }, unsaved: false });
  assert.equal((await stats(c)).requests, 2);
  await c.restartHost();
  assert.deepEqual(await day(), old);
  assert.deepEqual((await plugin.activity()).summary, current);
  assert.deepEqual(await plugin.today(), current);
  const snapshot = await usage(c);
  assert.deepEqual(Object.keys(snapshot).sort(), ['days', 'today', 'unsaved']);
  assert.deepEqual(total(snapshot.days, 'gpt'), {
    Calls: 4, Measured: 2, Failures: 2, Interrupted: 0, Input: 200, Output: 4, Cached: 20,
    Bytes: 800 + snapshot.days[snapshot.today].gpt.Bytes,
  });
  const details = c.report('--plan', 'prolite');
  for (const tier of ['standard', 'fast']) {
    assert.ok(details.replace(/\s+/g, ' ').includes(`All time gpt codex Pro 100 (prolite) gpt-6.1-terra ${tier} 1 0 0 1 100 2 10 102`));
  }
  assert.match(details, /weekly: 37\.5% used/);
  assert.match(c.report('--quota-week', '--plan', 'prolite'), /Completed minutes: \[.*\)\n[\s\S]*Codex week\s+Total/);
  assert.match(details, /Unattributed calls on these dates excluded: 2\b/);
  assert.match(c.report('--by', 'model', '--plan', 'prolite'), /All time\s+gpt\s+codex\s+Pro 100 \(prolite\)\s+gpt-6\.1-terra\s+-\s+2\s+0\s+0\s+2\s+200\s+4\s+20\s+204/);
  assert.match(c.report('--by', 'provider'), /All time\s+gpt\s+unattributed\s+-\s+-\s+-\s+2\s+2\s+0\s+0\s+-/);
  assert.match(c.manage('usage'), /All time\s+gpt\s+4\s+2\s+0\s+2\s+200\s+4\s+20/);
});

test('zstd negotiation reaches Host over the Relay and invalid frames never reach the vendor or ledger', async t => {
  const c = await cluster();
  t.after(c.close);
  await json(c.baseURL, '/models', c.key);
  const data = body({ messages: [{ role: 'user', content: 'synthetic code '.repeat(20000) }] });
  const encoded = zstdCompressSync(data);
  const send = frame => fetch(c.baseURL + chat, {
    method: 'POST', body: frame, signal: AbortSignal.timeout(8000),
    headers: { authorization: `Bearer ${c.key}`, 'content-encoding': 'zstd' },
  });
  const before = await c.metrics();
  const [auto, supplied] = await Promise.all([post(c, data), send(encoded)]);
  assert.equal(auto.status, 200);
  assert.equal(supplied.status, 200);
  const text = await auto.text();
  assert.match(text, /data: \[DONE\]\n\n$/);
  assert.equal(text, await supplied.text());
  assert.ok((await c.metrics()).up - before.up < data.length, 'expected both inputs to be compressed');
  // The largest window produced by the bundled encoder must fit Host's decoder.
  const limit = 32 << 20;
  const largest = await post(c, data.padEnd(limit));
  assert.equal(largest.status, 200);
  assert.equal(await largest.text(), text);
  const corrupt = await send(encoded.subarray(0, -1));
  assert.equal(corrupt.status, 400);
  assert.equal(corrupt.headers.get('x-should-retry'), 'false');
  const { requests, zstdPosts } = await stats(c);
  assert.equal(zstdPosts, 4);
  assert.equal(requests, 3);
  assert.deepEqual(total((await usage(c)).days, 'deepseek'), {
    Calls: 3, Measured: 3, Failures: 0, Interrupted: 0, Input: 37035, Output: 837, Cached: 27000, Bytes: data.length * 2 + limit,
  });
});

test('Host keeps Skill names across worker upgrades without storing argument text', async t => {
  const c = await cluster({ upgrade: true });
  t.after(c.close);
  const submit = async gpt => {
    const res = await post(c, JSON.stringify({ _fixture: 'skill', stream: true,
      ...(gpt ? { model: 'fixture-gpt', input: 'fixture' } : { model: 'fixture-glm', messages: [] }),
    }), gpt ? '/responses' : chat);
    assert.equal(res.status, 200);
    await res.text();
  };
  const today = async () => toolReport(await json(c.baseURL, '/tools', c.key)).tools.at(-1);
  await submit(true);
  await submit(false);
  await eventually(async () => (await today()).calls.skill === 2, 'both protocols counted once');
  assert.deepEqual((await today()).skills, { 'fixture-demo': 2 });
  await (await c.upgrade())('applied');
  assert.deepEqual((await today()).skills, { 'fixture-demo': 2 });
  await c.restartHost();
  assert.deepEqual((await today()).calls, { skill: 2 });
  const restarted = await today();
  assert.equal(restarted.skills, undefined);
  assert.equal(restarted.skillNamesRecorded, 2);
  const dir = `${c.ledger}.d`;
  for (const name of await readdir(dir)) assert.ok(!(await readFile(`${dir}/${name}`)).includes('fixture-demo'));
  await submit(false);
  await eventually(async () => (await today()).skills?.['fixture-demo'] === 3, 'label resolves earlier counts');
});

test('native tool arguments arrive before completion, in order, and only usage reaches disk', async t => {
  const c = await cluster();
  t.after(c.close);
  const fn = { name: 'read', description: 'fixture-only'.repeat(128), parameters: { type: 'object', properties: { path: { type: 'string' } } } };
  for (const vendor of ['gpt', 'glm', 'deepseek']) {
    const gpt = vendor === 'gpt';
    const request = JSON.stringify({
      _fixture: 'tool', model: `fixture-${vendor}`, stream: true,
      ...(gpt ? { input: 'fixture', tools: [{ type: 'function', ...fn }] }
        : { messages: [], tools: [{ type: 'function', function: fn }] }),
    });
    const res = await post(c, request, gpt ? '/responses' : chat);
    assert.equal(res.status, 200);
    assert.equal(res.headers.get('content-type'), 'text/event-stream');
    const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
    let stream = '';
    while (!stream.endsWith('\n\n') || !stream.includes('{\\"path\\":')) {
      const { done, value } = await reader.read();
      assert.equal(done, false, 'stream ended before first tool fragment');
      stream += value;
    }
    assert.equal(total((await usage(c)).days, vendor).Calls, 0);
    assert.equal((await fetch(c.upstream + '/release-tool', { method: 'POST' })).status, 204);
    while (true) {
      const { done, value } = await reader.read();
      if (done) break;
      stream += value;
    }
    const frames = stream.trimEnd().split('\n\n').map(s => s.split('\n').at(-1).slice('data: '.length));
    if (!gpt) assert.equal(frames.pop(), '[DONE]');
    const events = frames.map(s => JSON.parse(s));
    const first = gpt ? events[0].item : events[0].choices[0].delta.tool_calls[0];
    assert.equal(gpt ? first.call_id : first.id, 'call_1');
    assert.equal(gpt ? first.name : first.function.name, 'read');
    const args = gpt ? events.slice(1, 3).map(e => e.delta)
      : events.slice(0, 2).map(e => e.choices[0].delta.tool_calls[0].function.arguments);
    assert.deepEqual(JSON.parse(args.join('')), { path: 'turngate-fixture.txt' });
    if (gpt) {
      assert.deepEqual(events.map(e => e.type), ['response.output_item.added', 'response.function_call_arguments.delta',
        'response.function_call_arguments.delta', 'response.function_call_arguments.done', 'response.output_item.done', 'response.completed']);
      assert.equal(events[3].arguments, args.join(''));
      assert.equal(events[4].item.arguments, args.join(''));
    } else assert.equal(events[1].choices[0].finish_reason, 'tool_calls');
    assert.deepEqual(total((await usage(c)).days, vendor), {
      Calls: 1, Measured: 1, Failures: 0, Interrupted: 0, Input: 19, Output: 4, Cached: 12, Bytes: Buffer.byteLength(request),
    });
  }
  assert.equal((await stats(c)).requests, 3);
  const { firstHTTP, measuredFallback } = await c.restartHost();
  const report = toolReport(await json(c.baseURL, '/tools', c.key));
  assert.equal(report.unsaved, false);
  assert.equal(report.tools?.length, 7);
  assert.deepEqual(report.tools.at(-1), {
    date: (await usage(c)).today, requests: 3, complete: 3, partial: 0, unavailable: 0,
    unsupported: 0, pending: 0, untracked: 0, withTools: 3, multiple: 0,
    calls: { read: 3 }, models: { 'fixture-gpt': 1, 'fixture-glm': 1, 'fixture-deepseek': 1 },
  });
  assert.ok(firstHTTP > 0);
  assert.equal(measuredFallback, 1);
  const dir = `${c.ledger}.d`;
  const files = [c.ledger, ...(await readdir(dir)).map(name => `${dir}/${name}`)];
  for (const path of files) {
    const saved = await readFile(path, 'utf8');
    for (const text of ['turngate-fixture.txt', 'read', 'fixture-only', 'call_1', 'fixture-vendor-only', c.key]) assert.ok(!saved.includes(text));
  }
});

test('invalid inputs stay local; upstream rejection and cut streams are never replayed', async t => {
  const c = await cluster();
  t.after(c.close);
  assert.equal((await post(c, body(), '/responses')).status, 404);
  assert.equal((await post(c, body({ model: 'unknown' }))).status, 404);
  assert.equal((await post(c, Buffer.from('invalid gzip'))).status, 400);
  const tooLarge = gzipSync(Buffer.alloc((32 << 20) + 1, 32), { level: 1 });
  assert.equal((await post(c, tooLarge)).status, 400);
  assert.equal((await stats(c)).requests, 0);
  const rejected = body({ _fixture: 'reject' });
  const redirected = body({ _fixture: 'redirect' });
  const cut = body({ _fixture: 'cut' });
  for (const [data, status] of [[rejected, 429], [redirected, 502]]) {
    const res = await post(c, data);
    assert.equal(res.status, status);
    assert.equal(res.headers.get('x-should-retry'), 'false');
    assert.equal(await res.text(), '');
  }
  const res = await post(c, cut);
  if (res.status === 200) await assert.rejects(res.text());
  else assert.equal(res.status, 502);
  assert.deepEqual(total((await usage(c)).days, 'deepseek'), {
    Calls: 3, Measured: 0, Failures: 3, Interrupted: 1, Input: 0, Output: 0, Cached: 0,
    Bytes: rejected.length + redirected.length + cut.length,
  });
  assert.equal((await stats(c)).requests, 3);
});

test('a complete Responses stream survives a vendor disconnect after the terminal event', async t => {
  const c = await cluster();
  t.after(c.close);
  const data = body({ model: 'fixture-gpt', input: 'test', _fixture: 'cut-after-terminal' });
  const res = await post(c, data, '/responses');
  assert.equal(res.status, 200);
  assert.match(await res.text(), /response\.output_text\.delta[\s\S]*event: response\.completed\ndata: .*}\n\n$/);
  assert.equal((await stats(c)).requests, 1);
  assert.deepEqual(total((await usage(c)).days, 'gpt'), {
    Calls: 1, Measured: 1, Failures: 0, Interrupted: 0, Input: 100, Output: 2, Cached: 10, Bytes: data.length,
  });
});

async function panelCluster(t) {
  const c = await cluster({ onModelEnd: rejected => panel.invalidate(rejected) });
  t.after(c.close);
  const panel = usageReader(c.key, undefined, fetch, c.baseURL);
  const reopen = async () => (await panel.activity(true)).summary.today;
  assert.equal((await reopen()).Calls, 0);
  return { c, reopen };
}

test('a native reader stopping at response.completed preserves the terminal result', async t => {
  const { c, reopen } = await panelCluster(t);
  const data = body({ model: 'fixture-gpt', input: 'test', _fixture: 'hold-after-terminal' });
  const res = await post(c, data, '/responses');
  const reader = res.body.pipeThrough(new TextDecoderStream()).getReader();
  let text = '';
  while (!text.includes('event: response.completed') || !text.endsWith('\n\n')) {
    const { done, value } = await reader.read();
    assert.equal(done, false);
    text += value;
  }
  await reader.cancel();
  await eventually(async () => (await stats(c)).cancellations === 1, 'upstream cancellation after terminal event');
  const counts = await eventually(async () => {
    const result = total((await usage(c)).days, 'gpt');
    return result.Calls && result;
  }, 'final settlement');
  assert.deepEqual(counts, {
    Calls: 1, Measured: 1, Failures: 0, Interrupted: 0, Input: 100, Output: 2, Cached: 10, Bytes: data.length,
  });
  assert.equal((await reopen()).Measured, 1);
});

test('an HTTP 200 vendor interruption keeps trailing usage and survives a Host restart', async t => {
  const c = await cluster();
  t.after(c.close);
  const data = body({ _fixture: 'aborted' });
  const res = await post(c, data);
  assert.equal(res.status, 200);
  assert.match(await res.text(), /"finish_reason":"aborted"[\s\S]*"usage"[\s\S]*data: \[DONE\]\n\n$/);
  assert.equal((await stats(c)).requests, 1);
  const { deepseek } = await readUsage(c.key, AbortSignal.timeout(8000), fetch, c.baseURL);
  assert.match(deepseek.usage.windows.today.valueLabel, /1 failed \(1 interrupted\)/);
  assert.match(deepseek.usage.windows.tokens.valueLabel, /In 17 · Out 1 · Cached 9/);
  await c.restartHost();
  assert.deepEqual(total((await usage(c)).days, 'deepseek'), {
    Calls: 1, Measured: 1, Failures: 1, Interrupted: 1, Input: 17, Output: 1, Cached: 9, Bytes: data.length,
  });
});

test('caller cancellation and Relay loss cancel the vendor, reconnect only serves a new request', async t => {
  const { c, reopen } = await panelCluster(t);
  const held = body({ _fixture: 'hold' });
  for (const attempt of [1, 2]) {
    const controller = new AbortController();
    const res = await post(c, held, chat, AbortSignal.any([controller.signal, AbortSignal.timeout(12000)]));
    const reader = res.body.getReader();
    assert.match(new TextDecoder().decode((await reader.read()).value), /chat.completion.chunk/);
    const interrupted = assert.rejects(reader.read());
    if (attempt === 1) controller.abort();
    else {
      const ended = await c.restartRelay();
      assert.equal((ended['device_read/eof'] ?? 0) + (ended['device_read/reset'] ?? 0), 1);
      assert.equal(ended['data_closed/relay_shutdown'], 1);
      assert.equal(ended['control_disconnected/relay_shutdown'], 1);
    }
    await interrupted;
    await eventually(async () => (await stats(c)).cancellations === attempt, 'upstream cancellation');
    await eventually(async () => total((await usage(c)).days, 'deepseek').Interrupted === attempt, 'interruption settlement');
    assert.equal((await reopen()).Interrupted, attempt);
  }
  const next = await post(c, body());
  assert.match(await next.text(), /data: \[DONE\]/);
  assert.equal((await stats(c)).requests, 3);
  assert.deepEqual(total((await usage(c)).days, 'deepseek'), {
    Calls: 3, Measured: 1, Failures: 2, Interrupted: 2, Input: 12345, Output: 279, Cached: 9000,
    Bytes: held.length * 2 + body().length,
  });
});

test('a controlled Host shutdown persists a still-streaming call exactly once', async t => {
  const c = await cluster();
  t.after(c.close);
  const held = body({ _fixture: 'hold' });
  const res = await post(c, held);
  const reader = res.body.getReader();
  const first = await reader.read();
  assert.ok(first.value.length > 0);
  const interrupted = assert.rejects(reader.read());
  await c.restartHost();
  await interrupted;
  assert.deepEqual(total((await usage(c)).days, 'deepseek'), {
    Calls: 1, Measured: 0, Failures: 1, Interrupted: 1, Input: 0, Output: 0, Cached: 0, Bytes: held.length,
  });
  assert.equal((await stats(c)).requests, 0);
});
