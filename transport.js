import { timingSafeEqual, X509Certificate } from 'node:crypto';
import { readFile } from 'node:fs/promises';
import { Agent as LocalAgent, createServer, request as localRequest } from 'node:http';
import { Agent, request } from 'node:https';
import { isIP } from 'node:net';
import { isAbsolute } from 'node:path';
import { compressor, maxBody } from './compression.js';
import { baseURL, gatewayKey } from './gateway.js';
const maxCallMs = 15 * 60 * 1000 + 30_000;
const reads = new Set(['/health', '/v1/models', '/v1/usage', '/v1/quota']);
const writes = new Set(['/v1/responses', '/v1/chat/completions']);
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
function fail(res, status) {
    if (res.headersSent || res.destroyed) {
        res.destroy();
        return;
    }
    res.writeHead(status, { 'cache-control': 'no-store', connection: 'close', 'x-should-retry': 'false' });
    res.end();
}
async function payload(req, codec, zstd, signal) {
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
        // Any fallback happens before the only upstream POST is constructed.
        if (compressed && compressed.length < size)
            return { data: compressed, encoding: method };
    }
    return { data: raw, encoding };
}
async function destination(options) {
    const { relayAddress = '', gatewayCA = '', gatewayServerName = '', gzip = true } = options;
    if (relayAddress === '' && gatewayCA === '' && gatewayServerName === '')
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
export async function openTransport(options, key, adapterKey, codec = compressor()) {
    if (!gatewayKey(key) || (adapterKey !== undefined && !gatewayKey(adapterKey)))
        throw Error('Invalid device key');
    const remote = await destination(options);
    if (!remote && adapterKey === undefined)
        return { baseURL, async close() { } };
    const local = new URL(baseURL);
    const target = remote ?? { hostname: local.hostname, port: Number(local.port) };
    const send = remote ? request : localRequest;
    const agentOptions = { keepAlive: true, maxFreeSockets: 8, maxSockets: 32 };
    const agent = remote ? new Agent(agentOptions) : new LocalAgent(agentOptions);
    const authorization = `Bearer ${key}`;
    const readAuth = Buffer.from(authorization);
    const postAuth = adapterKey ? Buffer.from(`Bearer ${adapterKey}`) : readAuth;
    const active = new Set();
    const compress = remote && options.gzip !== false ? codec : undefined;
    let zstd = false;
    const server = createServer(async (req, res) => {
        const post = req.method === 'POST';
        const expected = post ? postAuth : readAuth;
        const supplied = Buffer.from(req.headers.authorization ?? '');
        if (req.headers.origin !== undefined || supplied.length !== expected.length || !timingSafeEqual(supplied, expected)) {
            return fail(res, 401);
        }
        const path = req.url ?? '';
        if (!(post ? writes.has(path) : req.method === 'GET' && reads.has(path)))
            return fail(res, 404);
        const controller = new AbortController();
        active.add(controller);
        const timeout = setTimeout(() => controller.abort(), maxCallMs);
        res.once('close', () => {
            clearTimeout(timeout);
            active.delete(controller);
            if (!res.writableFinished)
                controller.abort();
        });
        try {
            const headers = { authorization, 'accept-encoding': 'identity' };
            let body;
            if (post) {
                const result = await payload(req, compress, zstd, controller.signal);
                if ('status' in result)
                    return fail(res, result.status);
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
                const status = incoming.statusCode ?? 502;
                if (status < 200 || status >= 300) {
                    incoming.destroy();
                    return fail(res, status >= 400 && status <= 599 ? status : 502);
                }
                if (path === '/v1/models') {
                    const accepted = incoming.headers['accept-encoding'] ?? '';
                    zstd = accepted.split(',').some(name => name.trim().toLowerCase() === 'zstd');
                }
                res.writeHead(status, {
                    'content-type': incoming.headers['content-type'] ?? 'application/json',
                    'cache-control': 'no-store',
                });
                incoming.once('error', () => res.destroy());
                incoming.pipe(res);
            });
            outgoing.once('error', () => fail(res, controller.signal.aborted ? 504 : 502));
            outgoing.setTimeout(maxCallMs, () => controller.abort());
            outgoing.end(body);
        }
        catch {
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
        async close() {
            const closed = new Promise(resolve => server.close(() => resolve()));
            for (const controller of active)
                controller.abort();
            server.closeAllConnections();
            agent.destroy();
            await Promise.all([closed, codec.close()]);
        },
    };
}
