import { createServer, request } from 'node:http';
import type { IncomingMessage, Server } from 'node:http';
import { chmod, mkdtemp, readFile, readdir, rename, rmdir, unlink, writeFile } from 'node:fs/promises';
import { basename, join } from 'node:path';
import { tmpdir } from 'node:os';
import { object } from './gateway.js';
import { Diagnostics } from './diagnostics.js';
import type { Close, PagePath, PageResponses, QuotaResult } from './contracts.js';

type Command = '/quota' | PagePath;
type Result = QuotaResult | PageResponses[PagePath] | ReturnType<Diagnostics['snapshot']>;
type Handle = (body: unknown, path: Command) => Promise<Result>;
const commands: readonly Command[] = ['/quota', '/status', '/refresh', '/edit', '/overview', '/activity', '/diagnostics'];

export function server(authorize: (req: IncomingMessage) => boolean, handle: Handle): Server {
  return createServer(async (req, res) => {
    const send = (status: number, body: unknown): void => {
      res.writeHead(status, { 'content-type': 'application/json', 'cache-control': 'no-store' });
      res.end(JSON.stringify(body));
    };
    try {
      if (!authorize(req)) return send(401, {});
      if (req.url === '/health' && req.method === 'GET') return send(200, { ok: true });
      const path = commands.find(command => command === req.url);
      if (req.method !== 'POST' || !path) return send(404, {});
      let text = '';
      req.setEncoding('utf8');
      for await (const chunk of req) {
        text += String(chunk);
        if (text.length > 65536) return send(413, {});
      }
      const body: unknown = JSON.parse(text);
      send(200, await handle(body, path));
    } catch {
      send(503, { ok: false, error: { message: 'Turngate connector unavailable. Check Plugin options.' } });
    }
  });
}

// This is a private local IPC socket, not a model API listener. No key or IPC token is written.
export async function listen(dir: string, handle: Handle): Promise<Close> {
  if (process.platform === 'win32') throw Error('Turngate connector requires Unix domain sockets');
  const socketDir = await mkdtemp(join(tmpdir(), 'turngate-'));
  await chmod(socketDir, 0o700);
  const socket = join(socketDir, 'ipc');
  const listener = server(() => true, handle);
  // Each OpenCode location has its own plugin lifetime. Closing the most
  // recent one must leave the other locations' Usage listeners discoverable.
  const order = process.hrtime.bigint().toString().padStart(20, '0');
  const entry = join(dir, `bridge-${order}-${basename(socketDir)}.json`);
  const temp = entry + '.tmp';
  try {
    await new Promise<void>((resolve, reject) => listener.once('error', reject).listen(socket, resolve));
    await chmod(socket, 0o600);
    await writeFile(temp, JSON.stringify({ socket }), { mode: 0o600, flag: 'wx' });
    await rename(temp, entry);
  } catch (error) {
    await new Promise<void>(resolve => listener.close(() => resolve()));
    await unlink(temp).catch(() => {});
    await rmdir(socketDir).catch(() => {});
    throw error;
  }
  let closing: Promise<void> | undefined;
  return () => closing ??= (async () => {
    await unlink(entry).catch(() => {});
    await new Promise<void>(resolve => listener.close(() => resolve()));
    await rmdir(socketDir).catch(() => {});
  })();
}

export async function call(dir: string, body: unknown, path: Command = '/quota'): Promise<Result> {
  const entries = (await readdir(dir)).filter(file => /^bridge-\d+-turngate-\w+\.json$/.test(file)).sort().reverse();
  async function read(file: string) {
    const metadata: unknown = JSON.parse(await readFile(join(dir, file), 'utf8'));
    const socket = object(metadata)?.socket;
    if (typeof socket !== 'string') throw Error('Connector unavailable');
    return query(socket, body, path);
  }
  if (path === '/diagnostics') {
    // The workspace that made the failed call may not be the newest one.
    const totals = new Diagnostics();
    let instances = 0;
    for (const result of await Promise.allSettled(entries.map(read))) {
      if (result.status !== 'fulfilled' || !result.value || typeof result.value !== 'object' || !('counters' in result.value)
        || !Array.isArray(result.value.counters)) continue;
      instances++;
      for (const row of result.value.counters.slice(0, 64)) totals.merge(row);
    }
    return totals.report(instances);
  }
  for (const file of entries) {
    try {
      return await read(file);
    } catch (error) {
      // Only a closed or orphaned listener permits trying another location.
      const code = object(error)?.code;
      if (code !== 'ENOENT' && code !== 'ECONNREFUSED') throw error;
    }
  }
  throw Error('Connector unavailable');
}

function query(socket: string, body: unknown, path: Command): Promise<Result> {
  return new Promise((resolve, reject) => {
    const signal = AbortSignal.timeout(path === '/diagnostics' ? 1500 : 12000);
    const req = request({ socketPath: socket, method: 'POST', path, signal }, async res => {
      try {
        let text = '';
        res.setEncoding('utf8');
        for await (const chunk of res) {
          text += String(chunk);
          if (text.length > 1000000) throw Error('Response too large');
        }
        if (res.statusCode !== 200) throw Error('Connector unavailable');
        resolve(JSON.parse(text) as Result);
      } catch (error) { reject(error); }
    });
    req.on('error', reject);
    req.end(JSON.stringify(body));
  });
}
