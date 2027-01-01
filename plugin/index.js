import { isDeepStrictEqual } from 'node:util';
import { randomBytes } from 'node:crypto';
import { watch } from 'node:fs';
import { isAbsolute, join } from 'node:path';
import { mkdir } from 'node:fs/promises';
import { listen } from '../bridge.js';
import { Diagnostics } from '../diagnostics.js';
import { modelLabel } from '../model-label.js';
import { baseURL, gatewayKey, getJSON, object, quotaProvider, vendors } from '../gateway.js';
import { catalog } from '../compat/catalog.js';
import { configuredVariants, openCode, providerID, providerName } from '../compat/opencode.js';
import { usageReader } from '../usage.js';
import { delegation } from './delegation.js';
import { openChamberStateFor } from './scope.js';
import { deviceToken, openTransport, PairingError } from '../transport.js';
import { registerProvider } from './models.js';
import { catalogCache } from './cache.js';
import { edit, load } from './preferences.js';
import { activityProperties, agentActivity, pageProperties, paginate } from './reports.js';
export async function setup(ctx, connectTransport = openTransport) {
    const options = ctx.options ?? {};
    const root = process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR;
    const dir = root && isAbsolute(root) ? join(root, 'guest-data', 'turngate-connector') : undefined;
    if (dir)
        await mkdir(dir, { recursive: true, mode: 0o700 });
    const diagnostics = new Diagnostics(dir);
    let key = gatewayKey(options.apiKey);
    let warning = key ? '' : '请在 Plugin options 中填写 Gateway domain 和 API Key。';
    // A native key connection is persisted by OpenCode; provider settings are
    // public. Bind only this instance's temporary, POST-only loopback credential.
    const variable = `TURNGATE_LOOPBACK_${randomBytes(16).toString('hex')}`;
    const adapterKey = randomBytes(32).toString('hex');
    const controller = new AbortController();
    const { signal } = controller;
    let transport;
    let closeIPC;
    let timer;
    const registrations = [];
    let cleanupPending;
    const cleanup = () => cleanupPending ??= (async () => {
        controller.abort();
        if (process.env[variable] === adapterKey)
            delete process.env[variable];
        if (timer)
            clearTimeout(timer);
        // A plugin list change replaces this instance while a native reader may
        // still be streaming. Retire its port now, without blocking the successor.
        let drained = false;
        const stopped = Promise.allSettled([transport?.close()]).then(([result]) => {
            drained = true;
            diagnostics.add('shutdown', result.status === 'fulfilled' ? 'ok' : 'unavailable');
            return diagnostics.close();
        });
        await Promise.allSettled([closeIPC?.()]);
        await Promise.allSettled(registrations.reverse().map(registration => registration.dispose()));
        // Join idle storage cleanup, but never wait for an active generation.
        if (drained)
            await stopped;
    })();
    const track = (registration) => {
        if (registration)
            registrations.push(registration);
    };
    try {
        // Never use the local default after a failed or incomplete remote configuration.
        if (key && options.gatewayURL === undefined && !options.relayAddress && !options.gatewayCA && !options.gatewayServerName) {
            key = null;
            warning = '请在 Plugin options 中填写 Gateway domain。';
        }
        if (key) {
            try {
                transport = await connectTransport(options, key, adapterKey, undefined, diagnostics, rejected => usage.invalidate(rejected));
                diagnostics.add('setup', String(options.gatewayURL).trim().toLowerCase() === 'local' ? 'local' : 'remote');
            }
            catch (err) {
                if (!(err instanceof PairingError))
                    throw err;
                warning = err.message;
                diagnostics.add('setup', 'invalid');
                key = null;
            }
        }
        else
            diagnostics.add('setup', 'missing');
        if (transport) {
            track(await ctx.shell.hook('create.before', ({ env }) => {
                // Multiple locations can share the same managed OpenCode process.
                for (const name of Object.keys(env))
                    if (/^TURNGATE_LOOPBACK_[0-9a-f]{32}$/.test(name))
                        delete env[name];
            }));
            process.env[variable] = adapterKey;
        }
        const targetURL = transport?.baseURL ?? baseURL;
        const token = key ? deviceToken(key) : null;
        const cache = dir && key && token ? catalogCache(dir, options, key, token) : undefined;
        let current = await cache?.load() ?? catalog([]);
        const usage = usageReader(key, signal, fetch, targetURL, () => current.map(provider => provider.vendor), diagnostics, cache?.scope);
        let cached = current.length > 0;
        if (cached)
            warning = '已显示缓存模型，正在更新…';
        let variants = new Map();
        let rows = [];
        let prefs = new Map();
        let connected = cached;
        let denied = false;
        let retrying = false;
        let retryDelay = 1000;
        let reloadPending = false;
        if (dir)
            prefs = await load(dir);
        track(await ctx.integration.transform(editor => {
            // OpenCode caches integrations separately from provider.reload(). A
            // transiently empty catalog must not remove our local auth method.
            if (!key || denied)
                return;
            editor.method.update({ integrationID: providerID, method: { type: 'env', names: [variable] } });
            editor.update(providerID, item => { item.name = providerName; });
        }));
        track(await ctx.provider.transform(editor => {
            rows = registerProvider(editor, openCode(current, targetURL, editor, variants, ctx.app?.version), prefs, variable, current);
            diagnostics.inventory(rows);
        }));
        track(await ctx.session.hook('retry', event => {
            diagnostics.add('retry', 'disabled');
            event.decision = { retry: false };
        }, { providerID }));
        async function discover() {
            if (!key)
                return current;
            const response = await getJSON('/models', key, signal, fetch, targetURL);
            if (signal.aborted)
                return current;
            retrying = false;
            if ([401, 403].includes(response.status ?? 0)) {
                usage.invalidate(true);
                denied = true;
                cached = false;
                connected = false;
                await cache?.save([]);
                warning = '网关拒绝访问，请检查设备密钥。';
                return [];
            }
            try {
                const next = catalog(response.data?.data, token ?? undefined);
                if (!isDeepStrictEqual(current, next) || !next.length) {
                    await cache?.save(next).catch(() => diagnostics.add('catalog', 'unavailable'));
                }
                cached = false;
                denied = false;
                connected = true;
                const stale = response.data?.stale;
                const failed = vendors.filter(v => Array.isArray(stale) && stale.includes(v));
                for (const vendor of failed)
                    diagnostics.add(vendor, 'fallback');
                diagnostics.add('catalog', 'ok');
                warning = failed.length ? `${failed.map(v => v === 'deepseek' ? 'DeepSeek' : v.toUpperCase()).join('、')} 目录更新失败，沿用已有模型。` : '';
                return next;
            }
            catch {
                if (response.status === undefined || response.status === 0)
                    diagnostics.add('catalog', response.data ? 'invalid' : 'unavailable');
                retrying = (cached || !connected) && (!response.status || response.status >= 500);
                warning = connected ? '刷新失败，保留上次获取的模型。'
                    : retrying ? '暂时无法读取模型，正在自动重试…' : '无法读取模型，请检查网关连接。';
                return current;
            }
        }
        async function update(action, input) {
            if (signal.aborted)
                throw Error('Connector closed');
            const next = action === 'timer' || action === '/refresh' ? await discover() : current;
            const configured = action === 'variants' ? configuredVariants(next, (await ctx.model.list()).data) : variants;
            let saved = prefs;
            if (action === '/edit') {
                const changed = dir && connected && input && !(token && typeof input.name === 'string' && input.name.includes(token))
                    ? await edit(dir, rows, input) : null;
                if (!changed)
                    return { connected, models: rows, error: '请检查模型、名称和上下文上限。' };
                saved = changed;
            }
            else if (dir && action !== '/status' && action !== 'variants')
                saved = await load(dir);
            // Reloading emits model.updated too. Only changes to projected native
            // controls should cause a second pass, never our own published models.
            if (!signal.aborted && ((reloadPending && action !== 'variants')
                || !isDeepStrictEqual(current, next) || !isDeepStrictEqual(prefs, saved)
                || !isDeepStrictEqual(variants, configured))) {
                current = next;
                variants = configured;
                prefs = saved;
                const start = performance.now();
                try {
                    await ctx.provider.reload();
                    reloadPending = false;
                    diagnostics.add('reload', 'ok', 0, performance.now() - start);
                }
                catch (error) {
                    // The transform has new inputs, but OpenCode can still serve the
                    // old registry until a subsequent refresh invalidates its cache.
                    reloadPending = true;
                    diagnostics.add('reload', 'unavailable', 0, performance.now() - start);
                    throw error;
                }
            }
            if (!current.length)
                diagnostics.inventory([]);
            else if (action === 'timer' && rows.length)
                diagnostics.inventory(rows);
            // Resolve the lazy provider transform so the page also sees hidden rows.
            if (connected && action.startsWith('/'))
                await ctx.model.list();
            return { connected, warning, models: connected ? rows : [], ...(retrying && { retrying }) };
        }
        let queue = Promise.resolve();
        function run(action, input) {
            const start = performance.now();
            const task = queue.then(async () => {
                if (action !== 'timer' && action !== '/refresh')
                    return update(action, input);
                clearTimeout(timer);
                try {
                    return await update(action, input);
                }
                finally {
                    if (!signal.aborted) {
                        // Spread workspace retries; never replay generation or retry rejected credentials here.
                        const delay = retrying ? retryDelay + Math.random() * 500 : 60000;
                        retryDelay = retrying ? Math.min(30000, retryDelay * 2) : 1000;
                        timer = setTimeout(() => void run('timer'), delay);
                        timer.unref();
                    }
                }
            });
            queue = task.then(result => {
                if (action === '/edit') {
                    const operation = typeof input?.hidden !== 'boolean' ? 'preferences'
                        : input.id === '*' ? input.hidden ? 'hide_all' : 'show_all' : input.hidden ? 'hide' : 'show';
                    diagnostics.add(operation, result.error ? 'invalid' : 'ok', 0, performance.now() - start, undefined, input?.id);
                }
                else if (action === 'timer' || action === 'sync' || action === 'variants') {
                    diagnostics.add(action, connected ? warning ? 'fallback' : 'ok' : 'unavailable', 0, performance.now() - start);
                }
            }, () => {
                if (!signal.aborted)
                    diagnostics.add(action === '/edit' ? 'preferences' : 'catalog', 'unavailable');
            });
            return task;
        }
        const instance = dir ? openChamberStateFor(dir) : undefined;
        const delegates = delegation(ctx);
        if (key && ctx.tool.hook)
            track(await ctx.tool.hook('execute.before', delegates.before));
        async function queryQuotas(input) {
            if (input?.fresh === true)
                return usage.quotas();
            let timer;
            try {
                return await Promise.race([
                    usage.quotas(true),
                    new Promise(resolve => {
                        timer = setTimeout(() => resolve({ available: false, quotas: [], pending: true }), 1500);
                    }),
                ]);
            }
            finally {
                clearTimeout(timer);
            }
        }
        track(await ctx.tool.transform(editor => {
            function add(name, description, read, properties = {}) {
                editor.add({
                    name, description,
                    options: { codemode: true, pinned: false },
                    input: { type: 'object', properties, additionalProperties: false },
                    async execute(input) {
                        if (!key)
                            return { content: JSON.stringify({ error: 'not_configured' }) };
                        try {
                            if (signal.aborted)
                                throw Error('Closed');
                            return { content: JSON.stringify(await read(object(input))) };
                        }
                        catch {
                            return { content: JSON.stringify({ error: 'unavailable' }) };
                        }
                    },
                });
            }
            add('turngate_refresh_models', 'Refresh this workspace’s Turngate model picker. Returns JSON with connected, models and any cache warning.', () => run('/refresh'));
            add('turngate_get_usage', 'Read both Turngate daily totals and vendor quotas. For totals alone use turngate_get_today_usage. '
                + 'Null today means unavailable; quotaPending means the quota query is still running.', async () => {
                const [daily, plans] = await Promise.all([usage.todayOnly(), queryQuotas()]);
                return { ...daily, quotas: plans.quotas, ...('pending' in plans && { quotaPending: true }) };
            });
            add('turngate_get_today_usage', 'Read today’s Turngate Host call and token totals without querying vendor quotas or modern Host history. '
                + 'Null today means unavailable.', () => usage.todayOnly());
            add('turngate_get_weekly_usage', 'Read seven days of Turngate Host usage by date and vendor: measured tokens and metrics '
                + 'in order [cache hit %, output tokens/sec, peak completions/min, median first-text latency in ms]. Pages are newest first; '
                + 'use page.nextOffset. Use breakdown: "models" for daily cache hit percentages by model. Null items means unavailable.', async (input) => {
                if (input?.breakdown === 'models') {
                    const { rows, coverageGaps, unsaved } = await usage.weeklyModelCache();
                    return { ...paginate(rows, input), coverageGaps, unsaved };
                }
                const { days, unsaved } = await usage.week();
                return { ...paginate(days?.toReversed() ?? null, input), unsaved };
            }, { ...pageProperties, breakdown: { type: 'string', enum: ['vendors', 'models'], default: 'vendors' } });
            add('turngate_get_quotas', 'Read Turngate vendor quotas without loading usage: used percentages, reset times (Unix ms), '
                + 'balances and per-vendor availability. By default, reuse a recent snapshot or wait up to 1.5 seconds; pending means '
                + 'the shared quota read is still running. Pass fresh: true only when a live result is worth waiting for.', queryQuotas, {
                fresh: { type: 'boolean', description: 'Wait for a live quota read instead of using the fast default.' },
            });
            add('turngate_get_daily_activity', 'Read the Turngate daily call calendar (up to 53 weeks, all devices) and today’s totals. '
                + 'Pages are newest first; use page.nextOffset. Days marked unknown are not zero.', async (input) => {
                const { days, summary, ageMs } = await usage.activity(true);
                return { ...paginate(days?.toReversed() ?? null, input), summary, ageMs };
            }, pageProperties);
            add('turngate_get_activity', 'Read seven days of Turngate Agent activity across all devices. Default breakdown is daily coverage; '
                + 'choose tools, models or skills for paginated counts from fully tracked requests. Pages are newest first; use page.nextOffset. '
                + 'Null items means unavailable.', async (input) => agentActivity(await usage.tools(), input), activityProperties);
        }));
        track(await ctx.session.hook('context', event => {
            event.system.push({ type: 'text', text: 'For Turngate, use turngate_refresh_models for the picker, turngate_get_today_usage for today without waiting for vendors, '
                    + 'turngate_get_weekly_usage for seven-day usage, turngate_get_quotas for vendor quotas, '
                    + 'turngate_get_daily_activity for the daily call calendar, or turngate_get_activity for Agent tool and Skill activity. '
                    + 'They return JSON. For history and activity, use page.nextOffset to request another page only if needed. '
                    + 'Use turngate_get_usage only when both today and quotas are needed. In Code Mode search for the unpinned tool by name. '
                    + 'Report stale models, unsaved totals and missing data explicitly; unavailable usage is not zero.' });
            const guidance = key && delegates.context(event.sessionID, event.model);
            if (guidance)
                event.system.push({ type: 'text', text: guidance });
        }));
        async function followEvents() {
            for await (const event of ctx.event.subscribe({ signal, types: [
                    'model.updated', 'session.deleted', 'session.execution.succeeded', 'session.execution.failed', 'session.execution.interrupted',
                ] })) {
                if (signal.aborted)
                    break;
                if (event.type === 'model.updated')
                    await run('variants').catch(() => { }); // Keep the last good catalog on a failed read.
                else
                    delegates.forget(event.data.sessionID);
            }
        }
        if (key)
            void followEvents().catch(() => { }); // The host closes the stream on unload.
        if (dir && instance) {
            const scope = instance.pageScope(cache?.scope);
            closeIPC = await listen(dir, async (input, path) => {
                const body = object(input);
                if (path === '/status' && cached) {
                    await ctx.model.list();
                    if (cached)
                        return { connected, warning, models: rows, retrying: true };
                }
                if (path === '/activity')
                    return { ...await usage.activity(body?.reuse === true), scope };
                if (path === '/week')
                    return { ...await usage.chart(), scope };
                if (path === '/week/vendor')
                    return { report: await usage.dayVendor(body?.date, body?.vendor, body?.hours), scope };
                if (path === '/week/models') {
                    const report = await usage.dayModels(body?.date, body?.vendor);
                    if (report) {
                        const catalog = new Map(rows.filter(row => row.vendor === body?.vendor).map(row => [row.id, row]));
                        for (const item of report.items)
                            item.name = modelLabel(item.id, catalog.get(item.id));
                    }
                    return { report, scope };
                }
                if (path === '/tools')
                    return { ...await usage.tools(), scope };
                if (path === '/quotas') {
                    const { quotas, ageMs } = await usage.quotas(body?.reuse === true);
                    return { quotas, ...(ageMs !== undefined && { ageMs }), scope };
                }
                if (path === '/today')
                    return usage.today();
                if (path !== '/quota')
                    return run(path, body);
                if (body?.v !== 1 || body.method !== 'usage.read' || body.provider !== quotaProvider) {
                    return { ok: false, error: { message: 'Invalid quota request' } };
                }
                return { ok: true, data: await usage.native() };
            });
            // Each workspace has its own catalog. Watch the directory because the
            // settings file is replaced atomically. Periodic discovery also resyncs.
            const watcher = watch(dir, { signal }, (_, name) => {
                if (!name || name === 'models.json')
                    void run('sync');
            });
            watcher.on('error', () => {
                diagnostics.add('preferences', 'unavailable');
                watcher.close();
            });
        }
        if (cached)
            void run('timer');
        else
            await run('timer');
        return cleanup;
    }
    catch {
        diagnostics.add('setup', 'unavailable');
        await cleanup();
        throw Error('Turngate initialization failed. Check Gateway domain and API Key.');
    }
}
export default { id: 'turngate-connector', setup };
