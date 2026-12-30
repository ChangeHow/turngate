import { execFileSync, spawn } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { once } from 'node:events';
import { chmod, copyFile, mkdir, mkdtemp, rename, rm, writeFile } from 'node:fs/promises';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { createInterface } from 'node:readline';
import { setTimeout as delay } from 'node:timers/promises';
import { openTransport } from '../connector/dist/transport.js';

const bin = resolve(import.meta.dirname, '../bin');
const loopback = '127.0.0.1:0';
const secret = () => randomBytes(32).toString('hex');

function identity(dir, role, name = `${role}.test`) {
  const out = join(dir, role);
  execFileSync('sh', [resolve(import.meta.dirname, '../deploy/identity.sh'), name, out], { stdio: 'ignore' });
  return { ca: join(out, 'ca.pem'), cert: join(out, 'server.pem'), key: join(out, 'server.key') };
}

export async function eventually(check, label, timeout = 5000) {
  const end = performance.now() + timeout;
  do {
    const result = await check();
    if (result) return result;
    await delay(20);
  } while (performance.now() < end);
  throw Error(`Timed out waiting for ${label}`);
}

// Only recognize startup events and numeric counters. Never print child logs
// or pass the user's real environment, credentials or proxy settings to Go.
function run(dir, command, args, env) {
  const proc = spawn(resolve(bin, command), args, {
    cwd: dir, env: { ...env, PATH: process.env.PATH }, stdio: ['ignore', 'pipe', 'pipe'],
  });
  const state = { connected: 0, firstHTTP: 0, measuredFallback: 0, upgrades: [], relayEnds: {} };
  // The final diagnostic window is flushed during shutdown. Wait for stdio too.
  const exited = once(proc, 'close').then(([code]) => { state.exited = true; return code; });
  for (const stream of [proc.stdout, proc.stderr]) {
    createInterface({ input: stream }).on('line', line => {
      const addr = '127\\.0\\.0\\.1:\\d+';
      const relay = line.match(new RegExp(`relay listening on (${addr}) (${addr})$`));
      if (relay) [state.control, state.data] = relay.slice(1);
      const host = line.match(new RegExp(`host listening on (${addr})$`));
      if (host) state.host = `http://${host[1]}`;
      const up = line.match(new RegExp(`fixture upstream on (${addr})$`));
      if (up) state.up = `http://${up[1]}`;
      if (line.endsWith('relay connected')) state.connected++;
      const upgrade = line.match(/host upgrade (draining|applied|rejected)\b/);
      if (upgrade) state.upgrades.push(upgrade[1]);
      const worker = line.match(/host upgrade applied worker_pid=(\d+)$/);
      if (worker) state.worker = Number(worker[1]);
      const first = line.match(/event=relay_first_http vendor=- status=0 count=(\d+) /);
      if (first) state.firstHTTP += Number(first[1]);
      const fallback = line.match(/event=completed vendor=gpt status=200 .* via=relay provider=codex .* format=sse_fallback stage=terminal .* measured=(\d+) /);
      if (fallback) state.measuredFallback += Number(fallback[1]);
      const end = line.match(/event=(device_read|host_read|data_closed|control_disconnected) reason=(eof|reset|relay_shutdown|session_closed) count=(\d+) /);
      if (end) {
        const key = end[1] + '/' + end[2];
        state.relayEnds[key] = (state.relayEnds[key] ?? 0) + Number(end[3]);
      }
      if (/^\d+( \d+){4}$/.test(line)) state.metrics = line.split(' ').map(Number);
    });
  }
  return {
    state,
    upgrade() {
      const start = state.upgrades.length;
      proc.kill('SIGUSR1');
      return async (stage) => eventually(() => {
        const events = state.upgrades.slice(start);
        if (events.includes(stage)) return true;
        if (state.exited || events.includes('rejected')) throw Error(`Host exited or rejected upgrade before ${stage}`);
      }, `Host upgrade ${stage}`, 10000);
    },
    reloadAccounts() { proc.kill('SIGUSR2'); },
    async metrics() {
      state.metrics = undefined;
      proc.kill('SIGUSR1');
      const [active, up, down, closed, rttUs] = await eventually(() => state.metrics, 'Relay counters');
      return { active, up, down, closed, rttUs };
    },
    async stop() {
      if (state.exited) return;
      proc.kill('SIGTERM');
      const timer = setTimeout(() => proc.kill('SIGKILL'), 7000);
      try {
        if (await exited !== 0) throw Error(`${command} did not shut down cleanly`);
      } finally { clearTimeout(timer); }
    },
  };
}

export async function cluster({ production = false, via = address => address, models = {}, paired = false, managed = false, history, upgrade = false, onModelEnd } = {}) {
  const dir = await mkdtemp(join(tmpdir(), 'turngate-'));
  let host, relay, transport, control, data;
  const close = async () => {
    try { await transport?.close(); } finally {
      try { await host?.stop(); } finally {
        try { await relay?.stop(); } finally { await rm(dir, { recursive: true, force: true }); }
      }
    }
  };
  try {
    const gateway = identity(dir, 'gateway', paired ? 'host.localhost' : 'gateway.test');
    const outer = identity(dir, 'relay');
    const common = { RELAY_KEY: secret() };
    const ledger = join(dir, 'usage.json');
    if (history) await writeFile(ledger, JSON.stringify(history), { flag: 'wx', mode: 0o600 });
    const report = (...args) => execFileSync(join(bin, 'turngate'), ['usage', ...args], {
      env: { HOME: dir, USAGE_FILE: ledger }, stdio: ['ignore', 'pipe', 'pipe'], encoding: 'utf8',
    });
    const devices = join(dir, 'devices');
    const manage = (...args) => execFileSync(join(bin, 'turngate-host'), args, {
      env: { GATEWAY_KEY_DIR: devices, USAGE_FILE: ledger }, stdio: ['ignore', 'pipe', 'pipe'], encoding: 'utf8',
    }).trim();
    if (paired) {
      await mkdir(devices, { mode: 0o700 });
      await copyFile(gateway.ca, join(devices, 'host-ca.pem'));
    }
    const key = paired ? manage('keys', 'issue', 'Laptop') : secret();
    const startRelay = async () => {
      relay = run(dir, 'turngate-relay', [], {
        ...common, RELAY_CERT: outer.cert, RELAY_KEY_FILE: outer.key,
        RELAY_CONTROL_ADDR: control ?? loopback, RELAY_DATA_ADDR: data ?? loopback,
      });
      if (!control) {
        await eventually(() => relay.state.data, 'Relay listeners');
        ({ control, data } = relay.state);
      }
    };
    const command = production ? 'turngate-host' : 'fixture-host';
    const installed = join(dir, 'bin', 'turngate-host');
    if (upgrade) {
      await mkdir(join(dir, 'bin'), { mode: 0o700 });
      await copyFile(join(bin, command), installed);
      await chmod(installed, 0o700);
    }
    const startHost = async (keys = [key]) => {
      host = run(dir, upgrade ? installed : command,
        production ? [] : ['-test.run=^TestFixtureHost$', '-test.timeout=0'], {
          ...common, RELAY_HOST: controlEndpoint, RELAY_CA: outer.ca, RELAY_SERVER_NAME: 'relay.test',
          ...(paired ? { GATEWAY_KEY_DIR: devices } : { GATEWAY_KEYS: keys.join(',') }),
          GATEWAY_CERT: gateway.cert, GATEWAY_KEY_FILE: gateway.key,
          GATEWAY_ADDR: loopback, USAGE_FILE: ledger,
          ...(production ? { DEEPSEEK_MODELS: 'smoke', DEEPSEEK_API_KEY: secret() } : {
            TURNGATE_FIXTURE: '1', TURNGATE_MANAGED: managed ? String(managed) : '',
            GPT_MODELS: models.gpt, GLM_MODELS: models.glm, DEEPSEEK_MODELS: models.deepseek,
          }),
        });
      await eventually(() => host.state.host && host.state.connected && (production || host.state.up), 'Host registration');
    };
    await startRelay();
    const controlEndpoint = await via(control);
    const dataEndpoint = await via(data);
    await startHost();
    const options = paired ? { gatewayURL: dataEndpoint.replace(/^127\.0\.0\.1:/, 'localhost:') }
      : { relayAddress: dataEndpoint, gatewayServerName: 'gateway.test', gatewayCA: gateway.ca };
    transport = await openTransport(options, key, undefined, undefined, undefined, onModelEnd);
    return {
      dir, installed, key, ledger, options, manage, report, relayCA: outer.ca, baseURL: transport.baseURL,
      get local() { return host.state.host; },
      get upstream() { return host.state.up; },
      get workerPID() { return host.state.worker; },
      get stopped() { return host.state.exited; },
      metrics: () => relay.metrics(),
      reloadAccounts: () => host.reloadAccounts(),
      async upgrade({ invalid = false } = {}) {
        if (!upgrade) throw Error('Host upgrade requires a private installation');
        const path = installed + '.staging';
        if (invalid) await writeFile(path, '#!/bin/sh\nexit 1\n', { flag: 'wx' });
        else await copyFile(join(bin, command), path);
        await chmod(path, 0o700);
        await rename(path, installed + '.next');
        return host.upgrade();
      },
      async pauseRelay() {
        const before = host.state.connected;
        await relay.stop();
        return async () => {
          await startRelay();
          await eventually(() => host.state.connected > before, 'Host reconnect', 9000);
        };
      },
      async restartRelay() {
        const { relayEnds } = relay.state;
        const resume = await this.pauseRelay();
        await resume();
        return relayEnds;
      },
      async restartHost(keys) {
        await host.stop();
        const { firstHTTP, measuredFallback } = host.state;
        await startHost(keys);
        return { firstHTTP, measuredFallback };
      },
      close,
    };
  } catch (error) {
    await close();
    throw error;
  }
}

export function get(baseURL, path, key) {
  return fetch(baseURL + path, {
    headers: { authorization: `Bearer ${key}` }, redirect: 'error', signal: AbortSignal.timeout(8000),
  });
}

export async function json(baseURL, path, key) {
  const res = await get(baseURL, path, key);
  if (res.status !== 200) throw Error(`${path} returned HTTP ${res.status}`);
  return res.json();
}

export function total(days, vendor) {
  const sum = { Calls: 0, Measured: 0, Failures: 0, Interrupted: 0, Input: 0, Output: 0, Cached: 0, Bytes: 0 };
  for (const day of Object.values(days)) {
    for (const field in sum) sum[field] += day[vendor]?.[field] ?? 0;
  }
  return sum;
}
