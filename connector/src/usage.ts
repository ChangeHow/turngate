import { baseURL, getJSON, object, vendors } from './gateway.js';
import type { Activity, DayTotals, Fetch, Overview, UnknownObject, UsageResult, UsageWindow, Vendor } from './contracts.js';

const labels = { gpt: 'GPT', glm: 'GLM', deepseek: 'DeepSeek' };

const count = (n: unknown): n is number => typeof n === 'number' && Number.isSafeInteger(n) && n >= 0;
const percent = (n: unknown): n is number => typeof n === 'number' && Number.isFinite(n) && n >= 0 && n <= 100;
const safeName = (name: unknown): name is string => typeof name === 'string' && name.length > 0 && name.length <= 128
  && !/[\x00-\x1f\x7f]/.test(name);

function quotaWindows(value: unknown): Record<string, UsageWindow> {
  const quota = object(value);
  const windows: Record<string, UsageWindow> = {};
  if (quota?.status !== 'ok' || !Array.isArray(quota.windows)) return windows;
  for (const value of quota.windows.slice(0, 29) as unknown[]) {
    const span = object(value);
    if (!span || !safeName(span.name)) continue;
    // Prefix quota names so they cannot collide with the three daily usage rows.
    const id = `quota_${span.name}`.slice(0, 128);
    const window: UsageWindow = { usedPercent: percent(span.usedPercent) ? span.usedPercent : null };
    if (typeof span.balance === 'string' && /^-?\d{1,18}(?:\.\d{1,18})?$/.test(span.balance)) {
      window.valueLabel = `${span.balance} ${span.name}`.slice(0, 128);
    }
    if (window.usedPercent === null && !window.valueLabel) continue;
    if (count(span.resetAt) && span.resetAt <= 8.64e15) window.resetAt = span.resetAt;
    windows[id] = window;
  }
  return windows;
}

const fields = ['Calls', 'Failures', 'Measured', 'Input', 'Output', 'Cached', 'Bytes'] as const;
type Counts = Record<(typeof fields)[number], number> & { Interrupted?: unknown };
function counts(value: UnknownObject): value is UnknownObject & Counts {
  return fields.every(field => count(value[field])) &&
    (value.Interrupted === undefined || count(value.Interrupted));
}

function ledger(data?: UnknownObject) {
  const today = data?.today;
  const days = object(data?.days);
  if (!days || typeof today !== 'string' || !/^\d{4}-\d{2}-\d{2}$/.test(today)) return;
  const end = Date.parse(`${today}T00:00:00Z`);
  if (!Number.isFinite(end) || new Date(end).toISOString().slice(0, 10) !== today) return;
  return { today, end, days };
}

function totals(day: unknown): DayTotals | null {
  const rows = day === undefined ? {} : object(day);
  if (!rows) return null;
  const total = { Calls: 0, Failures: 0, Interrupted: 0, Measured: 0, Input: 0, Output: 0, Cached: 0 };
  for (const value of Object.values(rows)) {
    const row = object(value);
    if (!row || !counts(row)) return null;
    for (const key of ['Calls', 'Failures', 'Measured', 'Input', 'Output', 'Cached'] as const) total[key] += row[key];
    if (count(row.Interrupted)) total.Interrupted += row.Interrupted;
  }
  return Object.values(total).every(count) ? total : null;
}

// The calendar starts on Sunday and uses the Host's date even across zones.
export function activity(data?: UnknownObject): Activity {
  const day = ledger(data);
  if (!day) return { days: null };
  const length = 52 * 7 + new Date(day.end).getUTCDay() + 1;
  const first = Object.keys(day.days).filter(date => /^\d{4}-\d{2}-\d{2}$/.test(date)).sort()[0] ?? day.today;
  const days = Array.from({ length }, (_, index) => {
    const date = new Date(day.end - (length - 1 - index) * 86_400_000).toISOString().slice(0, 10);
    const sum = date < first && date !== day.today ? null : totals(day.days[date]);
    return { date, known: !!sum, value: sum?.Calls ?? 0,
      tokens: sum && sum.Measured === sum.Calls ? sum.Input + sum.Output : null };
  });
  return { days };
}

type ResponseData = Awaited<ReturnType<typeof getJSON>>;
function project(key: string | null, quota: ResponseData, daily: ResponseData, known: readonly Vendor[]) {
  const result = {} as Record<Vendor, UsageResult>;
  const day = ledger(daily.data);
  const overview: Overview = {
    quotas: [], today: day ? totals(day.days[day.today]) : null, unsaved: daily.data?.unsaved === true,
  };
  if (!key) {
    for (const vendor of vendors) result[vendor] = {
      ok: false, configured: false, error: 'Set Gateway domain and API Key in Plugin options.', usage: null,
    };
    return { result, overview };
  }
  const rows = day && (day.days[day.today] === undefined ? {} : object(day.days[day.today]));
  const rejected = [quota.status, daily.status].some(status => status === 401 || status === 403);
  for (const vendor of vendors) {
    const windows = quotaWindows(quota.data?.[vendor]);
    if (vendor === 'glm') delete windows.quota_MCP;
    const q = object(quota.data?.[vendor]);
    // Host includes every configured vendor, including unavailable plans.
    // When that endpoint fails, retain the last model inventory and usage.
    const configured = quota.data ? Object.hasOwn(quota.data, vendor) : known.includes(vendor) || !!rows?.[vendor];
    if (configured) overview.quotas.push({
      label: labels[vendor], windows: { ...windows },
      status: Object.keys(windows).length ? 'ok' : q?.status === 'unsupported' ? 'unsupported' : 'unavailable',
    });
    const notices: string[] = [];
    if (!Object.keys(windows).length) notices.push(q?.status === 'unsupported' ? 'Quota unsupported' : 'Quota unavailable');
    const stats = object(rows?.[vendor]);
    if (rows && (rows[vendor] === undefined || (stats && counts(stats)))) {
      const s = stats && counts(stats) ? stats : { Calls: 0, Failures: 0, Measured: 0, Input: 0, Output: 0, Cached: 0 };
      const interrupted = 'Interrupted' in s && count(s.Interrupted) && s.Interrupted > 0 ? ` (${s.Interrupted} interrupted)` : '';
      windows.today = { usedPercent: null, valueLabel: `${s.Calls} calls · ${s.Failures} failed${interrupted}`,
        value: { kind: 'requests', count: s.Calls } };
      windows.tokens = { usedPercent: null, valueLabel: `In ${s.Input} · Out ${s.Output} · Cached ${s.Cached}` };
      windows.measured = { usedPercent: null, valueLabel: `${s.Measured}/${s.Calls} calls with token usage` };
    } else notices.push('Today usage unavailable');
    if (rejected) notices.push('Gateway key rejected');
    const ok = Object.keys(windows).length > 0;
    result[vendor] = { ok, configured, planLabel: notices.join(' · ') || null,
      ...(ok ? {} : { error: notices.join(' · ') }), usage: ok ? { windows } : null };
  }
  return { result, overview, rejected };
}

function native(results: Record<Vendor, UsageResult>, configured: boolean, notices: string[], rejected = false): UsageResult {
  const windows: Record<string, UsageWindow> = {};
  const rows = vendors.filter(vendor => results[vendor].configured).map(vendor => {
    const result = results[vendor];
    const label = labels[vendor];
    if (result.planLabel || result.error) notices.push(`${label}: ${result.planLabel || result.error}`);
    // Keep every vendor's daily counts ahead of optional quota windows when the SDK limit is reached.
    const entries = Object.entries(result.usage?.windows ?? {});
    return entries.filter(([name]) => !name.startsWith('quota_'))
      .concat(entries.filter(([name]) => name.startsWith('quota_')))
      .map(([name, value]): [string, UsageWindow] => [`${label} · ${name.replace(/^quota_/, 'quota · ')}`.slice(0, 128), value]);
  });
  for (let i = 0; i < Math.max(...rows.map(row => row.length)); i++) {
    for (const row of rows) {
      const entry = row[i];
      if (entry && Object.keys(windows).length < 32) windows[entry[0]] = entry[1];
    }
  }
  if (rows.reduce((total, row) => total + row.length, 0) > 32) notices.push('Showing first 32 usage windows');
  const ok = Object.keys(windows).length > 0;
  return {
    ok, configured, planLabel: notices.join(' · ').slice(0, 128) || null,
    ...(ok ? {} : { error: rejected ? 'Gateway key rejected' :
      configured ? 'Gateway quota and usage unavailable.' : 'Set Gateway domain and API Key in Plugin options.' }),
    usage: ok ? { windows } : null,
  };
}

// Share in-flight reads across the two surfaces; never cache an account's
// response after completion or request quota just to refresh the heatmap.
export function usageReader(
  key: string | null, signal = new AbortController().signal, fetchImpl: Fetch = fetch, targetURL = baseURL,
  known: () => readonly Vendor[] = () => [],
) {
  const pending = new Map<string, Promise<ResponseData>>();
  function read(path: string): Promise<ResponseData> {
    if (!key) return Promise.resolve({});
    const current = pending.get(path);
    if (current) return current;
    const request = getJSON(path, key, signal, fetchImpl, targetURL).finally(() => pending.delete(path));
    pending.set(path, request);
    return request;
  }
  async function snapshot() {
    const [quota, daily] = await Promise.all([read('/quota'), read('/usage')]);
    return project(key, quota, daily, known());
  }
  return {
    async activity() { return activity((await read('/usage')).data); },
    async overview() { return (await snapshot()).overview; },
    async vendors() { return (await snapshot()).result; },
    async native() {
      const { result, overview, rejected } = await snapshot();
      return native(result, !!key, overview.unsaved ? ['Usage not saved to disk'] : [], rejected);
    },
  };
}

export async function readUsage(
  key: string | null, signal?: AbortSignal, fetchImpl?: Fetch, targetURL = baseURL,
): Promise<Record<Vendor, UsageResult>> {
  return usageReader(key, signal, fetchImpl, targetURL).vendors();
}

export async function readNativeUsage(
  key: string | null, signal?: AbortSignal, fetchImpl?: Fetch, targetURL = baseURL,
): Promise<UsageResult> {
  return usageReader(key, signal, fetchImpl, targetURL).native();
}
