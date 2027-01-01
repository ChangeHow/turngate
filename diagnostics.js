import { randomBytes } from 'node:crypto';
import { closeSync, constants, fstatSync, openSync } from 'node:fs';
import { mkdir, open, readFile, unlink } from 'node:fs/promises';
import { isAbsolute, join } from 'node:path';
import { DatabaseSync } from 'node:sqlite';
import { Worker } from 'node:worker_threads';
import { responseSpeeds } from './compat/opencode.js';
// Only minute aggregates cross the storage boundary. There is deliberately
// no general-purpose message, header, URL, alias, error or request field.
const scopes = ['setup', 'shutdown', 'drain', 'loopback', 'models', 'catalog', 'inventory', 'responses', 'chat',
    'quota', 'usage', 'gpt', 'glm', 'deepseek', 'preferences', 'compression', 'timer', 'sync', 'variants',
    'reload', 'retry', 'hide', 'show', 'hide_all', 'show_all', 'edit', 'status', 'refresh', 'activity',
    'today', 'quotas', 'native', 'export', 'storage'];
const outcomes = ['local', 'remote', 'missing', 'invalid', 'unavailable', 'unsupported', 'unsaved', 'partial', 'ok', 'http',
    'dns', 'tls', 'refused', 'reset', 'network', 'timeout', 'cancelled', 'client_closed', 'interrupted', 'fallback', 'disabled',
    'gzip', 'zstd', 'identity', 'dropped', 'draining'];
const minute = 60_000;
const retention = 72 * 60 * minute;
export function networkFailure(code) {
    if (typeof code !== 'string')
        return 'network';
    if (code === 'ENOTFOUND' || code === 'EAI_AGAIN')
        return 'dns';
    if (/^(?:ERR_TLS_|ERR_SSL_|CERT_|ERR_OSSL_|UNABLE_TO_|DEPTH_ZERO_|SELF_SIGNED_)/.test(code))
        return 'tls';
    if (code === 'ECONNREFUSED')
        return 'refused';
    if (code === 'ECONNRESET' || code === 'EPIPE')
        return 'reset';
    if (code === 'ETIMEDOUT')
        return 'timeout';
    return 'network';
}
// A familiar prefix alone does not make a private deployment name public.
// Keep only standard version numbers, release suffixes and snapshot dates.
function publicID(id) {
    return /^(?:gpt-\d{1,2}(?:\.\d{1,2}|o)?|o\d{1,2})(?:-(?:astra|terra|luna|sol|mini|nano|pro|codex|spark|max|chat|latest|preview|turbo)){0,3}(?:-\d{4}-\d{2}-\d{2})?(?:-fast|-ultrafast)?$/.test(id)
        || /^glm-\d{1,2}(?:\.\d{1,2})?(?:-(?:flash|air|plus|x|lite)){0,2}$/.test(id)
        || /^deepseek-(?:v\d{1,2}(?:\.\d{1,2})?(?:-(?:flash|pro))?|flash|chat|reasoner|coder|pro)(?:-\d{4})?$/.test(id);
}
function format(row) {
    const { last, instance, scope, outcome, status, count, total, peak, headers, headerTime, headerPeak, models } = row;
    const number = (n) => typeof n === 'number' && Number.isSafeInteger(n) && n >= 0;
    if (!number(last) || last > 8.64e15 || typeof instance !== 'string' || !/^[a-f0-9]{12}$/.test(instance) ||
        !scopes.includes(scope) || !outcomes.includes(outcome) || !number(status) || status > 599 ||
        !number(count) || !count || !number(total) || !number(peak) || !number(headers) || !number(headerTime) ||
        !number(headerPeak) || typeof models !== 'string')
        return '';
    const ids = models ? models.split(',') : [];
    if (ids.some(value => !publicID(value.replace(/^~/, '')) && !/^~?custom$/.test(value)))
        return '';
    return `${new Date(last).toISOString()} instance=${instance} operation=${scope} result=${outcome}` +
        `${status ? ` http=${status}` : ''} count=${count} avg_ms=${Math.round(total / count)} max_ms=${peak}` +
        (headers ? ` headers_avg_ms=${Math.round(headerTime / headers)} headers_max_ms=${headerPeak}` : '') +
        (scope === 'inventory' ? ` visible=${ids.filter(id => !id.startsWith('~')).length}/${ids.length} models=${models || '-'}`
            : ids.length === 1 ? ` model=${models}` : '') + '\n';
}
const writers = new Map();
// One worker per private directory, shared by workspaces. Only one batch can
// be in flight. No request waits for storage, even when SQLite is locked.
class Writer {
    dir;
    users = 0;
    worker;
    timer;
    rows = [];
    dropped = 0;
    scheduled;
    tail = Promise.resolve();
    reply;
    failed = false;
    constructor(dir) {
        this.dir = dir;
        this.worker = new Worker(new URL('./diagnostics-worker.js', import.meta.url), {
            workerData: { dir, now: Date.now() }, env: {}, execArgv: [],
        });
        const stop = () => {
            this.failed = true;
            clearInterval(this.timer);
            this.reply?.();
        };
        this.worker.on('message', (result) => this.reply?.(result));
        this.worker.on('error', stop);
        this.worker.on('exit', stop);
        this.worker.unref();
        this.timer = setInterval(() => void this.send('prune'), minute).unref();
    }
    send(op, home) {
        const result = this.tail.then(async () => {
            if (this.failed)
                return;
            const rows = this.rows;
            this.rows = [];
            const first = rows[0];
            if (first && this.dropped) {
                rows.push([first[0], first[1], 'storage', 'dropped', 0, '', first[6], this.dropped, 0, 0, 0, 0, 0]);
                this.dropped = 0;
            }
            this.worker.ref();
            const response = await new Promise(resolve => {
                this.reply = resolve;
                try {
                    this.worker.postMessage({ op, rows, home, now: Date.now() });
                }
                catch {
                    resolve(undefined);
                }
            });
            this.reply = undefined;
            this.worker.unref();
            if (!response?.saved)
                for (const row of rows)
                    this.dropped += row[7];
            return response?.file;
        });
        this.tail = result.then(() => { });
        return result;
    }
    add(row) {
        if (this.failed)
            return false;
        if (this.rows.length >= 1024) {
            this.dropped++;
            return false;
        }
        this.rows.push(row);
        this.scheduled ??= setImmediate(async () => {
            // Keep a single scheduled flush while the preceding write is pending.
            await this.tail;
            this.scheduled = undefined;
            if (this.rows.length && this.users)
                void this.send('write');
        });
        return true;
    }
    async export(home) {
        const file = await this.send('export', home);
        if (!file)
            throw Error('Log storage unavailable');
        return { file };
    }
    async release() {
        if (--this.users) {
            await this.send('write');
            return;
        }
        writers.delete(this.dir);
        clearInterval(this.timer);
        clearImmediate(this.scheduled);
        await this.send('close');
        await this.worker.terminate();
    }
}
export class Diagnostics {
    instance = randomBytes(6).toString('hex');
    publicModels = new Set();
    lastInventory = '';
    inventoryAt = 0;
    writer;
    constructor(dir) {
        if (!dir || !isAbsolute(dir))
            return;
        try {
            this.writer = writers.get(dir) ?? new Writer(dir);
            writers.set(dir, this.writer);
            this.writer.users++;
        }
        catch { /* Diagnostics are optional. */ }
    }
    add(scope, outcome, status = 0, elapsed = 0, headers, model, tier) {
        let id = typeof model === 'string' && this.publicModels.has(model) ? model : '';
        const speed = (scope === 'responses' || scope === 'drain') && id && responseSpeeds.find(s => s.tier === tier);
        if (speed && this.publicModels.has(id + speed.suffix))
            id += speed.suffix;
        this.record(scope, outcome, status, elapsed, headers, id);
    }
    inventory(rows) {
        this.publicModels.clear();
        const models = rows.map(({ id, hidden }) => {
            if (publicID(id))
                this.publicModels.add(id);
            return (hidden ? '~' : '') + (this.publicModels.has(id) ? id : 'custom');
        }).join(',');
        const now = Date.now();
        if (this.inventoryAt && models === this.lastInventory && now - this.inventoryAt < 60 * minute)
            return;
        if (this.record('inventory', models ? 'ok' : 'missing', 0, 0, undefined, models)) {
            this.lastInventory = models;
            this.inventoryAt = now;
        }
    }
    record(scope, outcome, status, elapsed, headers, models) {
        if (!this.writer || !scopes.includes(scope) || !outcomes.includes(outcome) ||
            !Number.isInteger(status) || status < 0 || status > 599 || !Number.isFinite(elapsed) ||
            (headers !== undefined && !Number.isFinite(headers)))
            return false;
        const now = Date.now(), bucket = Math.floor(now / minute) * minute;
        const ms = Math.max(0, Math.round(elapsed)), head = Math.max(0, Math.round(headers ?? 0));
        return this.writer.add([bucket, this.instance, scope, outcome, status, models, now, 1, ms, ms, Number(headers !== undefined), head, head]);
    }
    async export(home) {
        if (!home || !isAbsolute(home) || !this.writer)
            throw Error('Log storage unavailable');
        return this.writer.export(home);
    }
    async close() {
        const writer = this.writer;
        delete this.writer;
        await writer?.release();
    }
}
// Constructed only in diagnostics-worker. SQLite and export never run on the
// transport's event loop.
export class LogStore {
    db;
    insert;
    constructor(dir, now) {
        if (!dir || !isAbsolute(dir))
            return;
        try {
            const path = join(dir, 'runtime.sqlite');
            const fd = openSync(path, constants.O_CREAT | constants.O_RDWR | constants.O_NOFOLLOW, 0o600);
            try {
                const info = fstatSync(fd);
                if (!info.isFile() || info.nlink !== 1 || (info.mode & 0o077) !== 0)
                    return;
            }
            finally {
                closeSync(fd);
            }
            const db = this.db = new DatabaseSync(path);
            db.exec(`PRAGMA busy_timeout=100;
        PRAGMA journal_mode=WAL;
        PRAGMA synchronous=NORMAL;
        PRAGMA secure_delete=ON;
        CREATE TABLE IF NOT EXISTS runtime (
          bucket INTEGER, instance TEXT, scope TEXT, outcome TEXT, status INTEGER, models TEXT,
          last INTEGER, count INTEGER, total INTEGER, peak INTEGER,
          headers INTEGER, headerTime INTEGER, headerPeak INTEGER,
          PRIMARY KEY(bucket, instance, scope, outcome, status, models)
        ) WITHOUT ROWID`);
            this.insert = db.prepare(`INSERT INTO runtime VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT DO UPDATE SET last=excluded.last, count=count+excluded.count,
          total=total+excluded.total, peak=max(peak,excluded.peak), headers=headers+excluded.headers,
          headerTime=headerTime+excluded.headerTime, headerPeak=max(headerPeak,excluded.headerPeak)`);
            this.prune(now);
        }
        catch {
            // A read-only or full disk must never prevent pairing or generation.
            this.close();
        }
    }
    prune(now) {
        const removed = this.db?.prepare('DELETE FROM runtime WHERE bucket < ?').run(now - retention);
        if (removed?.changes)
            this.db?.exec('PRAGMA wal_checkpoint(TRUNCATE)');
    }
    write(rows) {
        if (!this.db || !this.insert)
            throw Error('Log storage unavailable');
        if (!rows.length)
            return;
        this.db.exec('BEGIN IMMEDIATE');
        try {
            for (const row of rows)
                this.insert.run(...row);
            this.db.exec('COMMIT');
        }
        catch (error) {
            this.db.exec('ROLLBACK');
            throw error;
        }
    }
    async export(home, now) {
        if (!home || !isAbsolute(home) || !this.db || !this.insert)
            throw Error('Log storage unavailable');
        this.prune(now);
        const folder = join(home, 'Downloads');
        await mkdir(folder, { recursive: true, mode: 0o700 });
        const stamp = new Date(now).toISOString();
        const file = join(folder, `Turngate-${stamp.replace(/[:.]/g, '-')}-${randomBytes(4).toString('hex')}.log`);
        const { version } = JSON.parse(await readFile(new URL('./package.json', import.meta.url), 'utf8'));
        const output = await open(file, 'wx', 0o600);
        try {
            let text = `Turngate Connector v${version} · ${process.platform}/${process.arch} · Node ${process.version}\n` +
                `UTC ${new Date(now - retention).toISOString()} .. ${stamp} · 72h · one-minute aggregates, last observation shown\n` +
                'headers_ms: time until response headers; ~: hidden model; custom: private model ID omitted\n' +
                'client_closed: reader closed before HTTP EOF, possibly after the final stream event\n' +
                'drain: subset of model calls still active at plugin shutdown; do not add to responses/chat\n';
            const rows = this.db.prepare('SELECT * FROM runtime WHERE bucket >= ? AND last <= ? ORDER BY bucket,last,instance,scope');
            for (const row of rows.iterate(now - retention, now)) {
                text += format(row);
                if (text.length >= 64 * 1024) {
                    await output.writeFile(text);
                    text = '';
                }
            }
            await output.writeFile(text);
            await output.close();
            return { file };
        }
        catch (error) {
            await output.close().catch(() => { });
            await unlink(file).catch(() => { });
            throw error;
        }
    }
    close() {
        try {
            this.db?.close();
        }
        catch { /* Logging is best-effort at shutdown. */ }
        delete this.db;
        delete this.insert;
    }
}
