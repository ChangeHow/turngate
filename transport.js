import { timingSafeEqual, X509Certificate } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { Agent as LocalAgent, createServer, request as localRequest } from 'node:http';
import { Agent, request } from 'node:https';
import { isIP } from 'node:net';
import { isAbsolute } from 'node:path';
import { compressor, maxBody } from './compression.js';
import { networkFailure } from './diagnostics.js';
import { baseURL, gatewayKey } from './gateway.js';
const maxCallMs = 15 * 60 * 1000 + 30_000;
const reads = new Map([
    ['/v1/week', 'usage'], ['/v1/week/today', 'usage'], ['/v1/week/chart', 'usage'], ['/v1/tools', 'usage'],
    ['/v1/usage/today', 'usage'],
    ['/health', 'loopback'], ['/v1/models', 'models'], ['/v1/usage', 'usage'], ['/v1/quota', 'quota'],
]);
const writes = new Map([['/v1/responses', 'responses'], ['/v1/chat/completions', 'chat']]);
const dayModels = /^\/v1\/week\/models\?date=\d{4}-\d{2}-\d{2}&vendor=(gpt|glm|deepseek)$/;
const dayVendor = /^\/v1\/week\/vendor\?date=\d{4}-\d{2}-\d{2}&vendor=(gpt|glm|deepseek)&hours=(6|24)$/;
function dnsName(value) {
    return value.length <= 253 && !isIP(value) && value.split('.').every(label => /^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$/i.test(label));
}
function address(value) {
    const match = /^(?:\[([0-9a-f:]+)\]|([a-z0-9.-]+)):(\d{1,5})$/i.exec(value);
    const hostname = match?.[1] ?? match?.[2] ?? '';
    const port = Number(match?.[3]);
    if (!(port > 0 && port <= 65535) || !(isIP(hostname) || dnsName(hostname))) {
        throw Error('Expected a relay host and port');
    }
    return { hostname, port };
}
export class PairingError extends Error {
}
// Only this prefix is an HTTP credential. The suffix provisions a single
// trust anchor locally, before the first network operation.
const paired = /^(sk-turngate-[0-9a-f]{64})\.([A-Za-z0-9_-]{1,5462})$/;
export function deviceToken(key) {
    return paired.exec(key)?.[1] ?? key;
}
function pairedDestination(value, key) {
    const name = typeof value === 'string' ? value.trim().toLowerCase() : '';
    if (!name)
        throw new PairingError('请在 Plugin options 中填写 Gateway domain。');
    if (name === 'local') {
        if (key.startsWith('sk-turngate-') && !/^sk-turngate-[0-9a-f]{64}$/.test(key)) {
            throw new PairingError('远端 Key 需要填写网关域名。');
        }
        return;
    }
    const match = /^(?:https:\/\/)?([a-z0-9.-]+)(?::(\d{1,5}))?(?:\/v1)?\/?$/.exec(name);
    const hostname = match?.[1] ?? '';
    const port = Number(match?.[2] ?? 9175);
    const servername = `host.${hostname}`;
    if (!dnsName(hostname) || !dnsName(servername) || /^[0-9.]+$/.test(hostname) || port < 1 || port > 65535) {
        throw new PairingError('请检查 Gateway domain，例如 gateway.example.com。');
    }
    try {
        const encoded = paired.exec(key)?.[2];
        if (!encoded)
            throw Error();
        const cert = new X509Certificate(Buffer.from(encoded, 'base64url'));
        if (!cert.ca || !cert.verify(cert.publicKey) || cert.raw.toString('base64url') !== encoded)
            throw Error();
        return { hostname, port, servername, ca: cert.toString(), rejectUnauthorized: true, minVersion: 'TLSv1.3' };
    }
    catch {
        throw new PairingError('请粘贴家中 Host 签发的完整远端 Key。');
    }
}
function fail(res, status) {
    if (res.headersSent || res.destroyed) {
        res.destroy();
        return;
    }
    res.writeHead(status, { 'cache-control': 'no-store', connection: 'close', 'x-should-retry': 'false' });
    res.end();
}
async function payload(req, codec, zstd, signal, diagnostics) {
    const encoding = req.headers['content-encoding'] ?? 'identity';
    if (encoding !== 'identity' && encoding !== 'gzip' && encoding !== 'zstd')
        return { status: 415 };
    const chunks = [];
    let size = 0;
    if (Number(req.headers['content-length']) > maxBody)
        return { status: 413 };
    for await (const chunk of req.iterator({ destroyOnReturn: false })) {
        size += chunk.length;
        if (size > maxBody)
            return { status: 413 };
        chunks.push(chunk);
    }
    const raw = chunks.length === 1 ? chunks[0] : Buffer.concat(chunks, size);
    if (codec && encoding === 'identity' && size >= 1024) {
        const method = zstd ? 'zstd' : 'gzip';
        const compressed = await codec.encode(raw, method, signal);
        if (!compressed && !signal.aborted)
            diagnostics?.add('compression', 'fallback');
        // Any fallback happens before the only upstream POST is constructed.
        if (compressed && compressed.length < size)
            return { data: compressed, encoding: method };
    }
    return { data: raw, encoding };
}
async function destination(options, key) {
    const { relayAddress = '', gatewayCA = '', gatewayServerName = '', gzip = true } = options;
    const legacy = relayAddress !== '' || gatewayCA !== '' || gatewayServerName !== '';
    if (options.gatewayURL !== undefined || (key.startsWith('sk-turngate-') && key.includes('.'))) {
        if (legacy)
            throw new PairingError('请移除旧的远端连接配置，再填写域名和 Key。');
        return pairedDestination(options.gatewayURL, key);
    }
    // Keep the explicit low-level transport contract for existing clients.
    if (!legacy)
        return;
    if (typeof relayAddress !== 'string' || typeof gatewayCA !== 'string' || !isAbsolute(gatewayCA)
        || typeof gatewayServerName !== 'string' || !dnsName(gatewayServerName) || typeof gzip !== 'boolean') {
        throw Error('Remote mode requires relayAddress, gatewayServerName and an absolute gatewayCA file');
    }
    const target = address(relayAddress);
    let ca;
    try {
        // Use exactly one provisioned trust anchor, never the relay's trust store.
        ca = new X509Certificate(await readFile(gatewayCA)).toString();
    }
    catch {
        throw Error('Unable to read the Host certificate authority');
    }
    return { ...target, servername: gatewayServerName, ca, rejectUnauthorized: true, minVersion: 'TLSv1.3' };
}
// Native adapters always use the temporary loopback port. A client holding a
// paired key can also call a co-located Host directly, without this adapter.
export async function openTransport(options, key, adapterKey, codec = compressor(), diagnostics, onModelEnd) {
    if (!gatewayKey(key) || (adapterKey !== undefined && !gatewayKey(adapterKey)))
        throw Error('Invalid device key');
    const remote = await destination(options, key);
    if (!remote && adapterKey === undefined)
        return { baseURL, async close() { } };
    const local = new URL(baseURL);
    const target = remote ?? { hostname: local.hostname, port: Number(local.port) };
    const send = remote ? request : localRequest;
    const agentOptions = { keepAlive: true, maxFreeSockets: 8, maxSockets: 32 };
    const agent = remote ? new Agent(agentOptions) : new LocalAgent(agentOptions);
    const authorization = `Bearer ${deviceToken(key)}`;
    const readAuth = Buffer.from(`Bearer ${key}`);
    const postAuth = adapterKey ? Buffer.from(`Bearer ${adapterKey}`) : readAuth;
    const active = new Set();
    let closed;
    const compress = remote && options.gzip !== false ? codec : undefined;
    let zstd = false;
    const server = createServer(async (req, res) => {
        // A pipelined request can still arrive on a retiring connection.
        if (closed)
            return fail(res, 503);
        const post = req.method === 'POST';
        const expected = post ? postAuth : readAuth;
        const supplied = Buffer.from(req.headers.authorization ?? '');
        if (req.headers.origin !== undefined || supplied.length !== expected.length || !timingSafeEqual(supplied, expected)) {
            diagnostics?.add('loopback', 'http', 401);
            return fail(res, 401);
        }
        const path = req.url ?? '';
        const scope = post ? writes.get(path) : req.method === 'GET' &&
            (reads.get(path) ?? (dayModels.test(path) || dayVendor.test(path) ? 'usage' : undefined));
        if (!scope) {
            diagnostics?.add('loopback', 'http', 404);
            return fail(res, 404);
        }
        const started = performance.now();
        let headersMs;
        let route;
        let tier;
        let outcome;
        const controller = new AbortController();
        active.add(res);
        const expire = () => {
            outcome = 'timeout';
            controller.abort();
            if (!req.complete || res.headersSent)
                res.destroy();
        };
        const timeout = setTimeout(expire, maxCallMs);
        res.once('close', () => {
            clearTimeout(timeout);
            active.delete(res);
            const status = res.headersSent ? res.statusCode : 0;
            // Native readers may stop at the terminal SSE event before HTTP EOF.
            // A closed reader alone does not establish whether generation failed.
            const result = outcome ?? (res.writableFinished ? (status >= 400 ? 'http' : 'ok')
                : status ? 'client_closed' : 'cancelled');
            const elapsed = performance.now() - started;
            diagnostics?.add(scope, result, status, elapsed, headersMs, route, tier);
            if (closed && post)
                diagnostics?.add('drain', result, status, elapsed, headersMs, route, tier);
            if (!res.writableFinished)
                controller.abort();
            // A panel cache failure must not interrupt other streams or shutdown.
            if (post && onModelEnd) {
                try {
                    onModelEnd(status === 401 || status === 403);
                }
                catch {
                    diagnostics?.add('usage', 'dropped');
                }
            }
        });
        try {
            const headers = { authorization, 'accept-encoding': 'identity' };
            const history = remote && path === '/v1/usage' &&
                req.headers['accept-encoding']?.split(',').some(value => value.trim().toLowerCase() === 'gzip');
            if (history)
                headers['accept-encoding'] = 'gzip';
            let body;
            if (post) {
                const result = await payload(req, compress, zstd, controller.signal, diagnostics);
                if ('status' in result)
                    return fail(res, result.status);
                diagnostics?.add('compression', result.encoding, 0, performance.now() - started);
                body = result.data;
                headers['content-type'] = 'application/json';
                headers['content-length'] = String(body.length);
                if (result.encoding !== 'identity')
                    headers['content-encoding'] = result.encoding;
                if (req.headers.accept)
                    headers.accept = req.headers.accept;
            }
            if (controller.signal.aborted)
                return fail(res, 504);
            const outgoing = send({
                ...target, agent, method: req.method, path, headers, signal: controller.signal,
            }, incoming => {
                headersMs = performance.now() - started;
                if (post) {
                    route = incoming.headers['turngate-model'];
                    tier = incoming.headers['turngate-service-tier'];
                }
                const status = incoming.statusCode ?? 502;
                if (status < 200 || status >= 300) {
                    incoming.destroy();
                    return fail(res, status >= 400 && status <= 599 ? status : 502);
                }
                if (path === '/v1/models') {
                    const accepted = incoming.headers['accept-encoding'] ?? '';
                    zstd = accepted.split(',').some(name => name.trim().toLowerCase() === 'zstd');
                }
                if (path === '/v1/usage' && incoming.headers['turngate-usage-delta'] === 'today') {
                    res.setHeader('Turngate-Usage-Delta', 'today');
                }
                if (history && incoming.headers['content-encoding'] === 'gzip')
                    res.setHeader('Content-Encoding', 'gzip');
                res.writeHead(status, {
                    'content-type': incoming.headers['content-type'] ?? 'application/json',
                    'cache-control': 'no-store',
                });
                incoming.once('error', () => {
                    outcome ??= 'interrupted';
                    res.destroy();
                });
                incoming.pipe(res);
            });
            outgoing.once('error', err => {
                outcome ??= controller.signal.aborted ? 'cancelled' : networkFailure(err.code);
                fail(res, controller.signal.aborted ? 504 : 502);
            });
            outgoing.setTimeout(maxCallMs, expire);
            outgoing.end(body);
        }
        catch {
            outcome ??= controller.signal.aborted ? 'cancelled' : 'network';
            fail(res, 502);
        }
    });
    server.headersTimeout = 10_000;
    server.requestTimeout = 120_000;
    await new Promise((resolve, reject) => {
        server.once('error', reject);
        server.listen(0, '127.0.0.1', () => {
            server.off('error', reject);
            resolve();
        });
    });
    const listener = server.address();
    if (!listener || typeof listener === 'string')
        throw Error('Unable to bind the local Turngate transport');
    return {
        baseURL: `http://127.0.0.1:${listener.port}/v1`,
        close() {
            if (closed)
                return closed;
            // Stop admission synchronously. Already authenticated requests retain
            // their own caller cancellation and timeout until the response ends.
            const stopped = new Promise(resolve => server.close(() => resolve()));
            const pending = [...active];
            if (pending.some(res => res.req.method === 'POST'))
                diagnostics?.add('shutdown', 'draining');
            // Node can report server close before the last response's close event.
            // Destroying its upstream socket then misclassifies a reader cancellation.
            const responses = pending.map(res => new Promise(resolve => res.once('close', resolve)));
            closed = Promise.all(responses).then(async () => {
                server.closeAllConnections(); // Only idle or incomplete connections remain.
                agent.destroy();
                await Promise.all([stopped, codec.close()]);
            });
            return closed;
        },
    };
}
