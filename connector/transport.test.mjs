import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { once } from 'node:events';
import { mkdtemp, readFile, rm, symlink } from 'node:fs/promises';
import { createServer } from 'node:https';
import { createConnection } from 'node:net';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { buffer } from 'node:stream/consumers';
import { test } from 'node:test';
import { gzipSync, gunzipSync, zstdCompressSync, zstdDecompressSync } from 'node:zlib';
import { compressor } from './dist/compression.js';
import { openTransport } from './dist/transport.js';

const key = 'synthetic-device-key-01234567890123456789';
const headers = { authorization: `Bearer ${key}` };
const options = { relayAddress: '127.0.0.1:1234', gatewayServerName: 'host.test', gatewayCA: '/nonexistent/test.pem' };

test('local mode is explicit; incomplete remote options never fall back', async () => {
  const local = await openTransport({}, key);
  assert.equal(local.baseURL, 'http://127.0.0.1:9173/v1');
  await local.close();
  await assert.rejects(openTransport({}, 'short'));
  for (const invalid of [
    { relayAddress: '127.0.0.1:443' }, { gatewayCA: '/tmp/ca.pem' }, { gatewayServerName: 'host.test' },
    { ...options, relayAddress: 'https://relay.test:443' }, { ...options, relayAddress: 'example.com:65536' },
    { ...options, gatewayServerName: '*.test' }, { ...options, gatewayCA: './ca.pem' }, options,
  ]) await assert.rejects(openTransport(invalid, key));
});

test('remote pairing rejects a missing or damaged CA; a local key needs no CA', async () => {
  const token = `sk-turngate-${randomBytes(32).toString('hex')}`;
  const damaged = `${token}.bm90LWEtdHJ1c3QtYW5jaG9y`;
  await assert.rejects(openTransport({ gatewayURL: 'relay.test' }, damaged), error => !error.message.includes(token));
  await assert.rejects(openTransport({ gatewayURL: 'relay.test' }, token));
  await assert.rejects(openTransport({ ...options, gatewayURL: 'relay.test' }, token));
  const local = await openTransport({ gatewayURL: 'local' }, token);
  assert.equal(local.baseURL, 'http://127.0.0.1:9173/v1');
  await local.close();
});

async function fixture(t, handler, gzip = true, adapterKey, codec, diagnostics, onModelEnd) {
  const dir = await mkdtemp(join(tmpdir(), 'connector-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const cert = join(dir, 'cert.pem');
  const privateKey = join(dir, 'cert.key');
  execFileSync('openssl', ['req', '-x509', '-newkey', 'ec', '-pkeyopt', 'ec_paramgen_curve:P-256',
    '-noenc', '-days', '1', '-subj', '/CN=host.test', '-addext', 'subjectAltName=DNS:host.test',
    '-keyout', privateKey, '-out', cert], { stdio: 'ignore' });
  const srv = createServer({ cert: await readFile(cert), key: await readFile(privateKey) }, handler);
  srv.listen(0, '127.0.0.1');
  await once(srv, 'listening');
  const transport = await openTransport({
    ...options, gatewayCA: cert, relayAddress: `127.0.0.1:${srv.address().port}`, gzip,
  }, key, adapterKey, codec, diagnostics, onModelEnd);
  t.after(async () => {
    await transport.close();
    srv.closeAllConnections();
    await new Promise(resolve => srv.close(resolve));
  });
  assert.match(transport.baseURL, /^http:\/\/127\.0\.0\.1:\d+\/v1$/);
  return transport;
}

test('native adapter tokens authorize only model POSTs and never reach Host', async t => {
  const token = 'ephemeral-loopback-token-01234567890123456789';
  const calls = [];
  const { baseURL } = await fixture(t, (req, res) => {
    calls.push([req.url, req.headers.authorization]);
    req.resume();
    res.end('{}');
  }, true, token);
  const auth = { authorization: `Bearer ${token}` };
  assert.equal((await fetch(baseURL + '/usage', { headers: auth })).status, 401);
  assert.equal((await fetch(baseURL + '/models', { headers })).status, 200);
  const post = { method: 'POST', body: '{}' };
  assert.equal((await fetch(baseURL + '/responses', { ...post, headers })).status, 401);
  assert.equal((await fetch(baseURL + '/responses', { ...post, headers: auth })).status, 200);
  assert.deepEqual(calls, [['/v1/models', headers.authorization], ['/v1/responses', headers.authorization]]);
});

test('reject unauthenticated, cross-origin and out-of-scope calls before network I/O', async t => {
  let calls = 0;
  const { baseURL } = await fixture(t, (_, res) => { calls++; res.end(); });
  for (const [path, extra, expected] of [
    ['/models', { authorization: '' }, 401],
    ['/models', { authorization: `Bearer ${key}x` }, 401],
    ['/usage', { origin: 'https://example.test' }, 401],
    ['/models?url=invalid', {}, 404],
    ['/chat/completions', {}, 404],
  ]) {
    const res = await fetch(baseURL + path, { headers: { ...headers, ...extra } });
    assert.equal(res.status, expected);
  }
  const invalid = await fetch(baseURL + '/responses', {
    method: 'POST', headers: { ...headers, 'content-encoding': 'br' }, body: 'invalid',
  });
  assert.equal(invalid.status, 415);
  assert.equal(calls, 0);
});

test('TLS 1.3, per-call gzip, header filtering, response bytes and shutdown', async t => {
  const payloads = [];
  const { baseURL, close } = await fixture(t, async (req, res) => {
    assert.equal(req.socket.getProtocol(), 'TLSv1.3');
    assert.equal(req.headers.authorization, headers.authorization);
    assert.equal(req.headers['x-api-key'], undefined);
    assert.equal(req.headers.cookie, undefined);
    const parts = [];
    for await (const part of req) parts.push(part);
    payloads.push([req.headers['content-encoding'], Buffer.concat(parts)]);
    res.writeHead(200, { 'content-type': 'text/event-stream', 'set-cookie': 'private' });
    res.end('data: ok\r\n\r\n');
  });
  const plain = Buffer.from('compressible'.repeat(1024));
  const zipped = gzipSync(plain);
  for (const [body, encoding] of [[plain, 'identity'], [plain, 'identity'], [zipped, 'gzip']]) {
    const r = await fetch(baseURL + '/chat/completions', {
      method: 'POST', headers: { ...headers, 'content-encoding': encoding, 'x-api-key': 'unused', cookie: 'unused' }, body,
    });
    assert.equal(await r.text(), 'data: ok\r\n\r\n');
    assert.equal(r.headers.get('set-cookie'), null);
  }
  assert.equal(payloads.length, 3);
  for (const [encoding, bytes] of payloads) {
    assert.equal(encoding, 'gzip');
    assert.ok(bytes.length < plain.length);
    assert.deepEqual(gunzipSync(bytes), plain);
  }
  assert.deepEqual(payloads[2][1], zipped);
  await close();
  await assert.rejects(fetch(baseURL + '/models', { headers }));
});

test('distinguish stopping at the final SSE event from HTTP EOF, including during unload', { timeout: 5000 }, async t => {
  const event = 'event: response.completed\ndata: {"type":"response.completed"}\n\n';
  const end = Promise.withResolvers(), early = Promise.withResolvers(), retired = Promise.withResolvers();
  const diagnostics = {
    add(scope, outcome, status, elapsed, headers, model, tier) {
      if (scope === 'drain') retired.resolve(outcome);
      if (scope !== 'responses') return;
      assert.ok(elapsed >= headers && headers >= 0);
      (tier ? early : end).resolve([outcome, status, model, tier]);
    },
  };
  let count = 0;
  const { baseURL, close } = await fixture(t, (req, res) => {
    req.resume();
    res.setHeader('Content-Type', 'text/event-stream');
    res.setHeader('Turngate-Model', 'gpt-6.2-astra');
    if (++count === 1) return res.end(event);
    res.setHeader('Turngate-Service-Tier', 'priority');
    res.write(event); // Leave HTTP open until the reader closes the stream.
  }, false, undefined, undefined, diagnostics);
  const call = () => fetch(baseURL + '/responses', { method: 'POST', headers, body: '{}' });
  assert.equal(await (await call()).text(), event);
  assert.deepEqual(await end.promise, ['ok', 200, 'gpt-6.2-astra', undefined]);
  for (const unload of [false, true]) {
    const stream = (await call()).body.pipeThrough(new TextDecoderStream()).getReader();
    let text = '';
    while (!text.endsWith('\n\n')) {
      const { value, done } = await stream.read();
      assert.equal(done, false);
      text += value;
    }
    assert.equal(text, event);
    if (unload) void close();
    await stream.cancel();
    if (unload) assert.equal(await retired.promise, 'client_closed');
    else assert.deepEqual(await early.promise, ['client_closed', 200, 'gpt-6.2-astra', 'priority']);
  }
});

test('unloading retires the port and drains accepted POSTs even if panel invalidation fails', { timeout: 5000 }, async t => {
  const waiting = Promise.withResolvers();
  const token = 'ephemeral-loopback-token-01234567890123456789';
  let calls = 0, notifications = 0, streaming;
  const first = 'data: {"type":"response.created"}\n\n';
  const last = 'data: {"type":"response.completed"}\n\n';
  const transport = await fixture(t, (req, res) => {
    req.resume();
    res.setHeader('Content-Type', 'text/event-stream');
    if (++calls === 1) {
      streaming = res;
      res.write(first);
    } else waiting.resolve(res);
  }, false, token, undefined, undefined, () => {
    notifications++;
    throw Error('Synthetic panel failure');
  });
  const call = () => fetch(transport.baseURL + '/responses', {
    method: 'POST', headers: { authorization: `Bearer ${token}` }, body: '{}',
  });
  const started = await call();
  const pending = call();
  const beforeHeaders = await waiting.promise;
  const result = Promise.all([started.text(), pending.then(res => res.text())]);
  const closed = transport.close();
  await assert.rejects(call(), error => error.cause?.code === 'ECONNREFUSED');
  streaming.end(last);
  beforeHeaders.end(last);
  assert.deepEqual(await result, [first + last, last]);
  await closed;
  assert.equal(calls, 2);
  assert.equal(notifications, 2);
});

test('a retiring connection finishes an accepted upload but refuses a pipelined POST', { timeout: 5000 }, async t => {
  const token = 'ephemeral-loopback-token-01234567890123456789';
  const sent = [];
  const { baseURL, close } = await fixture(t, async (req, res) => {
    sent.push((await buffer(req)).toString());
    res.end('accepted');
  }, false, token);
  const socket = createConnection(Number(new URL(baseURL).port), '127.0.0.1');
  t.after(() => socket.destroy());
  const request = `POST /v1/responses HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer ${token}\r\nContent-Length: 2\r\n`;
  // Wait for the first request's headers to reach the adapter before retiring it.
  socket.write(request + 'Expect: 100-continue\r\n\r\n');
  const [interim] = await once(socket, 'data');
  assert.match(interim.toString(), /^HTTP\/1\.1 100 Continue/);
  const drained = close();
  const reply = buffer(socket);
  socket.write('{}' + request + '\r\n[]');
  assert.match((await reply).toString(), /HTTP\/1\.1 200 OK[\s\S]*accepted[\s\S]*HTTP\/1\.1 503 Service Unavailable/);
  await drained;
  assert.deepEqual(sent, ['{}']);
});

test('only successful discovery negotiates zstd, without recompressing frames or retrying a rejected POST', async t => {
  const sent = [];
  let discovery = 401, advertise = 'gzip, ZSTD';
  const { baseURL } = await fixture(t, async (req, res) => {
    if (req.method === 'GET') {
      res.writeHead(req.url === '/v1/models' ? discovery : 200, { 'accept-encoding': advertise });
      return res.end('{}');
    }
    sent.push({ encoding: req.headers['content-encoding'], body: await buffer(req) });
    if (sent.length === 3) res.writeHead(415);
    res.end();
  });
  const raw = Buffer.alloc(1024, 97);
  const get = async path => (await fetch(baseURL + path, { headers })).status;
  const post = async (body, extra = {}) => (await fetch(baseURL + '/responses', {
    method: 'POST', body, headers: { ...headers, ...extra },
  })).status;
  assert.equal(await get('/usage'), 200);
  assert.equal(await get('/models'), 401);
  assert.equal(await post(raw), 200);
  discovery = 200;
  assert.equal(await get('/models'), 200);
  assert.equal(await post(raw.subarray(1)), 200);
  assert.equal(await post(raw), 415);
  const frame = zstdCompressSync(randomBytes(4096));
  assert.equal(await post(frame, { 'content-encoding': 'zstd' }), 200);
  advertise = 'gzip';
  assert.equal(await get('/models'), 200);
  assert.equal(await post(raw), 200);
  assert.deepEqual(sent.map(r => r.encoding), ['gzip', undefined, 'zstd', 'zstd', 'gzip']);
  assert.deepEqual(gunzipSync(sent[0].body), raw);
  assert.deepEqual(sent[1].body, raw.subarray(1));
  assert.deepEqual(zstdDecompressSync(sent[2].body), raw);
  assert.deepEqual(sent[3].body, frame);
  assert.deepEqual(gunzipSync(sent[4].body), raw);
});

test('parallel Go frames decode independently after an in-flight cancellation and an incompressible frame', async t => {
  const worker = compressor();
  t.after(worker.close);
  const signal = AbortSignal.timeout(8000);
  const controller = new AbortController();
  const aborted = worker.encode(Buffer.alloc(1 << 20, 65), 'zstd', controller.signal);
  controller.abort();
  const uncompressed = worker.encode(randomBytes(4096), 'zstd', signal);
  const jobs = Array.from({ length: 12 }, async (_, i) => {
    const data = i % 3 === 0 ? Buffer.from(randomBytes(192 * 1024).toString('base64')) : Buffer.alloc(4096 + i, i);
    const encoding = i % 2 === 0 ? 'zstd' : 'gzip';
    const encoded = await worker.encode(data, encoding, signal);
    assert.ok(encoded && encoded.length < data.length);
    assert.deepEqual((encoding === 'zstd' ? zstdDecompressSync : gunzipSync)(encoded), data);
  });
  assert.equal(await aborted, undefined);
  assert.equal(await uncompressed, undefined);
  await Promise.all(jobs);
  await worker.close();
  assert.equal(await worker.encode(Buffer.alloc(4096), 'zstd', signal), undefined);
});

test('missing Go helper sends the original once; a later request can use the restored helper', async t => {
  const dir = await mkdtemp(join(tmpdir(), 'turngate-worker-'));
  t.after(() => rm(dir, { recursive: true, force: true }));
  const executable = join(dir, 'helper');
  const sent = [];
  const { baseURL } = await fixture(t, async (req, res) => {
    if (req.method === 'GET') return res.writeHead(200, { 'accept-encoding': 'zstd, gzip' }).end('{}');
    sent.push([req.headers['content-encoding'], await buffer(req)]);
    res.end();
  }, true, undefined, compressor(executable));
  await (await fetch(baseURL + '/models', { headers })).json();
  const data = Buffer.alloc(10000, 65);
  const post = () => fetch(baseURL + '/responses', { method: 'POST', body: data, headers });
  assert.equal((await post()).status, 200);
  await symlink(new URL('./dist/turngate-compress', import.meta.url), executable);
  assert.equal((await post()).status, 200);
  assert.deepEqual(sent.map(([encoding]) => encoding), [undefined, 'zstd']);
  assert.deepEqual(sent[0][1], data);
  assert.deepEqual(zstdDecompressSync(sent[1][1]), data);
});

test('aborting during compression prevents a late POST even when the encoder returns a result', { timeout: 5000 }, async t => {
  const started = Promise.withResolvers();
  const finished = Promise.withResolvers();
  const sent = [];
  const { baseURL } = await fixture(t, async (req, res) => {
    sent.push(await buffer(req));
    res.end();
  }, true, undefined, {
    async encode(data, _, signal) {
      const cancelled = once(signal, 'abort');
      started.resolve();
      await cancelled;
      finished.resolve();
      return gzipSync(data);
    },
    async close() {},
  });
  const controller = new AbortController();
  const url = baseURL + '/responses';
  const cancelled = assert.rejects(fetch(url, {
    method: 'POST', body: Buffer.alloc(4096), headers, signal: controller.signal,
  }), { name: 'AbortError' });
  await started.promise;
  controller.abort();
  await Promise.all([cancelled, finished.promise]);
  assert.equal((await fetch(url, { method: 'POST', body: 'next', headers })).status, 200);
  assert.deepEqual(sent, [Buffer.from('next')]);
});

test('disabled gzip, redirect and failure sanitization, no POST replay', async t => {
  let calls = 0;
  const { baseURL } = await fixture(t, async (req, res) => {
    assert.equal(req.headers['content-encoding'], undefined);
    req.resume();
    if (++calls === 1) res.writeHead(307, { location: '/v1/responses' });
    else if (calls === 2) res.writeHead(429);
    else return req.socket.destroy();
    res.end('private error detail');
  }, false);
  for (const status of [502, 429, 502]) {
    const res = await fetch(baseURL + '/responses', { method: 'POST', headers, body: 'x'.repeat(2048) });
    assert.equal(res.status, status);
    assert.equal(res.headers.get('x-should-retry'), 'false');
    assert.equal(await res.text(), '');
  }
  assert.equal(calls, 3);
});
