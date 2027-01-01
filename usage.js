import { baseURL, getJSON, object, vendors } from './gateway.js';
const labels = { gpt: 'GPT', glm: 'GLM', deepseek: 'DeepSeek' };
const maxWindows = 32;
const count = (n) => typeof n === 'number' && Number.isSafeInteger(n) && n >= 0;
const percent = (n) => typeof n === 'number' && Number.isFinite(n) && n >= 0 && n <= 100;
const safeName = (name) => typeof name === 'string' && name.length > 0 && name.length <= 128
    && !/[\x00-\x1f\x7f]/.test(name);
function quotaWindows(vendor, value, limit = maxWindows - 3) {
    const quota = object(value);
    const windows = {};
    if (quota?.status !== 'ok' || !Array.isArray(quota.windows))
        return windows;
    let size = 0;
    for (const value of quota.windows) {
        const span = object(value);
        if (!span || !safeName(span.name) || (vendor === 'glm' && span.name === 'MCP'))
            continue;
        // Prefix quota names so they cannot collide with the three daily usage rows.
        const id = `quota_${span.name}`.slice(0, 128);
        const window = { usedPercent: percent(span.usedPercent) ? span.usedPercent : null };
        if (typeof span.balance === 'string' && /^-?\d{1,18}(?:\.\d{1,18})?$/.test(span.balance)) {
            window.valueLabel = `${span.balance} ${span.name}`.slice(0, 128);
        }
        if (window.usedPercent === null && !window.valueLabel)
            continue;
        if (count(span.resetAt) && span.resetAt <= 8.64e15)
            window.resetAt = span.resetAt;
        if (!Object.hasOwn(windows, id))
            size++;
        windows[id] = window;
        if (size === limit)
            break;
    }
    return windows;
}
const fields = ['Calls', 'Failures', 'Measured', 'Input', 'Output', 'Cached', 'Bytes'];
function counts(value) {
    return fields.every(field => count(value[field])) &&
        (value.Interrupted === undefined || count(value.Interrupted));
}
function ledger(data) {
    const today = data?.today;
    const days = object(data?.days);
    if (!days || typeof today !== 'string' || !/^\d{4}-\d{2}-\d{2}$/.test(today))
        return;
    const end = Date.parse(`${today}T00:00:00Z`);
    if (!Number.isFinite(end) || new Date(end).toISOString().slice(0, 10) !== today)
        return;
    return { today, end, days };
}
function totals(day) {
    const rows = day === undefined ? {} : object(day);
    if (!rows)
        return null;
    const total = { Calls: 0, Failures: 0, Interrupted: 0, Measured: 0, Input: 0, Output: 0, Cached: 0 };
    for (const value of Object.values(rows)) {
        const row = object(value);
        if (!row || !counts(row))
            return null;
        for (const key of ['Calls', 'Failures', 'Measured', 'Input', 'Output', 'Cached'])
            total[key] += row[key];
        if (count(row.Interrupted))
            total.Interrupted += row.Interrupted;
    }
    return Object.values(total).every(count) ? total : null;
}
// The calendar starts on Sunday and uses the Host's date even across zones.
export function activity(data) {
    const day = ledger(data);
    if (!day)
        return { days: null };
    const length = 52 * 7 + new Date(day.end).getUTCDay() + 1;
    const first = Object.keys(day.days).filter(date => /^\d{4}-\d{2}-\d{2}$/.test(date)).sort()[0] ?? day.today;
    const days = Array.from({ length }, (_, index) => {
        const date = new Date(day.end - (length - 1 - index) * 86_400_000).toISOString().slice(0, 10);
        const sum = date < first && date !== day.today ? null : totals(day.days[date]);
        return { date, known: !!sum, value: sum?.Calls ?? 0,
            tokens: sum && (sum.Measured || !sum.Calls) ? sum.Input + sum.Output : null,
            ...(sum && sum.Measured > 0 && sum.Measured < sum.Calls ? { measured: sum.Measured } : {}) };
    });
    return { days };
}
function today(data) {
    const day = ledger(data);
    return { today: day ? totals(day.days[day.today]) : null, unsaved: data?.unsaved === true };
}
function quotas({ data }, known) {
    const quotas = [];
    for (const vendor of vendors) {
        if (data ? !Object.hasOwn(data, vendor) : !known.includes(vendor))
            continue;
        const windows = quotaWindows(vendor, data?.[vendor], maxWindows);
        quotas.push({
            label: labels[vendor], windows,
            status: Object.keys(windows).length ? 'ok' : object(data?.[vendor])?.status === 'unsupported' ? 'unsupported' : 'unavailable',
        });
    }
    return { quotas };
}
function project(key, quota, daily, known) {
    const result = {};
    const day = ledger(daily.data);
    if (!key) {
        for (const vendor of vendors)
            result[vendor] = {
                ok: false, configured: false, error: 'Set Gateway domain and API Key in Plugin options.', usage: null,
            };
        return result;
    }
    const rows = day && (day.days[day.today] === undefined ? {} : object(day.days[day.today]));
    const rejected = [quota.status, daily.status].some(status => status === 401 || status === 403);
    for (const vendor of vendors) {
        const windows = quotaWindows(vendor, quota.data?.[vendor]);
        const q = object(quota.data?.[vendor]);
        // Host includes every configured vendor, including unavailable plans.
        // When that endpoint fails, retain the last model inventory and usage.
        const configured = quota.data ? Object.hasOwn(quota.data, vendor) : known.includes(vendor) || !!rows?.[vendor];
        const notices = [];
        if (!Object.keys(windows).length)
            notices.push(q?.status === 'unsupported' ? 'Quota unsupported' : 'Quota unavailable');
        const stats = object(rows?.[vendor]);
        if (rows && (rows[vendor] === undefined || (stats && counts(stats)))) {
            const s = stats && counts(stats) ? stats : { Calls: 0, Failures: 0, Measured: 0, Input: 0, Output: 0, Cached: 0 };
            const interrupted = 'Interrupted' in s && count(s.Interrupted) && s.Interrupted > 0 ? ` (${s.Interrupted} interrupted)` : '';
            windows.today = { usedPercent: null, valueLabel: `${s.Calls} calls · ${s.Failures} failed${interrupted}`,
                value: { kind: 'requests', count: s.Calls } };
            windows.tokens = { usedPercent: null, valueLabel: `In ${s.Input} · Out ${s.Output} · Cached ${s.Cached}` };
            windows.measured = { usedPercent: null, valueLabel: `${s.Measured}/${s.Calls} calls with token usage` };
        }
        else
            notices.push('Today usage unavailable');
        if (rejected)
            notices.push('Gateway key rejected');
        const ok = Object.keys(windows).length > 0;
        result[vendor] = { ok, configured, planLabel: notices.join(' · ') || null,
            ...(ok ? {} : { error: notices.join(' · ') }), usage: ok ? { windows } : null };
    }
    return result;
}
// Separate digit groups with narrow non-breaking spaces. OpenChamber compacts
// comma-grouped and ungrouped numbers; keep every digit and trailing zero.
function balance(label, currency) {
    const [units, fraction] = label.split(' ', 1)[0].split('.');
    const whole = units.replace(/\B(?=(\d{3})+(?!\d))/g, '\u202f');
    const amount = fraction === undefined ? whole : `${whole}.${fraction.replace(/\d{3}(?=\d)/g, '$&\u202f')}`;
    return currency === 'CNY' ? `¥${amount}` : `${amount} ${currency}`.slice(0, 128);
}
function native(quota, paired) {
    // No OpenCode credential is required. Reporting "not configured" would
    // send users to the Providers screen instead of the extension's options.
    if (!quota.data) {
        const rejected = quota.status === 401 || quota.status === 403;
        return {
            ok: false, configured: true, usage: null,
            error: rejected ? 'Gateway key rejected' :
                paired ? 'Gateway quota unavailable.' : 'Set Gateway domain and API Key in Plugin options.',
        };
    }
    const rows = ['glm', 'gpt', 'deepseek'].map(vendor => {
        const brand = labels[vendor];
        // A native card has no daily rows. Read one extra window to detect overflow.
        const windows = quotaWindows(vendor, quota.data?.[vendor], maxWindows + 1);
        return Object.entries(windows).map(([key, window]) => {
            const name = key.slice('quota_'.length);
            if (window.valueLabel)
                window.valueLabel = balance(window.valueLabel, name);
            if (name === '5h')
                window.windowSeconds = 18000;
            if (name === 'weekly')
                window.windowSeconds = 604800;
            const label = name === 'CNY' ? brand : `${brand} · ${name === 'weekly' ? '每周' : name}`;
            return [label.slice(0, 128), window];
        });
    });
    // Keep each vendor together, reserving at least one slot per later plan.
    let free = maxWindows;
    const windows = {};
    for (const [index, row] of rows.entries()) {
        const reserve = rows.slice(index + 1).filter(group => group.length).length;
        for (const [label, value] of row.slice(0, free - reserve)) {
            windows[label] = value;
            free--;
        }
    }
    // An authoritative empty snapshot clears any previous quota reading.
    return {
        ok: true, configured: true, usage: { windows },
        planLabel: rows.flat().length > maxWindows ? `Showing ${maxWindows} quota windows` : null,
    };
}
export function toolReport(data) {
    const missing = { tools: null, unsaved: false };
    if (!Array.isArray(data?.tools) || data.tools.length !== 7 || typeof data.unsaved !== 'boolean')
        return missing;
    const tools = [];
    let previous;
    for (const item of data.tools) {
        const row = object(item);
        if (!row || typeof row.date !== 'string' || !/^\d{4}-\d\d-\d\d$/.test(row.date))
            return missing;
        const day = Date.parse(row.date);
        if (!Number.isFinite(day) || new Date(day).toISOString().slice(0, 10) !== row.date ||
            (previous !== undefined && day !== previous + 86400000))
            return missing;
        previous = day;
        const fields = ['requests', 'complete', 'partial', 'unavailable', 'unsupported', 'pending', 'untracked', 'withTools', 'multiple'];
        const counts = {};
        for (const k of fields) {
            const value = row[k];
            if (!count(value))
                return missing;
            counts[k] = value;
        }
        const { requests, complete, partial, unavailable, unsupported, pending, untracked, withTools, multiple } = counts;
        if (requests !== complete + partial + unavailable + unsupported + pending + untracked ||
            multiple > withTools || withTools > complete)
            return missing;
        const calls = object(row.calls), models = object(row.models);
        const valid = (r) => !!r &&
            Object.entries(r).every(([name, n]) => /^[\w./:-]{1,128}$/.test(name) && count(n) && n > 0);
        if (!valid(calls) || !valid(models))
            return missing;
        const sum = (r) => Object.values(r).reduce((a, b) => a + b, 0);
        const total = sum(calls);
        if (!count(total) || total !== sum(models) || total < withTools + multiple || (!withTools && total))
            return missing;
        const result = { date: row.date, ...counts, calls, models };
        if (row.skills !== undefined) {
            const skills = object(row.skills);
            if (!valid(skills) || Object.keys(skills).length > 512 ||
                Object.keys(skills).some(name => !/^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$/.test(name)) ||
                sum(skills) > (calls.skill ?? 0))
                return missing;
            result.skills = skills;
        }
        if (row.skillNamesRecorded !== undefined) {
            const recorded = row.skillNamesRecorded;
            if (!count(recorded) || recorded < sum(result.skills ?? {}) || recorded > (calls.skill ?? 0))
                return missing;
            result.skillNamesRecorded = recorded;
        }
        tools.push(result);
    }
    return { tools, unsaved: data.unsaved };
}
function week(data) {
    const day = ledger(data);
    const missing = { days: null, unsaved: false };
    if (!day)
        return missing;
    const days = [];
    for (let i = 6; i >= 0; i--) {
        const date = new Date(day.end - i * 86400000).toISOString().slice(0, 10);
        const values = object(day.days[date]);
        if (!values)
            return missing;
        const samples = {};
        for (const vendor of vendors) {
            if (!Object.hasOwn(values, vendor))
                continue;
            const r = object(values[vendor]);
            if (!r || !counts(r))
                return missing;
            const metric = (v) => typeof v === 'number' && Number.isFinite(v) && v >= 0 ? v : null;
            samples[vendor] = {
                tokens: r.Measured ? r.Input + r.Output : null,
                metrics: [r.Input ? 100 * r.Cached / r.Input : null, metric(r.TPS), metric(r.QPM), metric(r.TTFT)],
            };
        }
        days.push({ date, vendors: samples });
    }
    return { days, unsaved: data?.unsaved === true };
}
function weekChart(data) {
    const report = ledger(data);
    const missing = { days: null, unsaved: false, separate: true };
    if (!report)
        return missing;
    const days = [];
    for (let i = 6; i >= 0; i--) {
        const date = new Date(report.end - i * 86_400_000).toISOString().slice(0, 10);
        const values = object(report.days[date]);
        if (!values)
            return missing;
        const samples = {};
        for (const vendor of vendors) {
            if (!Object.hasOwn(values, vendor))
                continue;
            const tokens = values[vendor];
            if (tokens !== null && !count(tokens))
                return missing;
            samples[vendor] = { tokens, metrics: [] };
        }
        days.push({ date, vendors: samples });
    }
    return { days, unsaved: data?.unsaved === true, separate: true };
}
function metrics(value) {
    if (!Array.isArray(value) || value.length !== 4)
        return;
    const fields = value;
    if (fields.every((n) => n === null || (typeof n === 'number' && Number.isFinite(n) && n >= 0)))
        return fields;
}
function vendorReport(data, hours) {
    if (!data || (data.tokens !== null && !count(data.tokens)) ||
        (data.medianQPM !== null && (typeof data.medianQPM !== 'number' || !Number.isFinite(data.medianQPM) || data.medianQPM < 0)) ||
        !Array.isArray(data.buckets) || data.buckets.length !== hours * 4)
        return null;
    const totals = metrics(data.metrics);
    if (!totals)
        return null;
    const buckets = [];
    let last;
    for (const value of data.buckets) {
        const row = object(value);
        if (typeof row?.start !== 'string' || typeof row.end !== 'string')
            return null;
        const start = Date.parse(row.start);
        const end = Date.parse(row.end);
        const fields = metrics(row.metrics);
        if (end - start !== 900_000 || (last !== undefined && last !== start) || !fields)
            return null;
        last = end;
        buckets.push({ start: row.start, end: row.end, metrics: fields });
    }
    return { tokens: data.tokens, metrics: totals, medianQPM: data.medianQPM, buckets, unsaved: data.unsaved === true };
}
function modelReport(data) {
    if (!data || !Array.isArray(data.items) || (data.unattributed !== null && !count(data.unattributed)))
        return null;
    const items = [];
    for (const value of data.items) {
        const row = object(value);
        const values = metrics(row?.metrics);
        if (typeof row?.id !== 'string' || !/^[\w./:-]{1,128}$/.test(row.id) || !count(row.tokens) || row.tokens === 0 || !values)
            return null;
        items.push({ id: row.id, tokens: row.tokens, metrics: values });
    }
    items.sort((a, b) => b.tokens - a.tokens || a.id.localeCompare(b.id));
    return { items, unattributed: data.unattributed, unsaved: data.unsaved === true };
}
function reportQuery(date, vendor) {
    if (typeof date === 'string' && /^\d{4}-\d{2}-\d{2}$/.test(date) &&
        vendors.some(known => known === vendor))
        return `date=${date}&vendor=${String(vendor)}`;
}
function weeklyModelCache(data) {
    const report = ledger(data);
    const unsaved = data?.unsaved === true;
    if (!report || data?.modelCache !== true)
        return { rows: null, coverageGaps: [], unsaved };
    const rows = [];
    const coverageGaps = [];
    for (const [date, value] of Object.entries(report.days).sort(([a], [b]) => b.localeCompare(a))) {
        const day = object(value);
        for (const vendor of vendors) {
            if (!day || !Object.hasOwn(day, vendor))
                continue;
            const cache = object(object(day[vendor])?.modelCache);
            const models = object(cache?.models);
            const gap = cache?.unattributedInputTokens;
            if (!count(gap)) {
                coverageGaps.push({ date, vendor, unattributedInputTokens: null });
                continue;
            }
            if (gap > 0)
                coverageGaps.push({ date, vendor, unattributedInputTokens: gap });
            for (const [model, value] of Object.entries(models ?? {}).sort(([a], [b]) => a.localeCompare(b))) {
                const inputTokens = object(value)?.inputTokens;
                const cachedTokens = object(value)?.cachedTokens;
                if (!/^[\w./:-]{1,128}$/.test(model) || !count(inputTokens) || !count(cachedTokens) || cachedTokens > inputTokens)
                    continue;
                rows.push({ date, vendor, model, inputTokens, cachedTokens,
                    cacheHitPercent: inputTokens ? 100 * cachedTokens / inputTokens : null });
            }
        }
    }
    return { rows, coverageGaps, unsaved };
}
// OpenCode loads a separate module graph per workspace in the same runtime.
// Only share invalidations across those copies, never credentials or data.
const registry = Symbol.for('cc.changehow.turngate.usage.v1');
const readers = globalThis[registry] ??= new Set();
export function usageReader(key, signal = new AbortController().signal, fetchImpl = fetch, targetURL = baseURL, known = () => [], diagnostics, scope) {
    const pending = new Map();
    const history = new Map();
    let modelCacheSupported;
    let revision = 0;
    function discard(rejected) {
        revision++;
        // A read started before a model finished may not include its usage.
        // Existing callers can finish, but new ones need a fresh snapshot.
        pending.clear();
        if (rejected) {
            history.clear();
            modelCacheSupported = undefined;
        }
    }
    if (scope && !signal.aborted) {
        const reader = { scope, discard };
        readers.add(reader);
        signal.addEventListener('abort', () => readers.delete(reader), { once: true });
    }
    function invalidate(rejected = false) {
        discard(rejected);
        if (scope)
            for (const peer of readers) {
                if (peer.scope === scope && peer.discard !== discard)
                    peer.discard(rejected);
            }
    }
    // Only a new panel may reuse a recent reading. Tools, timers, manual
    // refresh and native Usage always load and replace it, even on failure.
    function recent(load, usable) {
        let last;
        return async (reuse = false) => {
            const now = Date.now();
            if (reuse && last?.revision === revision && !signal.aborted) {
                const ageMs = now - last.at;
                // The Host can be in another time zone. Avoid crossing a possible
                // midnight, including zones offset by a quarter hour.
                if (ageMs >= 0 && ageMs < 30_000 && Math.floor(last.at / 900_000) === Math.floor(now / 900_000)) {
                    return { data: last.data, ageMs };
                }
            }
            last = undefined;
            const start = revision;
            const response = await load();
            if (start === revision && response.data && usable(response.data))
                last = { data: response.data, at: now, revision };
            return response;
        };
    }
    function read(path) {
        if (!key)
            return Promise.resolve({});
        const current = pending.get(path);
        if (current)
            return current;
        const request = getJSON(path, key, signal, fetchImpl, targetURL).then(response => {
            if (response.status === 401 || response.status === 403)
                invalidate(true);
            if (diagnostics && response.data) {
                if (path === '/quota') {
                    for (const vendor of vendors) {
                        const plan = object(response.data[vendor]);
                        if (!plan)
                            continue;
                        if (plan.status === 'unavailable' || plan.status === 'unsupported')
                            diagnostics.add(vendor, plan.status);
                        else
                            diagnostics.add(vendor, Object.keys(quotaWindows(vendor, plan)).length ? 'ok' : 'invalid');
                    }
                }
                else if (path !== '/tools' && !path.startsWith('/week/vendor?') && !path.startsWith('/week/models?') &&
                    !ledger(response.data))
                    diagnostics.add('usage', 'invalid');
                else if (response.data.unsaved === true)
                    diagnostics.add('usage', 'unsaved');
            }
            else if (response.status === 0)
                diagnostics?.add(path === '/quota' ? 'quota' : 'usage', 'unavailable');
            return response;
        }).finally(() => {
            if (pending.get(path) === request)
                pending.delete(path);
        });
        pending.set(path, request);
        return request;
    }
    async function snapshot(path) {
        const start = revision;
        const cached = history.get(path);
        let response = await read(cached ? path + '/today' : path);
        let data = response.data;
        if (cached) {
            const delta = ledger(data);
            const changed = path === '/week' && delta && (data?.modelCache === true) !== modelCacheSupported;
            if (!changed && delta?.today === cached.today && object(delta.days[cached.today])) {
                data = { ...data, days: { ...cached.days, [cached.today]: delta.days[cached.today] } };
            }
            else if (changed || response.status === 404 || (delta && delta.today !== cached.today)) {
                if (start !== revision)
                    return {};
                history.delete(path);
                response = await read(path);
                data = response.data;
            }
            else {
                return { status: response.status ?? 0 };
            }
        }
        const full = ledger(data);
        if (start === revision && full && (path === '/week' || response.incremental || history.has(path))) {
            history.set(path, full);
            if (path === '/week')
                modelCacheSupported = data?.modelCache === true;
        }
        return data ? { data } : response;
    }
    const usage = recent(() => snapshot('/usage'), data => data.unsaved !== true && !!today(data).today);
    const plans = recent(() => read('/quota'), data => vendors.some(v => Object.keys(quotaWindows(v, data[v], 1)).length > 0));
    return {
        invalidate,
        async week() { return week((await snapshot('/week')).data); },
        async chart() {
            const response = await read('/week/chart');
            return response.status === 404 ? week((await snapshot('/week')).data) : weekChart(response.data);
        },
        async dayVendor(date, vendor, hours) {
            const query = reportQuery(date, vendor);
            if (!query || (hours !== 6 && hours !== 24))
                return null;
            return vendorReport((await read(`/week/vendor?${query}&hours=${hours}`)).data, hours);
        },
        async dayModels(date, vendor) {
            const query = reportQuery(date, vendor);
            return query ? modelReport((await read(`/week/models?${query}`)).data) : null;
        },
        async weeklyModelCache() { return weeklyModelCache((await snapshot('/week')).data); },
        async tools() { return toolReport((await read('/tools')).data); },
        async activity(reuse = false) {
            const { data, ageMs } = await usage(reuse);
            return { ...activity(data), summary: today(data), ...(ageMs !== undefined && { ageMs }) };
        },
        async today() { return today((await usage()).data); },
        async todayOnly() {
            const response = await read('/usage/today');
            if (response.status === 404 && !signal.aborted)
                return today((await usage()).data);
            const day = ledger(response.data);
            return today(day && object(day.days[day.today]) ? response.data : undefined);
        },
        async quotas(reuse = false) {
            const response = await plans(reuse);
            return { ...quotas(response, known()), available: !!response.data, ...(response.ageMs !== undefined && { ageMs: response.ageMs }) };
        },
        async vendors() {
            const [quota, daily] = await Promise.all([plans(), usage()]);
            return project(key, quota, daily, known());
        },
        async native() { return native(await plans(), !!key); },
    };
}
export async function readUsage(key, signal, fetchImpl, targetURL = baseURL) {
    return usageReader(key, signal, fetchImpl, targetURL).vendors();
}
export async function readNativeUsage(key, signal, fetchImpl, targetURL = baseURL) {
    return usageReader(key, signal, fetchImpl, targetURL).native();
}
