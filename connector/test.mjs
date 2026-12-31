import assert from 'node:assert/strict';
import { EventEmitter, on, once } from 'node:events';
import { cp, mkdtemp, readFile, readdir, rm, stat, symlink, writeFile } from 'node:fs/promises';
import { DatabaseSync } from 'node:sqlite';
import { join } from 'node:path';
import { tmpdir } from 'node:os';
import { spawnSync } from 'node:child_process';
import { test } from 'node:test';
import plugin from './dist/plugin/index.js';
import { baseURL, gatewayKey, getJSON, quotaProvider } from './dist/gateway.js';
import { catalog, forClient } from './dist/compat/catalog.js';
import { configuredVariants, openCode } from './dist/compat/opencode.js';
import { registerProvider } from './dist/plugin/models.js';
import { activity, readNativeUsage, readUsage, toolReport, usageReader } from './dist/usage.js';
import { call, listen } from './dist/bridge.js';
import { startService } from './dist/service.js';
import { Diagnostics } from './dist/diagnostics.js';
import { refreshGroup } from './page/refresh.ts';
import { modelFolds } from './page/model-folds.ts';

const key = 'synthetic-device-key-01234567890123456789';
test('tool reports distinguish missing data, incomplete coverage and zero calls', () => {
  const tools = Array.from({ length: 7 }, (_, i) => ({
    date: `2026-12-2${i}`, requests: 4, complete: 1, partial: 1, unavailable: 0, unsupported: 0,
    pending: 1, untracked: 1, withTools: 0, multiple: 0, calls: {}, models: {},
  }));
  const report = { tools, unsaved: true };
  assert.deepEqual(toolReport(report), report);
  assert.equal(toolReport().tools, null);
  tools[6].requests++;
  assert.equal(toolReport(report).tools, null);
  tools[6].complete++;
  Object.assign(tools[6], { calls: { read: 2 }, withTools: 1, multiple: 1 });
  assert.equal(toolReport(report).tools, null);
  tools[6].models = { model: 2 };
  assert.deepEqual(toolReport(report), report);
  tools[6].date = tools[5].date;
  assert.equal(toolReport(report).tools, null);
});
const routes = [
  { id: 'gpt-test', vendor: 'gpt', path: '/responses' },
  { id: 'glm-test', vendor: 'glm', path: '/chat/completions' },
  { id: 'deepseek-test', vendor: 'deepseek', path: '/chat/completions' },
];
const quota = {
  gpt: { status: 'ok', windows: [{ name: '5h', usedPercent: 10, resetAt: 1700000000000 }, { name: 'weekly', usedPercent: 20 }] },
  glm: { status: 'unavailable' },
  deepseek: { status: 'ok', windows: [{ name: 'CNY', balance: '10.00' }] },
};
const usage = {
  today: '2026-12-29',
  days: { '2026-12-28': { gpt: { Calls: 999 } }, '2026-12-29': {
    gpt: { Calls: 3, Failures: 1, Measured: 2, Input: 100, Output: 20, Cached: 30, Bytes: 456 },
  } },
};
const signal = () => new AbortController().signal;
const fixtureFetch = (overrides = {}, observed = [], targetURL = baseURL) => async (url, options) => {
  observed.push({ url, options });
  const value = overrides[url.slice(targetURL.length)] ?? ({ '/models': { data: routes }, '/quota': quota, '/usage': usage })[url.slice(targetURL.length)];
  if (value instanceof Error) throw value;
  return value instanceof Response ? value : Response.json(value);
};
const temp = () => mkdtemp(join(process.env.TMPDIR || tmpdir(), 'turngate-test-'));

test('fixed local URL, valid paired key, bounded GETs and no redirects', async () => {
  assert.equal(gatewayKey(key), key);
  for (const value of ['', 'short', `${key} `, `${key}\n`, `${key}\0`]) assert.equal(gatewayKey(value), null);
  const observed = [];
  assert.deepEqual(await getJSON('/models', key, signal(), fixtureFetch({}, observed)), { data: { data: routes } });
  assert.equal(observed[0].url, 'http://127.0.0.1:9173/v1/models');
  assert.equal(observed[0].options.headers.authorization, `Bearer ${key}`);
  assert.equal(observed[0].options.redirect, 'error');
  assert.equal(observed[0].options.method, undefined);
  assert.ok(observed[0].options.signal instanceof AbortSignal);
  assert.deepEqual(await getJSON('/models', key, signal(), async () => new Response('raw private upstream failure', { status: 401 })), { status: 401 });
  assert.deepEqual(await getJSON('/models', key, signal(), async () => { throw Error('secret upstream detail'); }), { status: 0 });
  const cancelled = new AbortController();
  cancelled.abort();
  let attempts = 0;
  assert.deepEqual(await getJSON('/models', key, cancelled.signal, async (_, options) => {
    attempts++;
    assert.equal(options.signal.aborted, true);
    throw options.signal.reason;
  }), { status: 0 });
  assert.equal(attempts, 1);
});

test('registration reads inactive templates and only forwards supported reasoning controls', async t => {
  const template = {
    id: 'gpt-test', modelID: 'gpt-test', providerID: 'openai', name: 'GPT fixture', family: 'fixture-family', time: { released: 1 },
    limit: { context: 100000, output: 16000 }, capabilities: { tools: true, input: ['text', 'image'], output: ['text'] },
    settings: { apiKey: 'NEVER_COPY', baseURL: 'https://not-the-gateway.invalid' },
    headers: { authorization: 'NEVER_COPY' }, body: { metadata: 'NEVER_COPY' },
    experimental: { defaultVariant: 'high', speed: { base: 'NEVER_COPY' } },
    variants: [
      { id: 'high', settings: { apiKey: 'NEVER_COPY', reasoningEffort: 'high', reasoningSummary: 'auto',
        include: ['reasoning.encrypted_content', 'NEVER_COPY'], store: true },
        headers: { authorization: 'NEVER_COPY' }, body: { model: 'NEVER_COPY' } },
      { id: 'custom', body: { apiKey: 'NEVER_COPY' } },
      { id: 'deep', settings: { reasoningEffort: 'high', reasoningSummary: 'detailed', baseURL: 'NEVER_COPY' } },
      { id: 'invalid', settings: { reasoningEffort: 'NEVER_COPY' } },
      { id: 'low', settings: { reasoningEffort: 'low' } },
    ],
  };
  const { ctx, transforms, emit } = transportContext();
  let resolved = [], reloads = 0;
  ctx.model.list = async () => ({ data: resolved });
  ctx.provider.reload = async () => { reloads++; };
  const notify = () => emit({ type: 'model.updated' });
  t.mock.method(globalThis, 'fetch', fixtureFetch());
  const dir = await temp();
  t.after(() => rm(dir, { recursive: true, force: true }));
  const previous = process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR;
  process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR = dir;
  t.after(() => {
    if (previous === undefined) delete process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR;
    else process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR = previous;
  });
  t.after(await plugin.setup(ctx, async () => ({ baseURL, async close() {} })));
  const catalog = new Map([[template.id, template]]);
  function register() {
    const providers = [];
    transforms[0]({ get: id => id === 'openai' ? { models: catalog } : undefined, add: p => providers.push(p) });
    return providers;
  }
  const providers = register();
  assert.deepEqual(providers.map(p => p.info.id), ['turngate']);
  assert.equal(providers[0].info.name, 'Turngate');
  assert.equal(providers[0].info.integrationID, 'turngate');
  assert.deepEqual(providers[0].models.map(m => m.package), [
    '@opencode/ai/providers/openai/responses',
    '@opencode/ai/providers/openai-compatible',
    '@opencode/ai/providers/openai-compatible',
  ]);
  assert.ok(providers.every(p => p.info.settings.baseURL === baseURL));
  assert.ok(providers.every(p => p.info.settings.transport === 'http' && p.info.settings.encoding === 'none'));
  assert.equal(providers[0].models[0].modelID, 'gpt-test');
  assert.equal(providers[0].models[0].limit.context, 100000);
  assert.deepEqual(providers[0].models[0].capabilities.input, ['text', 'image']);
  assert.equal(providers[0].models[0].family, 'fixture-family');
  assert.deepEqual(providers[0].models[0].experimental, { defaultVariant: 'high' });
  assert.deepEqual(providers[0].models[0].variants, [
    { id: 'high', settings: { reasoningEffort: 'high', reasoningSummary: 'auto', include: ['reasoning.encrypted_content'] } },
    { id: 'deep', settings: { reasoningEffort: 'high', reasoningSummary: 'detailed' } },
    { id: 'low', settings: { reasoningEffort: 'low' } },
  ]);
  for (const model of providers[0].models.slice(1)) {
    assert.equal(model.limit.context, 32768);
    assert.deepEqual(model.compatibility, { reasoningField: 'reasoning_content', maxTokensField: 'max_tokens' });
  }
  assert.equal(JSON.stringify(providers).includes('NEVER_COPY'), false);
  const original = providers[0].models[0];
  const active = structuredClone(template);
  active.variants.push({ id: 'quick', settings: { reasoningEffort: 'low', store: true },
    headers: { authorization: 'NEVER_COPY' }, body: { model: 'NEVER_COPY' } });
  active.variants[0].settings.reasoningEffort = 'NEVER_COPY';
  resolved = [active, original];
  await notify();
  const configured = register()[0].models[0];
  assert.deepEqual(configured.variants, [
    ...original.variants.slice(1), { id: 'quick', settings: { reasoningEffort: 'low' } },
  ]);
  assert.equal(configured.experimental?.defaultVariant, undefined);
  assert.equal(original.experimental.defaultVariant, 'high');
  assert.equal(JSON.stringify(configured).includes('NEVER_COPY'), false);
  const afterChange = reloads;
  resolved = [active, { ...configured, variants: [{ id: 'local', settings: { reasoningEffort: 'medium' } }] }];
  active.variants.at(-1).headers.authorization = 'IGNORED';
  await notify();
  assert.equal(reloads, afterChange, 'Own model updates and ignored headers must not trigger a reload');
  active.modelID = 'different-model';
  await notify();
  assert.deepEqual(register()[0].models[0], original);
  catalog.clear();
  const refreshed = register();
  assert.equal(refreshed[0].models[0].limit.context, 32768);
  assert.equal(refreshed[0].models[0].family, undefined);
  assert.equal(refreshed[0].models[0].experimental, undefined);
  assert.deepEqual(refreshed[0].models[0].variants, []);
});

test('Astra and Fast preserve native Persistent in both template and resolved catalogs', () => {
  const id = 'gpt-6.3-astra';
  const entries = catalog([{ ...routes[0], id }]);
  const settings = { reasoningEffort: 'disabled', reasoningSummary: 'auto', include: ['reasoning.encrypted_content'] };
  const base = {
    id, modelID: id, providerID: 'openai', time: { released: 1 }, limit: { context: 400000, output: 128000 },
    variants: [
      { id: 'max', settings: { reasoningEffort: 'max' } },
      { id: 'persistent', settings: { ...settings, apiKey: 'NEVER_COPY', store: true },
        body: { reasoning: 'NEVER_COPY' }, headers: { authorization: 'NEVER_COPY' } },
      { id: 'other', settings: { reasoningEffort: 'disabled' } },
      { id: 'invalid', settings: { reasoningEffort: 'persistent' } },
    ],
  };
  const fast = { ...base, id: id + '-fast', body: { service_tier: 'priority' } };
  const models = new Map([base, fast].map(m => [m.id, m]));
  const editor = { get: () => ({ models }) };
  const resolved = configuredVariants(entries, [base, fast]);
  for (const configured of [undefined, resolved]) {
    const result = openCode(entries, baseURL, editor, configured, '2.6.7');
    assert.deepEqual(result.models.map(m => m.id), [id, fast.id]);
    for (const m of result.models) assert.deepEqual(m.variants, [
      { id: 'max', settings: { reasoningEffort: 'max' } }, { id: 'persistent', settings },
    ]);
    assert.deepEqual(result.models[1].body, { service_tier: 'priority' });
    assert.ok(!JSON.stringify(result).includes('NEVER_COPY'));
    for (const m of openCode(entries, baseURL, editor, configured, '2.6.4').models) {
      assert.deepEqual(m.variants.map(v => v.id), ['max']);
    }
    base.variants = fast.variants = [];
  }
  assert.deepEqual(openCode(entries, baseURL, editor).models[0].variants, []);
});

test('one Codex route exposes its native speed choices with independent preferences and bounded input', () => {
  const id = 'gpt-6.2-astra';
  const route = { ...routes[0], id, inputLimit: 272000 };
  const source = {
    id, modelID: id, providerID: 'openai', name: 'GPT-6.2 Astra', type: 'chat', family: 'gpt-astra',
    time: { released: 1 }, limit: { context: 1050000, input: 922000, output: 128000 },
    capabilities: { tools: true, input: ['text', 'image'], output: ['text'] },
    variants: [{ id: 'low', settings: { reasoningEffort: 'low' } }],
  };
  const fast = {
    ...source, id: `${id}-fast`, name: `${source.name} Fast`, headers: { authorization: 'NEVER_COPY' },
    body: { service_tier: 'priority', model: 'NEVER_COPY', store: true }, settings: { baseURL: 'NEVER_COPY' },
  };
  const ultra = {
    ...source, id: `${id}-ultrafast`, name: `${source.name} Ultrafast`,
    settings: { serviceTier: 'ultrafast', apiKey: 'NEVER_COPY' }, experimental: { speed: { base: id, id: 'ultrafast', faster: true } },
  };
  const models = new Map([source, fast, ultra, { ...source, id: `${id}-flex`, body: { service_tier: 'flex' } },
    { ...source, id: `${id}-pro`, body: { reasoning: { mode: 'pro' } } },
    { ...fast, id: 'unrelated-fast', modelID: 'unrelated' }].map(m => [m.id, m]));
  let registered;
  const editor = { get: key => key === 'openai' ? { models } : undefined, add: p => { registered = p; } };
  const routesForPicker = catalog([route]);
  const active = { ...fast, variants: [{ id: 'deep', settings: { reasoningEffort: 'high', apiKey: 'NEVER_COPY' } }] };
  const provider = openCode(routesForPicker, baseURL, editor, configuredVariants(routesForPicker, [active]));
  assert.deepEqual(provider.models.map(m => [m.id, m.modelID, m.body, m.variants.map(v => v.id)]), [
    [id, id, undefined, ['low']],
    [fast.id, id, { service_tier: 'priority' }, ['deep']],
    [ultra.id, id, { service_tier: 'ultrafast' }, ['low']],
  ]);
  assert.ok(!JSON.stringify(provider).includes('NEVER_COPY'));
  assert.equal(source.limit.context, 1050000);
  for (const model of provider.models) assert.deepEqual(model.limit, { context: 400000, input: 272000, output: 128000 });
  const rows = registerProvider(editor, provider, new Map([[id, { hidden: true }], [fast.id, { alias: 'Quick', context: 200000 }]]), 'TEST', routesForPicker);
  assert.deepEqual(rows.map(m => m.vendor), ['gpt', 'gpt', 'gpt']);
  assert.deepEqual(rows.map(m => m.name), [source.name, fast.name, ultra.name]);
  assert.deepEqual(registered.models.map(m => [m.name, m.limit.context, m.body.service_tier]), [
    ['Quick', 200000, 'priority'], [ultra.name, 400000, 'ultrafast'],
  ]);
  models.delete(ultra.id);
  assert.deepEqual(openCode(routesForPicker, baseURL, editor).models.map(m => m.id), [id, fast.id]);
  assert.equal(openCode(catalog([{ ...route, inputLimit: 0 }]), baseURL, editor).models[0].limit.context, 1050000);
  assert.deepEqual(openCode(catalog([{ ...route, inputLimit: 2_000_000 }]), baseURL, editor).models[0].limit, source.limit);

  // An explicit Host route takes precedence even when its ID resembles a local speed.
  const explicit = openCode(catalog([route, { ...route, id: fast.id }]), baseURL, editor);
  assert.deepEqual(explicit.models.map(m => [m.id, m.modelID, m.body]), [[id, id, undefined], [fast.id, fast.id, undefined]]);
  for (const broken of [{ modelID: 'unrelated' }, { type: 'image' }, { body: {} },
    { body: { service_tier: 'ultrafast' } }, { settings: { serviceTier: 'NEVER_COPY' } }]) {
    models.set(fast.id, { ...fast, ...broken });
    assert.deepEqual(openCode(routesForPicker, baseURL, editor).models.map(m => m.id), [id]);
  }
});

test('Chat models follow their exact catalog entry across aliases and catalog changes', () => {
  const providers = catalog([
    { ...routes[1], id: 'glm-5.4' },
    { ...routes[2], id: 'deepseek-flash' },
  ]);
  const [glm, deepseek] = openCode(providers, baseURL).models;
  for (const model of [glm, deepseek]) {
    assert.deepEqual(model.variants.map(v => v.body.reasoning_effort), ['low', 'high', 'max']);
  }
  const templates = new Map([
    ['zhipuai-coding-plan', { ...glm, family: 'plan-family', experimental: { defaultVariant: 'deep' }, variants: [
      { id: 'thinking', settings: { thinking: { type: 'enabled', clear_thinking: false, extra: 'NEVER_COPY' } } },
      { id: 'deep', settings: { reasoningEffort: 'max', thinking: { type: 'enabled', clear_thinking: false } } },
    ] }],
    ['zhipuai', { ...glm, family: 'api-family', variants: [] }],
    ['deepseek', { ...deepseek, family: 'deepseek-flash', experimental: { defaultVariant: 'other' }, variants: [
      { id: 'none', body: { thinking: { type: 'disabled', extra: 'NEVER_COPY' }, reasoning_effort: 'NEVER_COPY' } },
      { id: 'quick', settings: { reasoningEffort: 'low' }, body: { thinking: { type: 'enabled' }, model: 'NEVER_COPY' } },
      { id: 'other', headers: { authorization: 'NEVER_COPY' } },
    ] }],
  ]);
  function register() {
    const models = [];
    const editor = {
      get(id) {
        const source = templates.get(id);
        return source && { models: new Map([[source.id, source]]) };
      },
      add: p => models.push(...p.models),
    };
    const rows = registerProvider(editor, openCode(providers, baseURL, editor), new Map([[glm.id, { alias: 'GPT alias' }]]), 'TEST', providers);
    assert.equal(rows.find(m => m.alias === 'GPT alias').vendor, 'glm');
    return models;
  }
  const [plan, flash] = register();
  assert.equal(plan.name, 'GPT alias');
  assert.equal(plan.family, 'plan-family');
  assert.deepEqual(plan.variants, [
    { id: 'thinking', body: { thinking: { type: 'enabled', clear_thinking: false } } },
    { id: 'deep', settings: { reasoningEffort: 'max' }, body: { thinking: { type: 'enabled', clear_thinking: false } } },
  ]);
  assert.deepEqual(plan.experimental, { defaultVariant: 'deep' });
  assert.deepEqual(flash.variants, [
    { id: 'none', body: { thinking: { type: 'disabled' } } },
    { id: 'quick', settings: { reasoningEffort: 'low' }, body: { thinking: { type: 'enabled' } } },
  ]);
  assert.equal(flash.experimental, undefined);
  templates.get('zhipuai-coding-plan').modelID = 'different-model';
  templates.get('deepseek').type = 'embedding';
  const [api, fallback] = register();
  assert.equal(api.family, 'api-family');
  assert.deepEqual(api.variants, []);
  assert.equal(fallback.family, undefined);
  assert.deepEqual(fallback.variants.map(v => v.id), ['low', 'high', 'max']);
  templates.set('zai-coding-plan', { ...glm, family: 'zai-plan-family', variants: [] });
  assert.equal(register()[0].family, 'zai-plan-family');
});

test('one validated catalog can target clients with different native protocols and configuration formats', () => {
  const providers = catalog([
    { ...routes[0], baseURL: 'NEVER_COPY', settings: { apiKey: 'NEVER_COPY' }, variants: ['NEVER_COPY'] },
    ...routes.slice(1), { ...routes[0], id: 'second' },
    { ...routes[0], id: 'wrong-protocol', path: '/chat/completions' },
    { ...routes[2], id: 'unknown-vendor', vendor: 'unknown' },
  ]);
  const responsesOnly = { '/responses': group => group.models.map(model => ({ slug: model.id })) };
  assert.deepEqual(forClient(providers, responsesOnly), [[{ slug: 'gpt-test' }, { slug: 'second' }]]);
  assert.deepEqual(forClient(providers, { '/chat/completions': group => group.vendor }), ['glm', 'deepseek']);
  assert.deepEqual(forClient(providers, {}), []);
  const native = openCode(providers, baseURL);
  assert.deepEqual(native.models.map(m => m.modelID), ['gpt-test', 'second', 'glm-test', 'deepseek-test']);
  assert.equal(native.info.settings.baseURL, baseURL);
  assert.ok(native.models.every(m => m.providerID === 'turngate'));
  assert.equal(openCode([], baseURL), undefined);
  assert.ok(!JSON.stringify([providers, native]).includes('NEVER_COPY'));
});

test('catalog rejects duplicate, malformed or key-bearing IDs before client configuration', () => {
  assert.throws(() => catalog(null));
  assert.throws(() => catalog([...routes, { ...routes[1], id: routes[0].id }]));
  assert.throws(() => catalog([{ ...routes[0], id: 'bad id' }]));
  assert.throws(() => catalog([{ ...routes[0], id: 'gpt-' + key }], key), { message: 'Invalid model ID' });
});

test('unsaved counts and interruptions stay in the panel; native Usage reads only quota', async () => {
  const daily = structuredClone(usage);
  daily.unsaved = true;
  daily.days[daily.today].gpt.Interrupted = 1;
  const balances = structuredClone(quota);
  balances.deepseek.windows[0].balance = '-0.01';
  const observed = [];
  const reader = usageReader(key, signal(), fixtureFetch({ '/usage': daily, '/quota': balances }, observed));
  const card = await reader.native();
  assert.deepEqual(observed.map(request => request.url), [`${baseURL}/quota`]);
  assert.deepEqual(Object.keys(card.usage.windows), ['GPT · 5h', 'GPT · 每周', 'DeepSeek']);
  assert.equal(card.usage.windows.DeepSeek.valueLabel, '¥-0.01');
  assert.equal(card.planLabel, null);
  const overview = await reader.today();
  assert.deepEqual(observed.map(request => request.url), [`${baseURL}/quota`, `${baseURL}/usage`]);
  assert.equal(overview.unsaved, true);
  assert.equal(overview.today.Failures, 1);
  assert.equal(overview.today.Interrupted, 1);
});

test('53-week activity uses Host dates and distinguishes unknown, idle and partially measured days', () => {
  const row = { Calls: 2, Failures: 0, Measured: 2, Input: 100, Output: 20, Cached: 30, Bytes: 456 };
  const { days } = activity({ today: '2024-03-02', days: {
    '2024-02-27': { gpt: { ...row, Measured: 0, Input: 0, Output: 0, Cached: 0 } },
    '2024-02-28': { glm: row, deepseek: row },
    '2024-03-01': { glm: { ...row, Measured: 1 } },
    '2024-03-02': { glm: { Calls: 7 } },
    '2024-03-03': { glm: row },
  } });
  assert.equal(days.length, 53 * 7);
  assert.deepEqual(days[0], { date: '2023-02-26', known: false, value: 0, tokens: null });
  assert.deepEqual(days.slice(-5), [
    { date: '2024-02-27', known: true, value: 2, tokens: null },
    { date: '2024-02-28', known: true, value: 4, tokens: 240 },
    { date: '2024-02-29', known: true, value: 0, tokens: 0 },
    { date: '2024-03-01', known: true, value: 2, tokens: 120, measured: 1 },
    { date: '2024-03-02', known: false, value: 0, tokens: null },
  ]);
  const empty = activity({ today: '2024-03-03', days: {} });
  assert.equal(empty.days.length, 52 * 7 + 1);
  assert.deepEqual(empty.days.filter(d => d.known), [{ date: '2024-03-03', known: true, value: 0, tokens: 0 }]);
  assert.equal(activity({ today: '2023-02-29', days: {} }).days, null);
});

test('page and Usage share only pending reads, filter inactive plans and retain all billed calls', async () => {
  const observed = [];
  const daily = structuredClone(usage);
  daily.days[daily.today].glm = { Calls: 2, Failures: 1, Interrupted: 1, Measured: 2, Input: 40, Output: 5, Cached: 10, Bytes: 55 };
  const plans = { glm: quota.glm, deepseek: quota.deepseek };
  const reader = usageReader(key, signal(), fixtureFetch({ '/quota': plans, '/usage': daily }, observed));
  const [overview, card, calendar, today] = await Promise.all([reader.quotas(), reader.native(), reader.activity(), reader.today()]);
  assert.deepEqual(observed.map(request => request.url).sort(), [`${baseURL}/quota`, `${baseURL}/usage`]);
  assert.deepEqual(overview.quotas.map(q => [q.label, q.status]), [['GLM', 'unavailable'], ['DeepSeek', 'ok']]);
  assert.deepEqual(Object.keys(card.usage.windows), ['DeepSeek']);
  assert.deepEqual(today.today, { Calls: 5, Failures: 2, Interrupted: 1, Measured: 4, Input: 140, Output: 25, Cached: 40 });
  assert.deepEqual(calendar.days.at(-1), { date: daily.today, known: true, value: 5, tokens: 165, measured: 4 });
  assert.deepEqual(calendar.summary, today);
  delete daily.days[daily.today].gpt;
  assert.equal((await reader.activity()).days.at(-1).tokens, 45);
  assert.deepEqual(observed.slice(2).map(request => request.url), [`${baseURL}/usage`]);
  plans.glm = { status: 'ok', windows: [{ name: '5h', usedPercent: 0 }] };
  assert.equal((await reader.native()).usage.windows['GLM · 5h'].usedPercent, 0);
  assert.equal(observed.length, 4);
});

test('a quota outage retains discovered vendors; rejected pairing never exposes upstream errors', async () => {
  const reader = usageReader(key, signal(), fixtureFetch({
    '/quota': Error('upstream details'), '/usage': { today: usage.today, days: {} },
  }), baseURL, () => ['deepseek']);
  const overview = await reader.quotas();
  assert.deepEqual(overview.quotas, [{ label: 'DeepSeek', status: 'unavailable', windows: {} }]);
  const card = await reader.native();
  assert.equal(card.usage, null);
  assert.equal(card.error, 'Gateway quota unavailable.');
  const denied = await readNativeUsage(key, signal(), async () => new Response('upstream details', { status: 403 }));
  assert.equal(denied.error, 'Gateway key rejected');
  assert.equal(denied.usage, null);
  assert.ok(!JSON.stringify(denied).includes('upstream details'));
});

test('activity, today and vendor totals share deltas, refetch on rollover and never turn a failed read into zero', async () => {
  const observed = [];
  const full = data => Response.json(data, { headers: { 'Turngate-Usage-Delta': 'today' } });
  const source = { '/usage': full(usage), '/usage/today': { ...usage, unsaved: true } };
  const reader = usageReader(key, signal(), fixtureFetch(source, observed));
  assert.equal((await reader.today()).today.Calls, 3);
  const [activity, daily, vendors] = await Promise.all([reader.activity(), reader.today(), reader.vendors()]);
  assert.deepEqual(activity.summary, daily);
  assert.equal(daily.unsaved, true);
  assert.equal(vendors.gpt.usage.windows.today.value.count, 3);
  assert.deepEqual(observed.map(r => r.url.slice(baseURL.length)), ['/usage', '/usage/today', '/quota']);
  source['/usage/today'] = new Response('', { status: 503 });
  assert.equal((await reader.today()).today, null);
  source['/usage/today'] = { today: '2026-12-30', days: { '2026-12-30': {} } };
  source['/usage'] = full({ today: '2026-12-30', days: usage.days });
  assert.equal((await reader.today()).today.Calls, 0);
  const updated = await reader.activity();
  assert.equal(updated.days.at(-2).value, 3);
  assert.equal(updated.days.at(-1).date, '2026-12-30');
  source['/usage/today'] = new Response('', { status: 404 });
  source['/usage'] = usage;
  assert.equal((await reader.today()).today.Calls, 3);
  assert.deepEqual(observed.slice(3).map(r => r.url.slice(baseURL.length)),
    ['/usage/today', '/usage/today', '/usage', '/usage/today', '/usage/today', '/usage']);
});

test('only a new panel reuses recent data within one pairing; updates, rejection and expiry invalidate it', async t => {
  t.mock.timers.enable({ apis: ['Date'], now: Date.UTC(2026, 11, 29, 10, 5) });
  const observed = [];
  const source = { '/usage': usage, '/quota': quota };
  const fetchData = fixtureFetch(source, observed);
  const reader = usageReader(key, signal(), fetchData);
  const open = () => Promise.all([reader.activity(true), reader.quotas(true)]);
  await open();
  t.mock.timers.tick(12_000);
  const [calendar, plans] = await open();
  assert.deepEqual([calendar.ageMs, plans.ageMs], [12_000, 12_000]);
  assert.equal(plans.quotas.find(q => q.label === 'GLM').status, 'unavailable');
  assert.equal(observed.length, 2);
  await usageReader(key, signal(), fetchData).activity(true);
  assert.equal(observed.length, 3);
  t.mock.timers.tick(18_000);
  await open();
  assert.equal(observed.length, 5);
  source['/usage'] = { ...usage, days: {} };
  reader.invalidate();
  assert.equal((await open())[0].summary.today.Calls, 0);
  assert.equal(observed.length, 7);
  source['/usage'] = { ...usage, unsaved: true };
  assert.equal((await reader.activity()).summary.unsaved, true);
  assert.equal((await reader.activity(true)).summary.unsaved, true);
  assert.equal(observed.length, 9);
  source['/usage'] = usage;
  await reader.today();
  source['/quota'] = { deepseek: quota.deepseek };
  await reader.native();
  const [latest, updated] = await open();
  assert.equal(latest.summary.today.Calls, 3);
  assert.deepEqual(updated.quotas.map(q => q.label), ['DeepSeek']);
  assert.equal(observed.length, 11);
  source['/quota'] = new Response('', { status: 401 });
  assert.equal((await reader.native()).usage, null);
  source['/usage'] = new Response('', { status: 403 });
  const [denied, missing] = await open();
  assert.equal(denied.summary.today, null);
  assert.deepEqual(missing.quotas, []);
});

test('reopening after a model finishes never joins an earlier read or reuses it across a possible midnight', async t => {
  t.mock.timers.enable({ apis: ['Date'], now: Date.UTC(2026, 11, 29, 18, 14, 58) });
  const before = Promise.withResolvers(), after = Promise.withResolvers();
  const replies = [before.promise, after.promise, Response.json({ today: '2026-12-30', days: {} })];
  const reader = usageReader(key, signal(), async () => replies.shift());
  const first = reader.today();
  reader.invalidate();
  const second = reader.activity(true);
  before.resolve(Response.json({ ...usage, days: {} }));
  assert.equal((await first).today.Calls, 0);
  const concurrent = reader.today();
  after.resolve(Response.json(usage));
  assert.equal((await second).summary.today.Calls, 3);
  assert.equal((await concurrent).today.Calls, 3);
  assert.equal((await reader.activity(true)).summary.today.Calls, 3);
  t.mock.timers.tick(2000);
  const next = await reader.activity(true);
  assert.equal(next.days.at(-1).date, '2026-12-30');
  assert.equal(next.summary.today.Calls, 0);
});

test('separately loaded workspaces invalidate only their own pairing, including a draining model call', async t => {
  t.mock.timers.enable({ apis: ['Date'], now: Date.UTC(2026, 11, 29, 10, 5) });
  const { usageReader: otherWorkspace } = await import('./dist/usage.js?workspace');
  const panel = new AbortController(), model = new AbortController();
  t.after(() => { panel.abort(); model.abort(); });
  const source = { '/usage': usage, '/quota': quota };
  const observed = [];
  const reader = usageReader(key, panel.signal, fixtureFetch(source, observed), baseURL, undefined, undefined, 'paired');
  const other = scope => otherWorkspace(key, model.signal, fixtureFetch(), baseURL, undefined, undefined, scope);
  const sender = other('paired');
  const open = () => Promise.all([reader.activity(true), reader.quotas(true)]);
  await open();
  other('different').invalidate(true);
  await open();
  assert.equal(observed.length, 2);
  source['/usage'] = { ...usage, days: {} };
  source['/quota'] = { deepseek: quota.deepseek };
  sender.invalidate();
  const [calendar, plans] = await open();
  assert.equal(calendar.summary.today.Calls, 0);
  assert.deepEqual(plans.quotas.map(q => q.label), ['DeepSeek']);
  assert.equal(observed.length, 4);
  model.abort();
  source['/usage'] = usage;
  sender.invalidate();
  assert.equal((await reader.activity(true)).summary.today.Calls, 3);
});

test('a malformed quota snapshot cannot mask recovery on reopening', async () => {
  const source = { '/quota': { deepseek: { status: 'ok', windows: [{ name: 'CNY', balance: 'unknown' }] } } };
  const reader = usageReader(key, signal(), fixtureFetch(source));
  assert.equal((await reader.quotas(true)).quotas[0].status, 'unavailable');
  source['/quota'] = { deepseek: quota.deepseek };
  assert.equal((await reader.quotas(true)).quotas[0].status, 'ok');
});

test('weekly history loads lazily, coalesces, replaces today and refetches on Host midnight', async () => {
  const observed = [];
  const days = Object.fromEntries(Array.from({ length: 7 }, (_, i) => [`2026-12-${23 + i}`, {}]));
  days['2026-12-28'] = usage.days[usage.today];
  const source = { '/week': { days, today: usage.today }, '/week/today': usage };
  const reader = usageReader(key, signal(), fixtureFetch(source, observed));
  await reader.activity();
  assert.equal(observed.length, 1);
  const [first, copy] = await Promise.all([reader.week(), reader.week()]);
  assert.deepEqual(copy, first);
  assert.equal(first.days[5].vendors.gpt.tokens, 120);
  assert.equal(first.days[6].vendors.gpt, undefined);
  source['/week/today'] = new Error('offline');
  assert.equal((await reader.week()).days, null);
  source['/week/today'] = usage;
  const updated = await reader.week();
  assert.equal(updated.days[5].vendors.gpt.tokens, 120);
  assert.deepEqual(updated.days[6].vendors.gpt.metrics, [30, null, null, null]);
  source['/week/today'] = { today: '2026-12-30', days: { '2026-12-30': {} } };
  source['/week'] = { today: '2026-12-30', days: { ...days, '2026-12-30': {} } };
  assert.equal((await reader.week()).days[0].date, '2026-12-24');
  assert.deepEqual(observed.map(r => r.url.slice(baseURL.length)),
    ['/usage', '/week', '/week/today', '/week/today', '/week/today', '/week']);
});

test('Host skill counts are bounded by observed calls and exclude arbitrary labels', () => {
  const tools = Array.from({ length: 7 }, (_, i) => ({
    date: `2026-12-2${i}`, requests: 1, complete: 1, partial: 0, unavailable: 0, unsupported: 0,
    pending: 0, untracked: 0, withTools: 1, multiple: 1, calls: { skill: 2 }, models: { fixture: 2 }, skills: { demo: 1 },
  }));
  const report = { tools, unsaved: false };
  assert.deepEqual(toolReport(report), report);
  tools[6].skills = { demo: 3 };
  assert.equal(toolReport(report).tools, null);
  tools[6].skills = { '/private/path': 1 };
  assert.equal(toolReport(report).tools, null);
});

function modelGroup(folds, vendor) {
  const list = { id: `models-${vendor}` };
  const toggle = { setAttribute(name, value) { this[name] = value; } };
  folds.bind(vendor, toggle, list);
  return {
    click: () => toggle.onclick(),
    check(hidden) {
      assert.equal(list.hidden, hidden);
      assert.equal(toggle['aria-expanded'], String(!hidden));
      assert.equal(toggle['aria-controls'], list.id);
    },
  };
}

test('model groups reopen independently across panel and page, with separate device and instance preferences', async () => {
  const saved = new Map();
  const storage = {
    async get(key, options) { return saved.get(`${options?.scope ?? 'instance'}:${key}`); },
    async set(key, value, options) { saved.set(`${options?.scope ?? 'instance'}:${key}`, value); },
  };
  async function open(device = true) {
    const folds = modelFolds(storage, ['gpt', 'glm', 'deepseek'], device);
    await folds.ready;
    return { gpt: modelGroup(folds, 'gpt'), glm: modelGroup(folds, 'glm'), deepseek: modelGroup(folds, 'deepseek') };
  }
  const panel = await open(), page = await open();
  panel.gpt.check(false);
  await panel.gpt.click();
  await page.glm.click();
  const reopened = await open();
  reopened.gpt.check(true);
  reopened.glm.check(true);
  reopened.deepseek.check(false);
  await reopened.gpt.click();
  (await open()).gpt.check(false);
  const legacy = await open(false);
  legacy.glm.check(false);
  await legacy.deepseek.click();
  (await open(false)).deepseek.check(true);
  (await open()).deepseek.check(false);
});

test('model folds survive failed storage and catalog refresh; rapid clicks persist the final choice', async () => {
  const blocked = Promise.withResolvers();
  let writes = 0, saved;
  const storage = {
    async get() { throw Error('read unavailable'); },
    async set(key, value) {
      if (++writes === 1) throw Error('write unavailable');
      if (writes === 2) await blocked.promise;
      saved = value;
    },
  };
  const folds = modelFolds(storage, ['gpt'], true);
  await folds.ready;
  const initial = modelGroup(folds, 'gpt');
  initial.check(false);
  await initial.click();
  const refreshed = modelGroup(folds, 'gpt');
  refreshed.check(true);
  const expand = refreshed.click();
  refreshed.check(false);
  const collapse = refreshed.click();
  refreshed.check(true);
  blocked.resolve();
  await Promise.all([expand, collapse]);
  assert.equal(saved, true);
});

test('fresh tabs reuse visible results, manual refresh bypasses freshness and inactive timers stop', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'], now: 1 });
  let calls = 0;
  const tab = refreshGroup([], 30000, async () => { calls++; }, true);
  tab(true);
  await tab.refresh();
  tab(false);
  tab(true);
  assert.equal(calls, 1);
  await tab.refresh();
  assert.equal(calls, 2);
  tab(false);
  t.mock.timers.tick(60000);
  assert.equal(calls, 2);
  tab(true);
  assert.equal(calls, 3);
  tab(false);
});

test('a remounted panel refreshes when the original interval ends and only reuses data on first show', async t => {
  t.mock.timers.enable({ apis: ['setTimeout', 'Date'], now: 1 });
  const reads = [];
  const tab = refreshGroup([], 30_000, async initial => {
    reads.push(initial);
    if (initial) return 27_000;
  }, true);
  tab(true);
  await tab.refresh();
  t.mock.timers.tick(2999);
  assert.deepEqual(reads, [true]);
  t.mock.timers.tick(1);
  await tab.refresh();
  await tab.refresh();
  assert.deepEqual(reads, [true, false, false]);
  tab(false);
});

test('panel refreshes on open, manual clicks and timers without polling hidden panels or overlapping requests', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const calendar = {}, today = {}, quota = {};
  const pending = Promise.withResolvers();
  let reads = 0, quotas = 0;
  const usageVisible = refreshGroup([calendar, today], 30_000, async () => { reads++; });
  const quotaVisible = refreshGroup([quota], 300_000, () => { quotas++; return pending.promise; });
  function show(active) { usageVisible(active); quotaVisible(active); }
  show(true);
  show(true);
  await Promise.resolve();
  assert.deepEqual([reads, quotas], [1, 1]);
  t.mock.timers.tick(20_000);
  const manual = today.onclick();
  assert.ok(calendar.disabled && today.disabled);
  await calendar.onclick();
  await manual;
  t.mock.timers.tick(10_000);
  assert.equal(reads, 2);
  t.mock.timers.tick(20_000);
  await Promise.resolve();
  assert.equal(reads, 3);
  await calendar.onclick();
  assert.equal(reads, 4);
  t.mock.timers.tick(300_000);
  assert.equal(quotas, 1);
  show(false);
  pending.resolve();
  await Promise.resolve();
  t.mock.timers.tick(600_000);
  assert.deepEqual([reads, quotas], [5, 1]);
  show(true);
  await Promise.resolve();
  assert.deepEqual([reads, quotas], [6, 2]);
  t.mock.timers.tick(300_000);
  assert.equal(quotas, 3);
  show(false);
});

test('today and activity complete independently of a blocked quota refresh', async () => {
  const pending = Promise.withResolvers();
  const observed = [];
  const reader = usageReader(key, signal(), async url => {
    observed.push(url);
    if (url.endsWith('/quota')) return pending.promise;
    return Response.json({ today: usage.today, days: {} });
  });
  const quotas = reader.quotas();
  try {
    const [calendar, stats] = await Promise.all([reader.activity(), reader.today()]);
    assert.equal(calendar.days.at(-1).value, 0);
    assert.equal(stats.today.Calls, 0);
    assert.deepEqual(observed, [`${baseURL}/quota`, `${baseURL}/usage`]);
  } finally {
    pending.resolve(Response.json(quota));
  }
  assert.equal((await quotas).quotas[1].status, 'unavailable');
});

test('page and native Usage keep reported windows and exact balances, excluding GLM MCP', async () => {
  const plans = {
    gpt: { status: 'ok', windows: [{ name: 'weekly', usedPercent: 100, resetAt: 1700000000123 }] },
    glm: { status: 'ok', windows: [{ name: 'MCP', usedPercent: 1 }, { name: '5h', usedPercent: 0 }, { name: 'weekly', usedPercent: 49 }] },
    deepseek: { status: 'ok', windows: [{ name: 'CNY', balance: '-0.01' }, { name: 'USD', balance: '0.00' }] },
  };
  const reader = usageReader(key, signal(), fixtureFetch({ '/quota': plans }));
  const [page, native] = await Promise.all([reader.quotas(), reader.native()]);
  assert.deepEqual(page.quotas, [
    { label: 'GPT', status: 'ok', windows: { quota_weekly: { usedPercent: 100, resetAt: 1700000000123 } } },
    { label: 'GLM', status: 'ok', windows: { quota_5h: { usedPercent: 0 }, quota_weekly: { usedPercent: 49 } } },
    { label: 'DeepSeek', status: 'ok', windows: {
      quota_CNY: { usedPercent: null, valueLabel: '-0.01 CNY' }, quota_USD: { usedPercent: null, valueLabel: '0.00 USD' },
    } },
  ]);
  assert.deepEqual(native.usage.windows, {
    'GLM · 5h': { usedPercent: 0, windowSeconds: 18000 },
    'GLM · 每周': { usedPercent: 49, windowSeconds: 604800 },
    'GPT · 每周': { usedPercent: 100, resetAt: 1700000000123, windowSeconds: 604800 },
    DeepSeek: { usedPercent: null, valueLabel: '¥-0.01' },
    'DeepSeek · USD': { usedPercent: null, valueLabel: '0.00 USD' },
  });
  plans.deepseek.windows[0].balance = '12840.75';
  assert.equal((await reader.native()).usage.windows.DeepSeek.valueLabel, '¥12\u202f840.75');
  plans.glm.windows = [plans.glm.windows[0]];
  assert.deepEqual((await reader.quotas()).quotas[1], { label: 'GLM', status: 'unavailable', windows: {} });
  plans.gpt = { status: 'unsupported' };
  plans.deepseek = { status: 'unavailable' };
  assert.deepEqual((await reader.native()).usage.windows, {});
});

test('generic quota windows and uppercase usage counts preserve healthy vendors through partial quota failure', async () => {
  const observed = [];
  const result = await readUsage(key, signal(), fixtureFetch({}, observed));
  assert.deepEqual(result.gpt.usage.windows.quota_5h, { usedPercent: 10, resetAt: 1700000000000 });
  assert.deepEqual(result.gpt.usage.windows.quota_weekly, { usedPercent: 20 });
  assert.equal(result.gpt.usage.windows.today.value.count, 3);
  assert.equal(result.gpt.usage.windows.tokens.valueLabel, 'In 100 · Out 20 · Cached 30');
  assert.equal(result.gpt.usage.windows.measured.valueLabel, '2/3 calls with token usage');
  assert.equal(result.glm.ok, true);
  assert.equal(result.glm.planLabel, 'Quota unavailable');
  assert.equal(result.glm.usage.windows.today.value.count, 0);
  assert.deepEqual(result.deepseek.usage.windows.quota_CNY, { usedPercent: null, valueLabel: '10.00 CNY' });
  assert.deepEqual(observed.map(x => x.url).sort(), [`${baseURL}/quota`, `${baseURL}/usage`].sort());
});

test('independent endpoint failure, unsupported quota, empty ledger and rejected key remain distinguishable', async () => {
  const noUsage = new Response('private error', { status: 503 });
  const quotaOnly = await readUsage(key, signal(), fixtureFetch({ '/usage': noUsage }));
  assert.equal(quotaOnly.gpt.ok, true);
  assert.equal(quotaOnly.gpt.planLabel, 'Today usage unavailable');
  assert.equal(quotaOnly.glm.ok, false);
  const usageOnly = await readUsage(key, signal(), fixtureFetch({ '/quota': Error('raw upstream error') }));
  assert.equal(usageOnly.gpt.usage.windows.today.value.count, 3);
  const unsupported = await readUsage(key, signal(), fixtureFetch({
    '/quota': { glm: { status: 'unsupported' } },
    '/usage': { today: '2026-12-29', days: {} },
  }));
  assert.equal(unsupported.glm.planLabel, 'Quota unsupported');
  assert.equal(unsupported.glm.usage.windows.today.value.count, 0);
  const denied = await readUsage(key, signal(), fixtureFetch({
    '/quota': new Response('raw key error', { status: 401 }),
    '/usage': new Response('raw key error', { status: 401 }),
  }));
  assert.equal(denied.gpt.ok, false);
  assert.match(denied.gpt.error, /Gateway key rejected/);
  assert.equal(JSON.stringify(denied).includes('raw key error'), false);
  const unconfigured = await readUsage(null, signal(), () => { assert.fail('Unconfigured key must not make network calls'); });
  assert.equal(unconfigured.gpt.configured, false);
  const native = await readNativeUsage(null);
  assert.equal(native.configured, true);
  assert.match(native.error, /Plugin options/);
});

test('generic names, percent zero, millisecond resets and SDK size bounds', async () => {
  const generic = await readUsage(key, signal(), fixtureFetch({ '/quota': {
    gpt: { status: 'ok', windows: [
      { name: 'burst', usedPercent: 0, resetAt: 1700000000123 },
      { name: 'today', usedPercent: 15 },
      { name: '__proto__', usedPercent: 1 },
      { name: 'bad', usedPercent: -1 },
      { name: 'leak', balance: 'sensitive text' },
      ...Array.from({ length: 40 }, (_, i) => ({ name: `custom-${i}`, usedPercent: 42 })),
    ] },
  } }));
  const windows = generic.gpt.usage.windows;
  assert.deepEqual(windows.quota_burst, { usedPercent: 0, resetAt: 1700000000123 });
  assert.equal(windows.quota_today.usedPercent, 15);
  assert.equal(windows.today.value.count, 3);
  assert.equal(windows.quota___proto__.usedPercent, 1);
  assert.equal(windows.quota_bad, undefined);
  assert.ok(Object.keys(windows).length <= 32);
  const native = await readNativeUsage(key, signal(), fixtureFetch());
  assert.deepEqual(native.usage.windows['GPT · 5h'], { usedPercent: 10, windowSeconds: 18000, resetAt: 1700000000000 });
  assert.equal(native.usage.windows.DeepSeek.valueLabel, '¥10.00');
  const collision = await readNativeUsage(key, signal(), fixtureFetch({
    '/quota': { gpt: { status: 'ok', windows: [{ name: 'today', usedPercent: 55 }] } },
  }));
  assert.deepEqual(collision.usage.windows['GPT · today'], { usedPercent: 55 });
  const many = { status: 'ok', windows: Array.from({ length: 40 }, (_, i) => ({ name: `custom-${i}`, usedPercent: i })) };
  const single = await readNativeUsage(key, signal(), fixtureFetch({ '/quota': { glm: many } }));
  assert.equal(Object.keys(single.usage.windows).length, 32);
  assert.match(single.planLabel, /32/);
  const capped = await readNativeUsage(key, signal(), fixtureFetch({ '/quota': { gpt: many, glm: many, deepseek: quota.deepseek } }));
  assert.equal(Object.keys(capped.usage.windows).length, 32);
  assert.equal(capped.usage.windows['GPT · custom-0'].usedPercent, 0);
  assert.equal(capped.usage.windows.DeepSeek.valueLabel, '¥10.00');
  assert.match(capped.planLabel, /32/);
});

test('service authenticates page and Usage requests and forwards only the fields needed by each action', async () => {
  const dir = await temp();
  let closeIPC, service;
  try {
    const bodies = [];
    closeIPC = await listen(dir, async (body, path) => {
      bodies.push([path, body]);
      if (path === '/status') return { connected: false, models: [] };
      if (path === '/refresh') return { connected: true, warning: 'DO_NOT_FORWARD', models: [] };
      if (path === '/quotas') return { quotas: [{ status: 'ok' }, { status: 'unavailable' }] };
      if (path === '/today') return { today: null, unsaved: false };
      if (path === '/activity') return { days: [] };
      if (path === '/edit') return { connected: true, models: [] };
      return { ok: true, data: { configured: true, ok: true, usage: { windows: {} } } };
    });
    const [entry] = await readdir(dir);
    const metadata = JSON.parse(await readFile(join(dir, entry)));
    assert.deepEqual(Object.keys(metadata), ['socket']);
    assert.equal((await stat(join(dir, entry))).mode & 0o777, 0o600);
    assert.equal((await stat(metadata.socket)).mode & 0o777, 0o600);
    const token = 'synthetic-service-token';
    service = startService({ OPENCHAMBER_SERVICE_DATA_DIR: dir, OPENCHAMBER_SERVICE_PORT: '0', OPENCHAMBER_SERVICE_TOKEN: token, HOME: dir });
    await once(service, 'listening');
    const url = `http://127.0.0.1:${service.address().port}`;
    assert.equal((await fetch(`${url}/health`)).status, 401);
    assert.equal((await fetch(`${url}/health`, { headers: { authorization: `Bearer ${token}` } })).status, 200);
    const input = { v: 1, requestId: 'fixture', method: 'usage.read', provider: quotaProvider, input: { credentials: { vendor: { key: 'DO_NOT_FORWARD' } } } };
    const response = await fetch(`${url}/quota`, { method: 'POST', headers: { authorization: `Bearer ${token}` }, body: JSON.stringify(input) });
    assert.equal((await response.json()).ok, true);
    assert.deepEqual(bodies, [['/quota', { v: 1, method: 'usage.read', provider: quotaProvider }]]);
    const invalid = await fetch(`${url}/quota`, { method: 'POST', headers: { authorization: `Bearer ${token}` }, body: JSON.stringify({ ...input, provider: 'openai' }) });
    assert.equal((await invalid.json()).ok, false);
    assert.equal(bodies.length, 1);
    const fields = { id: 'glm-test', name: 'Work', context: 16000 };
    const request = { method: 'POST', body: JSON.stringify({ ...input, ...fields }) };
    assert.equal((await fetch(url + '/edit', request)).status, 401);
    for (const path of ['/status', '/refresh', '/quotas', '/today', '/activity', '/edit']) {
      const res = await fetch(url + path, { ...request, headers: { authorization: `Bearer ${token}` } });
      assert.equal(res.status, 200);
      assert.deepEqual(bodies.at(-1), [path, path === '/edit' ? fields : {}]);
    }
    assert.equal((await fetch(url + '/export', request)).status, 401);
    const auth = { ...request, headers: { authorization: `Bearer ${token}` } };
    assert.equal((await fetch(url + '/diagnostics', auth)).status, 404);
    assert.equal((await fetch(url + '/overview', auth)).status, 404);
    const exported = await fetch(url + '/export', { ...auth, body: JSON.stringify({ file: join(dir, 'models.json'), ...input }) });
    assert.equal(exported.status, 200);
    const { file } = await exported.json();
    assert.ok(file.startsWith(join(dir, 'Downloads', 'Turngate-')) && file.endsWith('.log'));
    assert.equal((await stat(file)).mode & 0o777, 0o600);
    const log = await readFile(file, 'utf8');
    assert.match(log, /operation=activity result=ok http=200/);
    assert.match(log, /operation=status result=unavailable http=200/);
    assert.match(log, /operation=refresh result=fallback http=200/);
    assert.match(log, /operation=quotas result=partial http=200/);
    assert.match(log, /operation=today result=unavailable http=200/);
    for (const secret of [token, 'DO_NOT_FORWARD', 'Work', 'glm-test', dir]) assert.ok(!log.includes(secret));
    assert.equal(bodies.length, 7);
    assert.equal((await readFile(join(dir, entry), 'utf8')).includes(token), false);
  } finally {
    if (service) await new Promise(resolve => service.close(resolve));
    await closeIPC?.();
    await rm(dir, { recursive: true, force: true });
  }
});

test('a locked log does not hold the event loop and overflow is counted', async t => {
  const dir = await temp();
  const log = new Diagnostics(dir);
  t.after(async () => {
    await log.close();
    await rm(dir, { recursive: true, force: true });
  });
  await log.export(dir);
  const db = new DatabaseSync(join(dir, 'runtime.sqlite'));
  try {
    db.exec('BEGIN IMMEDIATE');
    log.add('chat', 'ok', 200);
    // Only a responsive main thread can release this lock before SQLite's
    // busy timeout. A synchronous writer would drop the first event.
    await new Promise(resolve => setImmediate(resolve));
    db.exec('ROLLBACK');
    await log.export(dir);
    assert.equal(db.prepare("SELECT sum(count) AS n FROM runtime WHERE scope='chat'").get().n, 1);
    for (let i = 0; i < 1100; ++i) log.add('responses', 'ok', 200);
    await log.export(dir);
    const count = scope => db.prepare('SELECT sum(count) AS n FROM runtime WHERE scope=?').get(scope).n;
    assert.ok(count('storage') > 0);
    assert.equal(count('responses') + count('storage'), 1100);
  } finally { db.close(); }
});

test('private rolling diagnostics retain classified operations across workspaces and restarts for 72 hours', async t => {
  const dir = await temp();
  t.after(() => rm(dir, { recursive: true, force: true }));
  t.mock.timers.enable({ apis: ['Date'], now: Date.parse('2026-12-25T12:00:00Z') });
  const hour = 3600_000;
  const old = new Diagnostics(dir);
  old.add('setup', 'missing');
  await old.close();
  t.mock.timers.tick(2 * hour);
  const first = new Diagnostics(dir), second = new Diagnostics(dir);
  t.after(() => second.close());
  first.add('chat', 'reset', 502, 30, 10);
  first.add('chat', 'reset', 502, 70, 16);
  first.add(key, 'ok');
  first.add('catalog', key);
  first.add('chat', 'reset', key);
  first.add('chat', 'ok', 200, key);
  const privateID = 'gpt-5.4-private-customer';
  first.inventory([
    { id: 'gpt-6.1-sol' }, { id: key }, { id: privateID }, { id: 'glm-5.3-flash', hidden: true, alias: key },
    { id: 'deepseek-v4-pro' }, { id: 'gpt-6.2-astra' }, { id: 'gpt-6.2-astra-ultrafast', hidden: true },
  ]);
  first.add('responses', 'ok', 200, 60, 30, 'gpt-6.2-astra', 'ultrafast');
  first.add('responses', 'ok', 200, 40, 20, 'gpt-6.2-astra', key);
  first.add('chat', 'http', 429, 80, 75, 'deepseek-v4-pro');
  first.add('responses', 'ok', 200, 50, 25, privateID);
  for (const unknown of [key, 'gpt-5.4-unknown', ['deepseek-v4-pro', key]]) {
    first.add('responses', 'http', 503, 4, 3, unknown);
  }
  await first.close();
  t.mock.timers.tick(71 * hour);
  second.add('refresh', 'ok', 200, 12);
  const home = await temp();
  t.after(() => rm(home, { recursive: true, force: true }));
  await second.export(home);
  const db = join(dir, 'runtime.sqlite');
  assert.equal((await stat(db)).mode & 0o777, 0o600);
  for (const file of await readdir(dir)) {
    const stored = await readFile(join(dir, file));
    assert.ok(!stored.includes(key) && !stored.includes(privateID), 'Unexpected private value in log storage');
  }
  const check = new DatabaseSync(db);
  t.after(() => check.close());
  // A corrupted local row may not turn into arbitrary text in the export.
  check.prepare("UPDATE runtime SET scope=? WHERE scope='refresh'").run(key);
  second.add('today', 'ok', 200, 12);
  const { file } = await second.export(dir);
  const text = await readFile(file, 'utf8');
  assert.match(text, /Turngate Connector v\d.*72h/s);
  assert.match(text, /operation=chat result=reset http=502 count=2 avg_ms=50 max_ms=70 headers_avg_ms=13 headers_max_ms=16/);
  assert.match(text, /visible=5\/7 models=gpt-6.1-sol,custom,custom,~glm-5.3-flash,deepseek-v4-pro,gpt-6.2-astra,~gpt-6.2-astra-ultrafast/);
  assert.match(text, /operation=responses result=ok http=200 .*headers_max_ms=30 model=gpt-6\.2-astra-ultrafast\n/);
  assert.match(text, /operation=responses result=ok http=200 .*headers_max_ms=20 model=gpt-6\.2-astra\n/);
  assert.match(text, /operation=chat result=http http=429 .* model=deepseek-v4-pro/);
  assert.match(text, /operation=responses result=ok http=200 .*headers_max_ms=25\n/);
  assert.match(text, /operation=responses result=http http=503 count=3 /);
  assert.ok(!text.includes('gpt-5.4-unknown'));
  assert.match(text, /operation=today result=ok/);
  assert.equal(new Set(text.match(/instance=[a-f0-9]+/g)).size, 2);
  assert.ok(!text.includes(key) && !text.includes(privateID) && !text.includes('operation=setup'));
  assert.equal(check.prepare("SELECT count(*) AS n FROM runtime WHERE scope='setup'").get().n, 0);
  t.mock.timers.tick(2 * hour);
  const again = await second.export(dir);
  assert.notEqual(again.file, file);
  assert.ok(!(await readFile(again.file, 'utf8')).includes('operation=chat'));
  assert.equal(await readFile(file, 'utf8'), text);
});

test('unsafe log storage does not break normal operations or overwrite files', async t => {
  const dir = await temp();
  t.after(() => rm(dir, { recursive: true, force: true }));
  const other = join(dir, 'other');
  await writeFile(other, 'unchanged', { mode: 0o600 });
  await symlink(other, join(dir, 'runtime.sqlite'));
  const log = new Diagnostics(dir);
  log.add('setup', 'local');
  await assert.rejects(log.export(dir));
  await log.close();
  assert.equal(await readFile(other, 'utf8'), 'unchanged');
  await rm(join(dir, 'runtime.sqlite'));
  const healthy = new Diagnostics(dir);
  await assert.rejects(healthy.export('relative'));
  await assert.rejects(healthy.export(other));
  await healthy.close();
  assert.equal(await readFile(other, 'utf8'), 'unchanged');
});

test('page scope survives workspace changes and is isolated to one OpenChamber instance', async () => {
  const root = await temp();
  const first = join(root, 'instance-one');
  const other = join(root, 'instance-two');
  const previousRoot = process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR;
  const cleanups = [];
  async function open(dir, entry = plugin) {
    process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR = dir;
    const { ctx } = transportContext({});
    const close = await entry.setup(ctx);
    cleanups.push(close);
    return { close };
  }
  const read = dir => call(join(dir, 'guest-data', 'turngate-connector'), {}, '/week');
  try {
    const original = await open(first);
    const { scope } = await read(first);
    const { default: secondEntry } = await import('./dist/plugin/index.js?second-location');
    const newer = await open(first, secondEntry);
    assert.equal((await read(first)).scope, scope);
    await original.close();
    assert.equal((await read(first)).scope, scope);
    await newer.close();
    await open(first);
    assert.equal((await read(first)).scope, scope);
    await open(other);
    assert.notEqual((await read(other)).scope, scope);
  } finally {
    for (const close of cleanups) await close();
    if (previousRoot === undefined) delete process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR;
    else process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR = previousRoot;
    await rm(root, { recursive: true, force: true });
  }
});

test('Usage remains available after closing either workspace and skips an orphaned IPC socket', async t => {
  const dir = await temp();
  t.after(() => rm(dir, { recursive: true, force: true }));
  const open = id => listen(dir, async () => ({ ok: true, data: { id } }));
  const first = await open('first');
  const second = await open('second');
  t.after(first);
  t.after(second);
  const current = async () => (await call(dir, {})).data.id;
  assert.equal(await current(), 'second');
  await second();
  assert.equal(await current(), 'first');
  const third = await open('third');
  t.after(third);
  await first();
  assert.equal(await current(), 'third');
  const [entry] = await readdir(dir);
  const orphan = await readFile(join(dir, entry));
  await third();
  assert.deepEqual(await readdir(dir), []);
  const fourth = await open('fourth');
  t.after(fourth);
  // Represent an unclean exit that left just the newer registration.
  const stale = entry.replace(/\d+/, '99999999999999999999');
  await writeFile(join(dir, stale), orphan, { mode: 0o600 });
  assert.equal(await current(), 'fourth');
  await fourth();
  await assert.rejects(call(dir, {}));
});

test('native adapters use only an ephemeral loopback credential; Usage and discovery keep the paired key private', async () => {
  const dir = await temp();
  const previousFetch = globalThis.fetch;
  const previousRoot = process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR;
  const observed = [];
  const { ctx, transforms, hooks, methods, shellHooks } = transportContext();
  let cleanup, reloads = 0, variable;
  ctx.provider.reload = async () => { reloads++; };
  const target = 'http://127.0.0.1:43521/v1';
  globalThis.fetch = fixtureFetch({}, observed, target);
  process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR = dir;
  try {
    let localToken;
    cleanup = await plugin.setup(ctx, async (_, paired, token) => {
      assert.equal(paired, key);
      localToken = token;
      return { baseURL: target, async close() {} };
    });
    const published = [];
    transforms[0]({ get: () => undefined, add: provider => published.push(provider) });
    assert.equal(published.length, 1);
    assert.ok(typeof localToken === 'string' && localToken.length >= 32 && localToken !== key);
    variable = methods.get(published[0].info.id).names[0];
    for (const { info, models, sourceConnection } of published) {
      assert.equal(models.length, 3);
      assert.deepEqual(methods.get(info.id), { type: 'env', names: [variable] });
      assert.deepEqual(sourceConnection, { type: 'env', name: variable });
    }
    assert.equal(process.env[variable], localToken);
    const shell = { env: { [variable]: localToken, KEEP: 'unrelated' } };
    shellHooks[0](shell);
    assert.deepEqual(shell.env, { KEEP: 'unrelated' });
    for (const secret of [key, localToken]) assert.ok(!JSON.stringify(published).includes(secret));
    assert.ok(!Object.values(process.env).includes(key));
    assert.equal(reloads, 1);
    assert.deepEqual(hooks.map(h => h.name), ['retry', 'context']);
    for (const { name, fn, options } of hooks.filter(h => h.name === 'retry')) {
      assert.equal(name, 'retry');
      assert.equal(options.providerID, 'turngate');
      const event = { decision: { retry: true, delay: 1000 } };
      fn(event);
      assert.deepEqual(event.decision, { retry: false });
    }
    const bridgeDir = join(dir, 'guest-data', 'turngate-connector');
    const data = await call(bridgeDir, { v: 1, method: 'usage.read', provider: quotaProvider });
    assert.equal(data.data.usage.windows.DeepSeek.valueLabel, '¥10.00');
    const log = new Diagnostics(bridgeDir);
    const report = await readFile((await log.export(dir)).file, 'utf8');
    await log.close();
    assert.match(report, /operation=glm result=unavailable/);
    assert.match(report, /operation=retry result=disabled/);
    for (const secret of [key, localToken, target, '10.00 CNY', '¥10.00', 'glm-test']) assert.ok(!report.includes(secret));
    assert.equal((await readdir(bridgeDir)).filter(name => name.startsWith('bridge-')).length, 1);
    assert.ok(observed.every(({ url }) => [`${target}/models`, `${target}/quota`, `${target}/usage`].includes(url)));
    assert.ok(observed.every(({ options }) => options.headers.authorization === `Bearer ${key}`));
    await cleanup();
    assert.equal(process.env[variable], undefined);
  } finally {
    await cleanup?.();
    globalThis.fetch = previousFetch;
    if (previousRoot === undefined) delete process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR;
    else process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR = previousRoot;
    await rm(dir, { recursive: true, force: true });
  }
});

function transportContext(options = { gatewayURL: 'local', apiKey: key }) {
  const tools = new Map(), toolHooks = new Map();
  const transforms = [], hooks = [], shellHooks = [];
  const methods = new Map();
  const events = new EventEmitter();
  let integration;
  let disposed = 0;
  const registration = () => ({ dispose: async () => { disposed++; } });
  return {
    tools, toolHooks, transforms, methods, hooks, shellHooks, disposed: () => disposed,
    emit: event => new Promise(done => assert.ok(events.emit('event', event, done))),
    ctx: {
      options,
      tool: {
        hook: async (name, fn) => { toolHooks.set(name, fn); return registration(); },
        transform: async fn => {
          fn({ add: tool => tools.set(tool.name, tool) });
          return registration();
        },
      },
      integration: {
        transform: async fn => {
          integration = fn;
          return registration();
        },
      },
      provider: {
        transform: async fn => {
          // The V2 catalog resolves both transforms lazily on each read.
          transforms.push(editor => {
            methods.clear();
            integration({ method: { update({ integrationID, method }) { methods.set(integrationID, method); } }, update: (_, edit) => edit({}) });
            fn(editor);
          });
          return registration();
        },
        reload: async () => {},
      },
      event: {
        async *subscribe({ types, signal }) {
          for await (const [event, done] of on(events, 'event', { signal })) {
            if (types.includes(event.type)) yield event;
            done();
          }
        },
      },
      model: {
        async list() {
          const providers = [];
          transforms[0]({ get: () => undefined, add: p => providers.push(p) });
          return { data: providers.flatMap(p => p.models) };
        },
      },
      session: { hook: async (name, fn, options) => { hooks.push({ name, fn, options }); return registration(); } },
      shell: { hook: async (name, fn) => { assert.equal(name, 'create.before'); shellHooks.push(fn); return registration(); } },
    },
  };
}

async function modelWorkspaces(t, ...contexts) {
  const root = await temp();
  const dir = join(root, 'guest-data', 'turngate-connector');
  const previous = process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR;
  const close = [];
  process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR = root;
  t.after(async () => {
    await Promise.all(close.map(fn => fn()));
    if (previous === undefined) delete process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR;
    else process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR = previous;
    await rm(root, { recursive: true, force: true });
  });
  const source = { '/models': { data: routes.slice(2) } };
  const observed = [];
  t.mock.method(globalThis, 'fetch', fixtureFetch(source, observed));
  for (const ctx of contexts) close.push(await plugin.setup(ctx, async () => ({ baseURL, async close() {} })));
  const page = (path, input = {}) => call(dir, input, path);
  return { close, dir, source, observed, page };
}

test('unpinned Code Mode tools refresh the picker and retain partial usage without exposing credentials', async t => {
  const { ctx, tools, hooks } = transportContext();
  const { source, observed, page } = await modelWorkspaces(t, ctx);
  const system = [];
  hooks.find(h => h.name === 'context').fn({ system, sessionID: 'one', model: { providerID: 'turngate', id: 'deepseek-test' } });
  async function invoke(name, input = {}) {
    const tool = tools.get(name);
    assert.deepEqual(tool.options, { codemode: true, pinned: false });
    assert.ok(system.some(part => part.text.includes(name)));
    const { content } = await tool.execute(input);
    assert.ok(!content.includes(key));
    return JSON.parse(content);
  }
  source['/models'] = { data: routes };
  const refreshed = await invoke('turngate_refresh_models');
  assert.equal(refreshed.connected, true);
  assert.equal(refreshed.models.length, routes.length);
  assert.equal((await ctx.model.list()).data.length, routes.length);
  source['/models'] = new Error(key);
  const stale = await invoke('turngate_refresh_models');
  assert.ok(stale.warning);
  assert.deepEqual(stale.models, refreshed.models);
  source['/usage/today'] = { today: usage.today, unsaved: true, days: { [usage.today]: usage.days[usage.today] } };
  const beforeToday = observed.length;
  assert.equal((await invoke('turngate_get_today_usage')).today.Calls, 3);
  assert.deepEqual(observed.slice(beforeToday).map(r => r.url), [`${baseURL}/usage/today`]);
  const before = observed.length;
  const plans = await invoke('turngate_get_quotas');
  assert.equal(plans.available, true);
  assert.equal(plans.quotas.find(q => q.label === 'GLM').status, 'unavailable');
  assert.equal(plans.quotas.find(q => q.label === 'DeepSeek').windows.quota_CNY.valueLabel, '10.00 CNY');
  assert.deepEqual(observed.slice(before).map(r => r.url), [`${baseURL}/quota`]);
  const quotaReads = observed.filter(r => r.url.endsWith('/quota')).length;
  assert.equal((await invoke('turngate_get_quotas')).quotas.length, plans.quotas.length);
  assert.equal(observed.filter(r => r.url.endsWith('/quota')).length, quotaReads);
  source['/usage'] = { ...usage, unsaved: true };
  const daily = await invoke('turngate_get_usage');
  assert.equal(daily.today.Calls, 3);
  assert.equal(daily.unsaved, true);
  assert.deepEqual(daily.quotas, plans.quotas);
  const calendar = await invoke('turngate_get_daily_activity');
  assert.equal(calendar.items.length, 7);
  assert.equal(calendar.items.at(-1).known, false);
  assert.deepEqual(calendar.items[0], { date: usage.today, value: 3, known: true, tokens: 120, measured: 2 });
  assert.deepEqual(calendar.summary.today, daily.today);
  assert.equal(calendar.summary.unsaved, true);
  const calendarNext = await invoke('turngate_get_daily_activity', { offset: calendar.page.nextOffset, limit: 2 });
  assert.equal(calendarNext.items.length, 2);
  assert.ok(calendarNext.items[0].date < calendar.items.at(-1).date);
  assert.equal(calendarNext.page.nextOffset, 9);

  const dates = calendar.items.toReversed().map(day => day.date);
  source['/week'] = { today: usage.today, days: Object.fromEntries(dates.map(date => [date, {}])) };
  source['/week'].days[usage.today] = { gpt: { ...usage.days[usage.today].gpt, TPS: 42, QPM: 2, TTFT: 300 } };
  const weekly = await invoke('turngate_get_weekly_usage', { limit: 1 });
  assert.equal(weekly.items[0].date, usage.today);
  assert.equal(weekly.page.total, 7);
  assert.deepEqual(weekly.items[0].vendors.gpt, { tokens: 120, metrics: [30, 42, 2, 300] });
  source['/week/today'] = { today: usage.today, days: { [usage.today]: source['/week'].days[usage.today] } };
  assert.equal((await invoke('turngate_get_weekly_usage', { breakdown: 'models' })).items, null);
  source['/week'].modelCache = source['/week/today'].modelCache = true;
  source['/week'].days[usage.today].gpt.modelCache = {
    models: { 'gpt-test': { inputTokens: 80, cachedTokens: 30 }, 'zero-cache': { inputTokens: 10, cachedTokens: 0 } },
    unattributedInputTokens: 10,
  };
  const modelCache = await invoke('turngate_get_weekly_usage', { breakdown: 'models', limit: 1 });
  assert.deepEqual(modelCache.items, [{
    date: usage.today, vendor: 'gpt', model: 'gpt-test', inputTokens: 80, cachedTokens: 30, cacheHitPercent: 37.5,
  }]);
  assert.deepEqual(modelCache.coverageGaps, [{ date: usage.today, vendor: 'gpt', unattributedInputTokens: 10 }]);
  const nextModel = await invoke('turngate_get_weekly_usage', { breakdown: 'models', offset: modelCache.page.nextOffset });
  assert.equal(nextModel.items[0].cacheHitPercent, 0);
  assert.equal(nextModel.page.nextOffset, null);

  source['/tools'] = { unsaved: true, tools: dates.map(date => ({
    date, requests: 2, complete: 1, partial: 0, unavailable: 0, unsupported: 0, pending: 0, untracked: 1,
    withTools: 1, multiple: 0, calls: { skill: 1 }, skills: { 'test-skill': 1 }, models: { 'gpt-test': 1 },
  })) };
  const [agent, panel] = await Promise.all([invoke('turngate_get_activity'), page('/tools')]);
  assert.equal(agent.breakdown, 'coverage');
  assert.equal(agent.items[0].requests, panel.tools.at(-1).requests);
  assert.equal(agent.items[0].skills, undefined);
  assert.equal(agent.unsaved, panel.unsaved);
  const skills = await invoke('turngate_get_activity', { breakdown: 'skills', offset: 6, limit: 1 });
  assert.deepEqual(skills.items, [{ date: dates[0], name: 'test-skill', count: 1 }]);
  assert.equal(skills.page.nextOffset, null);

  source['/usage/today'] = new Error(key);
  source['/usage'] = new Error(key);
  const partial = await invoke('turngate_get_usage');
  assert.equal(partial.today, null);
  assert.deepEqual(partial.quotas, daily.quotas);
  assert.equal((await invoke('turngate_get_daily_activity')).items, null);
  source['/week/today'] = new Response(key, { status: 403 });
  assert.equal((await invoke('turngate_get_weekly_usage')).items, null);
  source['/tools'] = new Response(key, { status: 404 });
  assert.equal((await invoke('turngate_get_activity')).items, null);
  source['/quota'] = new Error(key);
  assert.equal((await invoke('turngate_get_quotas', { fresh: true })).available, false);
  source['/quota'] = {};
  assert.deepEqual(await invoke('turngate_get_quotas'), { available: true, quotas: [] });
  t.mock.timers.enable({ apis: ['setTimeout'] });
  const vendor = Promise.withResolvers();
  source['/quota'] = new Response(new ReadableStream({
    async start(controller) {
      await vendor.promise;
      controller.enqueue(new TextEncoder().encode(JSON.stringify(quota)));
      controller.close();
    },
  }));
  const beforeSlow = observed.length;
  const pending = invoke('turngate_get_quotas');
  t.mock.timers.tick(1500);
  assert.deepEqual(await pending, { available: false, quotas: [], pending: true });
  const fresh = invoke('turngate_get_quotas', { fresh: true });
  vendor.resolve();
  assert.deepEqual((await fresh).quotas, plans.quotas);
  assert.deepEqual(observed.slice(beforeSlow).map(r => r.url), [`${baseURL}/quota`]);
  assert.ok(observed.every(r => r.url.startsWith(baseURL) && !r.options.body));
});

test('delegation maps the effective agent config per session, including implicit models, nesting and switches', async t => {
  const { ctx, hooks, toolHooks, emit } = transportContext();
  const native = { providerID: 'openai', id: 'gpt-test-fast', variant: 'high' };
  const root = { providerID: 'turngate', id: 'deepseek-test', variant: 'low' };
  const agents = { general: { model: native }, build: { model: { ...native, id: 'gpt-test', variant: 'medium' } } };
  ctx.agent = { get: async ({ agentID }) => ({ data: agents[agentID] ?? {} }) };
  const sessions = { other: { model: native }, resumed: { model: root, agent: 'explore' } };
  ctx.session.get = async ({ sessionID }) => sessions[sessionID] ?? {};
  ctx.session.context = async () => [
    { id: 'dispatch', type: 'assistant', model: root },
    { id: 'later', type: 'assistant', model: native },
  ];
  ctx.model.list = async () => ({ data: [native, ...Object.values(agents).map(({ model }) => ({
    ...model, providerID: 'turngate', variants: [{ id: model.variant }],
  }))] });
  await modelWorkspaces(t, ctx);
  function select(sessionID, model) {
    const system = [];
    hooks.find(h => h.name === 'context').fn({ sessionID, model, system });
    return system.map(part => part.text).join('\n');
  }
  async function launch(sessionID, tool, input, messageID = 'dispatch') {
    const event = { sessionID, messageID, tool, input };
    await toolHooks.get('execute.before')(event);
    return event.input;
  }
  assert.match(select('root', root), /subagents.*turngate\//i);
  assert.doesNotMatch(select('other', native), /subagent|session\.create/i);
  const task = { agent: 'general', description: 'Nested lookup', prompt: 'test' };
  const [mapped, untouched] = await Promise.all(['root', 'other'].map(id => launch(id, 'subagent', task)));
  assert.deepEqual(mapped, { ...task, model: 'turngate/gpt-test-fast#high' });
  assert.deepEqual(untouched, task);
  assert.equal(agents.general.model.providerID, 'openai');
  assert.deepEqual(await launch('reloaded', 'subagent', task), mapped);
  assert.deepEqual(await launch('reloaded', 'subagent', task, 'later'), task);
  select('child', { ...native, providerID: 'turngate' });
  const create = { action: 'session.create', parameters: { agent: 'build', ownWork: true, prompt: 'test' } };
  assert.deepEqual(await launch('child', 'openchamber', create), {
    action: 'session.create', parameters: { ...create.parameters, model: 'turngate/gpt-test', variant: 'medium' },
  });
  assert.deepEqual(await launch('root', 'opencode_session_create', { title: 'Child' }),
    { title: 'Child', model: 'turngate/deepseek-test#low' });
  assert.deepEqual(await launch('root', 'openchamber', { action: 'session.create', lead: true }),
    { action: 'session.create', lead: true, model: 'turngate/deepseek-test', variant: 'low' });
  const follow = { ...task, agent: 'explore', sessionID: 'resumed' };
  assert.deepEqual(await launch('root', 'subagent', follow), follow);
  assert.equal((await launch('root', 'subagent', { ...follow, agent: 'general' })).model, mapped.model);
  const send = { action: 'session.send', parameters: { sessionId: 'other', prompt: 'test' } };
  assert.deepEqual(await launch('root', 'openchamber', send), send);
  sessions.root = { model: root };
  select('root', native);
  assert.deepEqual(await launch('root', 'subagent', task), task);
  await emit({ type: 'session.execution.succeeded', data: { sessionID: 'root' } });
  assert.deepEqual(await launch('root', 'subagent', task), mapped);
});

test('explicit model overrides stay on Turngate; unavailable agent defaults inherit without Persistent', async t => {
  const { ctx, toolHooks } = transportContext();
  const model = { providerID: 'turngate', id: 'gpt-test', variant: 'persistent' };
  ctx.session.get = async () => ({ model });
  ctx.agent = { get: async () => ({ data: { model: { providerID: 'openai', id: 'hidden' } } }) };
  await modelWorkspaces(t, ctx);
  async function select(tool, input) {
    const event = { sessionID: 'restored', messageID: 'dispatch', tool, input };
    await toolHooks.get('execute.before')(event);
    return event.input;
  }
  assert.equal((await select('subagent', { agent: 'general', model: '' })).model, 'turngate/gpt-test');
  ctx.agent.get = async () => { throw Error('Agent registry unavailable'); };
  assert.equal((await select('subagent', { agent: 'general' })).model, 'turngate/gpt-test');
  const explicit = 'openai/gpt-test-ultrafast#high';
  assert.equal((await select('subagent', { agent: 'general', model: explicit })).model, 'turngate/gpt-test-ultrafast#high');
  assert.equal((await select('opencode_session_create', { model: 'other/unknown' })).model, 'turngate/unknown');
  const input = { action: 'session.create', model: explicit, parameters: { variant: 'low', lead: true } };
  assert.deepEqual((await select('openchamber', input)).parameters, {
    model: 'turngate/gpt-test-ultrafast', variant: 'low', lead: true,
  });
  const flat = { action: 'session.create', model: 'turngate/gpt-test#high' };
  assert.deepEqual(await select('openchamber', flat), { ...flat, model: 'turngate/gpt-test', variant: 'high' });
  await assert.rejects(select('openchamber', { action: 'session.create', parameters: { model: 'openai/', prompt: 'test' } }),
    /Missing Turngate model ID/);
});

test('a restarted workspace shows scoped cached models before the live catalog and removes revoked access', async t => {
  const first = transportContext(), next = transportContext();
  const { close, page } = await modelWorkspaces(t, first.ctx);
  assert.equal((await page('/status')).models.length, 1);
  assert.equal((await page('/edit', { id: 'deepseek-test', name: 'Work' })).models[0].alias, 'Work');
  await close[0]();
  const pending = Promise.withResolvers();
  t.mock.method(globalThis, 'fetch', async () => pending.promise);
  const start = ctx => plugin.setup(ctx, async () => ({ baseURL, async close() {} })).then(fn => close.push(fn));
  const ready = start(next.ctx);
  try {
    await t.waitFor(async () => {
      assert.equal(close.length, 2);
      assert.deepEqual((await next.ctx.model.list()).data.map(m => m.name), ['Work']);
    }, { timeout: 1000 });
    assert.equal((await page('/status')).models[0].alias, 'Work');
  } finally {
    pending.resolve(Response.json({ data: routes.slice(1, 2) }));
    await ready;
  }
  await t.waitFor(async () => assert.deepEqual((await next.ctx.model.list()).data.map(m => m.id), ['glm-test']));
  globalThis.fetch.mock.mockImplementation(async () => new Response(null, { status: 403 }));
  assert.equal((await page('/refresh')).connected, false);
  assert.deepEqual((await next.ctx.model.list()).data, []);
  await close[1]();
  globalThis.fetch.mock.mockImplementation(async () => { throw Error('offline'); });
  const revoked = transportContext();
  await start(revoked.ctx);
  assert.deepEqual((await revoked.ctx.model.list()).data, []);
});

test('a new workspace recovers its picker after first discovery times out without a manual refresh', async t => {
  const first = transportContext(), next = transportContext({ gatewayURL: 'local', apiKey: key + '2' });
  const { page, close, observed } = await modelWorkspaces(t, first.ctx);
  const fetch = globalThis.fetch;
  let offline = true;
  t.mock.method(globalThis, 'fetch', async (...args) => {
    if (offline) throw new DOMException('Timeout', 'TimeoutError');
    return fetch(...args);
  });
  close.push(await plugin.setup(next.ctx, async () => ({ baseURL, async close() {} })));
  assert.deepEqual((await next.ctx.model.list()).data, []);
  assert.equal((await page('/status')).retrying, true);
  offline = false;
  await t.waitFor(async () => {
    assert.deepEqual((await next.ctx.model.list()).data.map(m => m.id), ['deepseek-test']);
    assert.equal((await page('/status')).connected, true);
  }, { timeout: 3000 });
  assert.equal(observed.length, 2);
});

test('manual refresh recovers a changed picker after a temporary provider reload failure', async t => {
  const { ctx } = transportContext();
  const list = ctx.model.list;
  let cached, unavailable = false;
  ctx.model.list = async () => cached ??= await list();
  ctx.provider.reload = async () => {
    if (unavailable) throw Error('temporary failure');
    cached = undefined;
  };
  const { source, page } = await modelWorkspaces(t, ctx);
  const ids = async () => (await ctx.model.list()).data.map(m => m.id);
  assert.deepEqual(await ids(), ['deepseek-test']);
  source['/models'] = { data: routes.slice(1) };
  unavailable = true;
  await assert.rejects(page('/refresh'));
  unavailable = false;
  const refreshed = await page('/refresh');
  assert.deepEqual(refreshed.models.map(m => m.id), ['glm-test', 'deepseek-test']);
  assert.deepEqual(await ids(), ['glm-test', 'deepseek-test']);
});

test('model refresh and private preferences reach other workspaces and survive closing the newest one', async t => {
  const first = transportContext(), second = transportContext();
  const { close, dir, source, observed, page } = await modelWorkspaces(t, first.ctx, second.ctx);
  const otherModels = async () => (await first.ctx.model.list()).data;
  assert.deepEqual((await otherModels()).map(m => m.id), ['deepseek-test']);
  source['/models'] = { data: routes.slice(1), stale: ['deepseek', 'private-detail'] };
  const original = await page('/refresh');
  const ids = routes.slice(1).map(route => route.id);
  assert.deepEqual(original.models.map(m => m.id), ids);
  assert.match(original.warning, /DeepSeek/);
  assert.ok(!original.warning.includes('private-detail'));
  await t.waitFor(async () => assert.deepEqual((await otherModels()).map(m => m.id), ids), { timeout: 3000 });
  assert.ok(observed.every(({ url }) => url === `${baseURL}/models`));
  assert.deepEqual([...second.methods.keys()], ['turngate']);
  const [id] = ids;
  const file = join(dir, 'models.json');
  const edit = input => page('/edit', { id, ...input });
  const changed = await edit({ name: '  Work  ', context: 16000 });
  assert.equal(changed.models[0].alias, 'Work');
  await t.waitFor(async () => {
    const [model] = await otherModels();
    assert.equal(model.name, 'Work');
    assert.equal(model.limit.context, 16000);
  }, { timeout: 3000 });
  for (const invalid of [{ context: 8191 }, { context: 32769 }, { context: 12000.5 },
    { name: key }, { name: 'a\nb' }, { id: 'absent' }]) {
    assert.ok((await edit({ name: '', ...invalid })).error);
  }
  assert.equal((await stat(file)).mode & 0o777, 0o600);
  assert.deepEqual(JSON.parse(await readFile(file)), { [id]: { alias: 'Work', context: 16000 } });
  await edit({ hidden: true });
  await t.waitFor(async () => assert.deepEqual((await otherModels()).map(m => m.id), [ids[1]]), { timeout: 3000 });
  await close[1]();
  assert.equal((await page('/status')).models[0].hidden, true);
  await edit({ id: '*', hidden: false });
  assert.equal((await otherModels())[0].name, 'Work');
  assert.deepEqual((await edit({ name: '', context: null })).models, original.models);
  assert.deepEqual(JSON.parse(await readFile(file)), {});

  source['/models'] = Error('upstream details');
  const stale = await page('/refresh');
  assert.ok(stale.connected && stale.warning && !stale.warning.includes('upstream details'));
  assert.deepEqual(stale.models, original.models);
  source['/models'] = new Response('upstream details', { status: 401 });
  const revoked = await page('/refresh');
  assert.equal(revoked.connected, false);
  assert.ok(!revoked.retrying);
  assert.deepEqual(revoked.models, []);
  assert.deepEqual(await otherModels(), []);
  assert.equal(first.methods.size, 0);
});

test('transport options and original device key bind discovery, native providers and Usage to the same returned URL', async () => {
  const dir = await temp();
  const savedFetch = globalThis.fetch;
  const savedRoot = process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR;
  const targetURL = 'http://127.0.0.1:43127/v1';
  const observed = [];
  const options = {
    apiKey: key, relayAddress: 'relay.example.com:443', gatewayServerName: 'host.example.com',
    gatewayCA: '/synthetic/host-ca.pem', gzip: false,
  };
  const context = transportContext(options);
  let closed = 0, cleanup;
  globalThis.fetch = fixtureFetch({}, observed, targetURL);
  process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR = dir;
  try {
    cleanup = await plugin.setup(context.ctx, async (receivedOptions, receivedKey) => {
      assert.equal(receivedOptions, options);
      assert.equal(receivedKey, key);
      return { baseURL: targetURL, close: async () => { closed++; } };
    });
    const providers = [];
    context.transforms[0]({ get: () => undefined, add: provider => providers.push(provider) });
    assert.equal(providers.length, 1);
    assert.equal(providers[0].info.settings.baseURL, targetURL);
    assert.equal(providers[0].models.length, routes.length);
    const native = await call(join(dir, 'guest-data', 'turngate-connector'), { v: 1, method: 'usage.read', provider: quotaProvider });
    assert.equal(native.data.usage.windows['GPT · 5h'].usedPercent, 10);
    assert.deepEqual(observed.map(entry => entry.url).sort(), ['/models', '/quota'].map(path => `${targetURL}${path}`).sort());
    assert.ok(observed.every(entry => entry.options.headers.authorization === `Bearer ${key}`));
    await cleanup();
    await cleanup();
    assert.equal(closed, 1);
    assert.equal(context.disposed(), 7);
  } finally {
    await cleanup?.();
    globalThis.fetch = savedFetch;
    if (savedRoot === undefined) delete process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR;
    else process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR = savedRoot;
    await rm(dir, { recursive: true, force: true });
  }
});

test('initialization failure closes the transport and incomplete remote options never fall back to local plaintext', async () => {
  const dir = await temp();
  const savedFetch = globalThis.fetch;
  const savedRoot = process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR;
  process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR = dir;
  let requests = 0;
  globalThis.fetch = async () => { requests++; throw Error('Unexpected discovery'); };
  let closed = 0;
  try {
    const failure = transportContext();
    failure.ctx.session.hook = async () => { throw Error('synthetic initialization failure'); };
    await assert.rejects(plugin.setup(failure.ctx, async () => ({
      baseURL: 'http://127.0.0.1:43127/v1', close: async () => { closed++; },
    })), /Turngate initialization failed/);
    assert.equal(closed, 1);
    assert.equal(failure.disposed(), 3);
    for (const method of failure.methods.values()) assert.equal(process.env[method.names[0]], undefined);
    const incomplete = transportContext({ apiKey: key, relayAddress: 'relay.example.com:443' });
    await assert.rejects(plugin.setup(incomplete.ctx), /Turngate initialization failed/);
    assert.equal(incomplete.transforms.length, 0);
    const missing = transportContext({ apiKey: key });
    const close = await plugin.setup(missing.ctx);
    for (const tool of missing.tools.values()) {
      assert.deepEqual(JSON.parse((await tool.execute({})).content), { error: 'not_configured' });
    }
    await close();
    const invalidKey = transportContext({ apiKey: 'short' });
    const cleanup = await plugin.setup(invalidKey.ctx, async () => { assert.fail('An invalid key must not open a transport'); });
    const providers = [];
    invalidKey.transforms[0]({ get: () => undefined, add: provider => providers.push(provider) });
    assert.ok(providers.every(provider => provider.models.length === 0));
    await cleanup();
    assert.equal(requests, 0, 'Failed initialization must not discover over a fallback URL');
  } finally {
    globalThis.fetch = savedFetch;
    if (savedRoot === undefined) delete process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR;
    else process.env.OPENCHAMBER_PLUGIN_SECRETS_DIR = savedRoot;
    await rm(dir, { recursive: true, force: true });
  }
});

test('dist is a standalone executable extension with no runtime dependencies or install scripts', async () => {
  const dir = await temp();
  try {
    await cp(new URL('./dist/', import.meta.url), dir, { recursive: true });
    const manifest = JSON.parse(await readFile(join(dir, 'package.json'), 'utf8'));
    for (const field of ['scripts', 'dependencies', 'devDependencies']) assert.equal(manifest[field], undefined);
    assert.deepEqual((await readdir(dir)).sort(), [
      'bridge.js', 'compat', 'compression.js', 'diagnostics-worker.js', 'diagnostics.js', 'gateway.js', 'model-label.js',
      'package.json', 'plugin', 'service.js', 'transport.js', 'usage.js',
      'page', 'turngate.svg', 'turngate-compress', 'THIRD_PARTY_NOTICES',
    ].sort());
    const { panel, providerLogos } = manifest.openchamber.contributes;
    assert.deepEqual(Object.keys(manifest.openchamber.contributes).sort(), ['opencodePlugin', 'page', 'panel', 'providerLogos', 'quota', 'service']);
    const html = await readFile(join(dir, panel.entry), 'utf8');
    assert.match(html, /<title>Turngate<\/title>/);
    for (const [, asset] of html.matchAll(/(?:href|src)="\.\/([^"]+)"/g)) {
      assert.ok((await stat(join(dir, 'page', asset))).size > 0);
    }
    assert.match(await readFile(join(dir, panel.icon), 'utf8'), /<svg /);
    assert.deepEqual(providerLogos, { turngate: panel.icon });
    const notices = await readFile(join(dir, 'THIRD_PARTY_NOTICES'), 'utf8');
    assert.match(notices, /Magpie Connector[\s\S]*lucide-react[\s\S]*klauspost\/compress/);
    assert.match(notices, /@lobehub\/icons[\s\S]*Copyright \(c\) 2023 LobeHub/);
    const options = manifest.openchamber.contributes.opencodePlugin.options;
    assert.deepEqual(options.map(option => option.id), ['gatewayURL', 'apiKey']);
    assert.deepEqual(options.map(option => option.label), ['Gateway domain', 'API Key']);
    assert.equal(options.find(option => option.id === 'apiKey').secret, true);
    assert.ok(options.every(option => option.default === undefined));
    // Listing providers would require stored vendor logins and deliver them to the service.
    assert.deepEqual(manifest.openchamber.contributes.quota.providers, []);
    const run = spawnSync(process.execPath, ['--input-type=module', '-e', `
      for (const file of ['gateway', 'usage', 'bridge', 'service', 'transport', 'plugin/index', 'plugin/models']) {
        await import('./' + file + '.js');
      }
      const {openTransport} = await import('./transport.js');
      const transport = await openTransport({}, ${JSON.stringify(key)});
      if (transport.baseURL !== ${JSON.stringify(baseURL)}) throw Error('Incorrect local address');
      await transport.close();
      const { compressor } = await import('./compression.js');
      const worker = compressor();
      const bytes = Buffer.alloc(10000, 65);
      const compressed = await worker.encode(bytes, 'zstd', AbortSignal.timeout(5000));
      await worker.close();
      const { zstdDecompressSync } = await import('node:zlib');
      if (!compressed || !zstdDecompressSync(compressed).equals(bytes)) throw Error('Missing or invalid Go helper');
    `], { cwd: dir, encoding: 'utf8' });
    assert.equal(run.status, 0, `${run.stdout}\n${run.stderr}`);
  } finally {
    await rm(dir, { recursive: true, force: true });
  }
});

test('manifest and Usage responses conform to the real OpenChamber SDK', {
  skip: !process.env.OPENCHAMBER_SDK_ROOT && 'Set OPENCHAMBER_SDK_ROOT to a local OpenChamber packages/sdk checkout',
}, async () => {
  const sdk = process.env.OPENCHAMBER_SDK_ROOT;
  const manifest = JSON.parse(await readFile(new URL('./dist/package.json', import.meta.url)));
  const results = { ...await readUsage(key, signal(), fixtureFetch()), native: await readNativeUsage(key, signal(), fixtureFetch()) };
  const run = spawnSync('bun', ['-e', `
    import { parseManifest } from ${JSON.stringify(join(sdk, 'src/parse.ts'))};
    import { quotaProviderSchemasV1 } from ${JSON.stringify(join(sdk, 'src/service-provider-schemas.ts'))};
    import { quotaProviderIdOf, resolvePageEntry } from ${JSON.stringify(join(sdk, 'src/manifest.ts'))};
    import { Provider } from ${JSON.stringify(join(sdk, '../web/node_modules/@opencode/schema/dist/provider.js'))};
    import { Model } from ${JSON.stringify(join(sdk, '../web/node_modules/@opencode/schema/dist/model.js'))};
    const input = await Bun.stdin.json();
    const parsed = parseManifest(input.manifest);
    if (!parsed.ok) throw Error(JSON.stringify(parsed));
    const { contributes } = parsed.manifest;
    if (!contributes.panel.entry || resolvePageEntry(contributes) !== contributes.panel.entry) throw Error('Pages must share the side panel entry');
    if (quotaProviderIdOf(contributes.panel.id) !== ${JSON.stringify(quotaProvider)}) throw Error('Incorrect native quota provider ID');
    for (const value of Object.values(input.results)) quotaProviderSchemasV1.usage.parse(value);
    for (const provider of input.providers) {
      Provider.Info.make(provider.info);
      for (const model of provider.models) Model.Info.make(model);
    }
    console.log('Real SDK manifest and quota schemas passed');
  `], { input: JSON.stringify({ manifest, results, providers: [openCode(catalog(routes), baseURL)] }), encoding: 'utf8' });
  assert.equal(run.status, 0, `${run.stdout}\n${run.stderr}`);
  assert.match(run.stdout, /Real SDK manifest and quota schemas passed/);
});
