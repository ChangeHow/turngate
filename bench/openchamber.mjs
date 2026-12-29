// Optional acceptance check against a local OpenChamber source checkout.
// Run with OPENCHAMBER_WEB_ROOT pointing to packages/web. All application
// state, the mounted test vault, and the managed server bundle are disposable.
import assert from 'node:assert/strict';
import { execFileSync, spawn } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { once } from 'node:events';
import { cp, mkdir, readFile, readdir, symlink, writeFile } from 'node:fs/promises';
import { createServer } from 'node:net';
import { dirname, join, resolve } from 'node:path';
import { setTimeout as delay } from 'node:timers/promises';
import { pathToFileURL } from 'node:url';
import { cluster, json, total } from './cluster.mjs';

if (!process.env.OPENCHAMBER_WEB_ROOT) throw Error('Set OPENCHAMBER_WEB_ROOT to the OpenChamber packages/web directory');
const web = resolve(process.env.OPENCHAMBER_WEB_ROOT);
const tag = process.env.TURNGATE_CONNECTOR_TAG;
if (tag && !/^v\d+\.\d+\.\d+$/.test(tag)) throw Error('Expected a published vMAJOR.MINOR.PATCH tag');
// Use real catalog IDs with an isolated synthetic vendor and no vendor login.
const ids = { gpt: 'gpt-5.4', glm: 'glm-5.4', deepseek: 'deepseek-flash' };
const expectedCatalog = {
  [ids.gpt]: { family: 'gpt', variants: ['none', 'low', 'medium', 'high', 'xhigh'] },
  [ids.glm]: { family: 'glm', variants: ['low', 'high', 'max'], defaultVariant: 'max' },
  [ids.deepseek]: { family: 'deepseek-flash', variants: ['none', 'low', 'high', 'max'], defaultVariant: 'high' },
};
const paired = tag !== 'v0.1.0';
const c = await cluster({ models: ids, paired });
const invalidKey = paired ? `sk-turngate-${randomBytes(32).toString('hex')}.${c.key.split('.')[1]}` : randomBytes(32).toString('hex');
const secrets = [c.key, invalidKey].map(value => value.split('.')[0]);
const base = join(c.dir, 'oc');
const data = join(base, 'data');
const chats = join(base, 'chats');
const install = join(base, 'connector');
const bundle = join(base, 'opencode-server');
const vault = join(base, 'vault-key');
const env = {
  PATH: `${dirname(process.execPath)}:/usr/bin:/bin:/usr/sbin:/sbin`, SHELL: '/bin/sh',
  HOME: join(base, 'home'), XDG_CONFIG_HOME: join(base, 'config'), XDG_DATA_HOME: join(base, 'local'),
  XDG_STATE_HOME: join(base, 'state'), XDG_CACHE_HOME: join(base, 'cache'), TMPDIR: process.env.TMPDIR,
  OPENCODE_CONFIG_DIR: join(base, 'opencode'), OPENCODE_DISABLE_MODELS_FETCH: '1',
  OPENCODE_DISABLE_CLAUDE_CODE: '1', OPENCODE_DISABLE_PROJECT_CONFIG: '1',
  OPENCHAMBER_DATA_DIR: data, OPENCHAMBER_PLUGIN_SECRETS_DIR: data, OPENCHAMBER_PLUGIN_KEY_FILE: vault,
  OPENCHAMBER_CHATS_DIR: chats, OPENCHAMBER_OPENCODE_CWD: chats, OPENCHAMBER_OPENCODE_HOSTNAME: '127.0.0.1',
  OPENCHAMBER_RELAY_HOST: 'off', OPENCHAMBER_DIST_DIR: join(web, 'dist'),
  OPENCHAMBER_BUNDLED_OPENCODE_SERVER_DIR: bundle,
};

async function prepare() {
  for (const dir of [data, chats, env.HOME, env.OPENCODE_CONFIG_DIR]) await mkdir(dir, { recursive: true, mode: 0o700 });
  await writeFile(join(chats, 'turngate-fixture.txt'), 'turngate-file-receipt\n', { mode: 0o600 });
  await writeFile(vault, randomBytes(32).toString('hex'), { mode: 0o600 });
  if (!tag) await cp(resolve(import.meta.dirname, '../connector/dist'), install, { recursive: true });
  await symlink(join(web, 'node_modules'), join(base, 'node_modules'), 'dir');
  const script = `
    import { bundleOpenCodeServer, webRoot } from './scripts/prepare-opencode-server.mjs';
    import { join } from 'node:path';
    const out = await bundleOpenCodeServer({ outputDir: process.env.OPENCHAMBER_BUNDLED_OPENCODE_SERVER_DIR,
      cacheRoot: join(process.env.HOME, 'build-cache'),
      fallbackCacheRoots: [join(webRoot, '.cache/opencode-server'), join(webRoot, '../electron/.cache/opencode-server')] });
    await Bun.write(join(out.assetsDir, 'manifest.json'), JSON.stringify({ version: out.serverVersion,
      mode: 'node_modules', photonWasm: out.photonWasm }));
  `;
  execFileSync('bun', ['--eval', script], { env: { ...env, PATH: process.env.PATH }, cwd: web, stdio: 'inherit' });
  const version = JSON.parse(await readFile(join(bundle, 'assets/manifest.json'), 'utf8')).version;
  console.log('Managed OpenCode', version);
  // Skip the two unrelated authoring skills normally written at startup.
  // This is confined to the test process; the checkout stays untouched.
  await writeFile(join(base, 'web-sources.mjs'), `
    import { registerHooks } from 'node:module';
    const sdk = ${JSON.stringify(pathToFileURL(resolve(web, '../sdk/src')).href)};
    registerHooks({ resolve(specifier, context, next) {
      if (specifier === '@openchamber/sdk') return next(sdk + '/index.ts', context);
      if (specifier === '@openchamber/sdk/schemas') return next(sdk + '/schemas.ts', context);
      return next(specifier, context);
    }, load(url, context, next) {
      const result = next(url, context);
      if (!url.endsWith('/opencode/managed-config-file.ts')) return result;
      const source = Buffer.from(result.source).toString();
      const block = /const materializeAuthoring = async [\\s\\S]*?\\n  \\};/;
      if (!block.test(source)) throw Error('Unrecognized managed configuration');
      return { ...result, source: source.replace(block,
        "const materializeAuthoring = async () => ({skillsRoot: path.join(instanceDir,'no-skills'), commands: {}});") };
    } });
  `);
}

let child, origin, exited;
const diagnostics = new Set();
async function launch() {
  const reservation = createServer().listen(0, '127.0.0.1');
  await once(reservation, 'listening');
  const { port } = reservation.address();
  await new Promise(resolve => reservation.close(resolve));
  origin = `http://127.0.0.1:${port}`;
  child = spawn(process.execPath, ['--import', join(base, 'web-sources.mjs'), join(web, 'bin/cli.js'),
    'serve', '--host', '127.0.0.1', '--port', String(port), '--foreground'],
  { env, cwd: chats, stdio: ['ignore', 'pipe', 'pipe'] });
  exited = once(child, 'exit');
  for (const stream of [child.stdout, child.stderr]) stream.on('data', bytes => {
    // Never echo managed-server output, keys, error bodies or request data.
    const text = bytes.toString();
    for (const id of text.match(/\b(?:ERR_[A-Z_]+|EACCES|ENOENT|EADDRINUSE|TypeError|SyntaxError|ReferenceError|bundled-server)\b/g) ?? []) diagnostics.add(id);
    for (const line of text.split('\n')) {
      const frame = line.match(/\b([\w-]+\.[cm]?[jt]s:\d+:\d+)\)?$/);
      if (frame && diagnostics.size < 20) diagnostics.add(frame[1]);
    }
  });
  await waitFor('Web startup', async () => {
    const page = await fetch(origin, { signal: AbortSignal.timeout(2000) }).catch(() => null);
    return page?.ok && (await page.text()).includes('<html');
  });
  console.log('Web and static assets ready', origin);
}

async function waitFor(label, check) {
  const expires = performance.now() + 30000;
  do {
    if (child?.exitCode !== null || child?.signalCode !== null) throw Error(`Web exited during ${label}`);
    const result = await check();
    if (result) return result;
    await delay(300);
  } while (performance.now() < expires);
  throw Error(`Timed out: ${label}`);
}

async function api(path, method = 'GET', body) {
  const res = await fetch(origin + '/api/' + path, {
    method, signal: AbortSignal.timeout(25000), redirect: 'error',
    headers: { 'content-type': 'application/json', origin, 'x-opencode-directory': encodeURIComponent(chats) },
    body: body && JSON.stringify(body),
  });
  const text = await res.text();
  assert.ok(!secrets.some(token => text.includes(token)), 'device secret was echoed');
  const result = text.startsWith('{') || text.startsWith('[') ? JSON.parse(text) : {};
  if (!res.ok) {
    const code = [result.code, result.error, result.name].find(v => typeof v === 'string' && /^[\w-]{1,64}$/.test(v));
    throw Error(`${method} ${path}: HTTP ${res.status} ${code ?? ''}`);
  }
  return result;
}

async function models() {
  return (await api('model')).data.filter(m => m.providerID.startsWith('turngate-'));
}

async function thinkingStats() {
  const result = await fetch(c.upstream + '/thinking-stats');
  assert.equal(result.status, 200);
  return result.json();
}

async function verifyConfiguredVariants() {
  const aliases = [
    { vendor: 'gpt', source: 'openai', id: 'deep', effort: 'high',
      settings: { reasoningSummary: 'auto', include: ['reasoning.encrypted_content'], store: true } },
    { vendor: 'glm', source: 'zhipuai-coding-plan', id: 'deep', effort: 'max',
      settings: { thinking: { type: 'enabled', clear_thinking: false } } },
    { vendor: 'deepseek', source: 'deepseek', id: 'quick', effort: 'low', body: { thinking: { type: 'enabled' } } },
  ];
  const providers = {};
  for (const { vendor, source, id, effort, settings, body } of aliases) {
    providers[source] = { models: { [ids[vendor]]: { variants: [{
      id, settings: { reasoningEffort: effort, ...settings }, headers: { 'x-fixture': 'NEVER_COPY' },
      body: { ...body, model: 'NEVER_COPY' },
    }] } } };
  }
  // Exercise configured providers separately from the initial inactive templates.
  const file = join(env.OPENCODE_CONFIG_DIR, 'opencode.json');
  await writeFile(file, JSON.stringify({ providers }), { mode: 0o600 });
  const catalog = await waitFor('native variant configuration', async () => {
    const { data } = await api('model');
    return aliases.every(({ vendor, source, id }) => [source, `turngate-${vendor}`].every(providerID =>
      data.some(model => model.id === ids[vendor] && model.providerID === providerID && model.variants.some(v => v.id === id)))) && data;
  });
  const before = await thinkingStats();
  for (const { vendor, id: variant, effort } of aliases) {
    const id = ids[vendor], providerID = `turngate-${vendor}`;
    const model = catalog.find(item => item.id === id && item.providerID === providerID);
    assert.deepEqual(model.variants.map(v => v.id), [...expectedCatalog[id].variants, variant]);
    assert.equal(model.experimental?.defaultVariant, expectedCatalog[id].defaultVariant);
    assert.ok(!JSON.stringify(model).includes('NEVER_COPY'));
    await sessionTurn({ providerID, id, variant });
    const key = `${id}/${effort}`;
    assert.equal((await thinkingStats())[key], before[key] + 1, `Incorrect alias mapping: ${id}/${variant}`);
    console.log('Configured reasoning verified:', id, variant, '→', effort);
  }
  await writeFile(file, '{}');
  const restored = await waitFor('restored variant defaults', async () => {
    const items = await models();
    return items.length === aliases.length && items.every(m => m.variants.length === expectedCatalog[m.id].variants.length) && items;
  });
  for (const model of restored) assert.deepEqual(model.variants.map(v => v.id), expectedCatalog[model.id].variants);
}

async function adapterURL() {
  const provider = (await api('provider')).data.find(p => p.id === 'turngate-gpt');
  const url = provider.settings.baseURL;
  assert.match(url, /^http:\/\/127\.0\.0\.1:\d+\/v1$/);
  const probe = await fetch(url + '/models', { redirect: 'error', signal: AbortSignal.timeout(2000) });
  assert.equal(probe.status, 401);
  return url;
}

async function waitForUnload(url) {
  await waitFor('withdrawn models and closed adapter', async () => {
    if ((await models()).length !== 0) return false;
    try {
      await fetch(url + '/models', { redirect: 'error', signal: AbortSignal.timeout(2000) });
      return false;
    } catch (error) {
      return error.cause?.code === 'ECONNREFUSED';
    }
  });
}

async function sessionTurn(model, rejected = false) {
  const { data: { id } } = await api('session', 'POST', { title: 'Turngate fixture', model });
  const path = `session/${id}`;
  await api(`${path}/prompt`, 'POST', { text: 'turngate-first-turn' });
  await api(`experimental/${path}/wait`, 'POST');
  const { data } = await api(`${path}/message?type=assistant`);
  assert.equal(data.length, 1);
  const step = data[0];
  assert.ok(!step.retry && !step.credentialID, 'Unexpected session retry or saved credential');
  assert.equal(step.model.providerID, model.providerID);
  assert.equal(step.model.id, model.id);
  assert.equal(!!step.error, rejected, `Unexpected session outcome for ${model.id}/${model.variant}`);
  if (rejected) return;
  const gpt = model.providerID === 'turngate-gpt';
  const text = step.content.filter(p => p.type === 'text').map(p => p.text).join('');
  assert.ok(text === 'ok'.repeat(gpt ? 1 : 64), 'Incomplete session reply');
  assert.equal(step.tokens.input + step.tokens.cache.read, gpt ? 100 : 12345);
  assert.equal(step.tokens.output, gpt ? 2 : 279);
  if (gpt) assert.equal(step.tokens.cache.read, 10);
  return { path, first: step.id, vendor: model.providerID.slice('turngate-'.length), variant: `${model.id}/${model.variant}` };
}

async function resumeWithTool({ path, first, vendor, variant }) {
  const counts = async () => total((await json(c.baseURL, '/usage', c.key)).days, vendor);
  const before = await counts();
  const thinkingBefore = (await thinkingStats())[variant];
  assert.equal((await fetch(c.upstream + '/read-next', { method: 'POST' })).status, 204);
  await api(`${path}/prompt`, 'POST', { text: 'turngate-second-turn' });
  await api(`experimental/${path}/wait`, 'POST');
  const { data } = await api(`${path}/message?type=assistant`);
  const steps = data.filter(s => s.id !== first);
  assert.ok(data.length === 3 && steps.length === 2, `Expected a tool and a final step for ${vendor}`);
  assert.ok(steps.every(s => s.model.providerID === `turngate-${vendor}` && !s.retry && !s.error && !s.credentialID));
  const parts = steps.flatMap(step => step.content);
  const tools = parts.filter(p => p.type === 'tool');
  assert.equal(tools.length, 1);
  assert.equal(tools[0].name, 'read');
  assert.equal(tools[0].state.status, 'completed');
  assert.equal(tools[0].state.input.path, 'turngate-fixture.txt');
  assert.ok(parts.some(p => p.type === 'text' && p.text === 'ok'.repeat(vendor === 'gpt' ? 1 : 64)));
  const after = await counts();
  assert.equal(after.Calls - before.Calls, 2);
  assert.equal(after.Measured - before.Measured, 2);
  assert.equal(after.Failures, before.Failures);
  assert.equal(after.Input - before.Input, 19 + (vendor === 'gpt' ? 100 : 12345));
  assert.equal(after.Output - before.Output, 4 + (vendor === 'gpt' ? 2 : 279));
  assert.equal(after.Cached - before.Cached, 12 + (vendor === 'gpt' ? 10 : 9000));
  assert.equal((await thinkingStats())[variant] - thinkingBefore, 2, `Thinking controls missing from tool round: ${variant}`);
  console.log('Session resumed with native read tool and returned result:', vendor);
}

async function verify() {
  const source = tag ? { url: `https://github.com/ChangeHow/turngate.git#${tag}` } : { path: install };
  const { guest } = await api('guests', 'POST', source);
  assert.equal(guest.id, 'turngate-connector');
  if (tag) {
    assert.equal(guest.source, 'git');
    // The install response omits the origin. Read back the saved catalog row.
    const installed = (await api('guests')).guests.find(entry => entry.id === guest.id);
    assert.deepEqual(installed?.origin, { url: source.url.split('#')[0], ref: tag });
    assert.equal(guest.version, tag.slice(1));
    console.log('Installed from Git:', source.url, guest.version);
  }
  const granted = guest.capabilities.requested;
  console.log('Extension capabilities', granted);
  assert.ok(granted.every(cap => ['service', 'opencodePlugin', 'quota'].includes(cap)));
  const root = 'guests/' + guest.id;
  const page = async (path, body = {}) => {
    const result = await api(root + '/service/request', 'POST', { method: 'POST', path, body: JSON.stringify(body) });
    assert.equal(result.status, 200);
    return JSON.parse(result.body);
  };
  const path = root + '/opencode-plugin/options';
  const setup = await waitFor('isolated vault', async () => {
    const opts = await api(path);
    return opts.secretStorage !== 'starting' && opts;
  });
  console.log('Plugin delivery', setup.delivery, 'vault', setup.secretStorage);
  assert.equal(setup.delivery, 'file');
  assert.equal(setup.secretStorage, 'mounted');
  const options = { apiKey: c.key, ...c.options };
  await api(path, 'PUT', { options });
  await checkState('vault configuration');
  await api(root + '/capabilities', 'PUT', { granted });
  const found = await waitFor('model registration', async () => {
    const items = await models();
    return items.length === 3 && items;
  });
  const native = new Set(['openai', 'zhipuai-coding-plan', 'zhipuai', 'deepseek']);
  assert.ok(!(await api('provider')).data.some(p => native.has(p.id)), 'Unexpected active vendor connection');
  console.log('Discovered without vendor logins', found.map(m => [m.id, m.limit.context]));
  for (const m of found) {
    assert.equal(m.id, ids[m.providerID.slice('turngate-'.length)]);
    const expected = expectedCatalog[m.id];
    assert.equal(m.family, expected.family);
    assert.deepEqual(m.variants.map(v => v.id), expected.variants);
    assert.equal(m.experimental?.defaultVariant, expected.defaultVariant);
    console.log('OpenCode catalog:', m.id, m.family, expected.variants.join('/'), 'default:', expected.defaultVariant ?? 'unset');
    assert.ok(m.limit.context >= 1_000_000, `Missing long context for ${m.id}`);
    if (m.providerID !== 'turngate-gpt') {
      assert.equal(m.compatibility?.maxTokensField, 'max_tokens');
      assert.equal(m.compatibility?.reasoningField, 'reasoning_content');
    }
  }
  const firstURL = await adapterURL();
  const status = await page('/status');
  assert.equal(status.connected, true);
  assert.equal(status.models.length, 3);
  const glm = status.models.find(m => m.id === ids.glm);
  assert.equal(glm.limit.context, found.find(m => m.id === ids.glm).limit.context);
  const rename = { id: ids.glm, name: 'Fixture GLM', context: 512000 };
  assert.equal((await page('/edit', rename)).models.find(m => m.id === ids.glm).alias, rename.name);
  await waitFor('edited model', async () => (await models()).some(m =>
    m.id === ids.glm && m.name === rename.name && m.limit.context === rename.context));
  await page('/edit', { id: ids.glm, hidden: true });
  await waitFor('hidden model', async () => (await models()).length === 2 && !(await models()).some(m => m.id === ids.glm));
  await page('/edit', { id: ids.glm, name: '', context: null });
  await page('/edit', { id: '*', hidden: false });
  await waitFor('restored model', async () => (await models()).some(m =>
    m.id === ids.glm && m.name === glm.name && m.limit.context === glm.limit.context));
  console.log('Extension page model name, context limit, hide and reset verified');
  await api('integration');
  await api(path);
  await checkState('model registration');
  const large = 'synthetic code example\n'.repeat(12000);
  for (const { providerID, id } of found) {
    const prompt = id === ids.deepseek ? large : 'fixture';
    const before = await c.metrics();
    const result = await api('experimental/generate/text', 'POST', { model: { providerID, id }, prompt });
    const expected = 'ok'.repeat(providerID === 'turngate-gpt' ? 1 : 64);
    assert.ok(result.data.text === expected, `Incomplete generated text for ${providerID}`);
    if (id === ids.deepseek) {
      const sent = (await c.metrics()).up - before.up;
      assert.ok(sent < large.length / 2, 'Installed connector unexpectedly sent an uncompressed large request');
      console.log('Large synthetic prompt bytes / Relay input bytes:', large.length, sent);
    }
    console.log('Native generation verified', providerID);
  }
  const ledger = await json(c.baseURL, '/usage', c.key);
  assert.ok(total(ledger.days, 'deepseek').Bytes >= large.length);
  const { zstdPosts } = await (await fetch(c.upstream + '/stats')).json();
  const eligible = Object.keys(ids).filter(vendor => total(ledger.days, vendor).Bytes >= 1024);
  assert.equal(zstdPosts, eligible.length, 'Expected zstd on each large, compressible model POST');
  console.log('Installed connector zstd requests received by Host:', zstdPosts);
  for (const vendor of ['gpt', 'glm', 'deepseek']) {
    const counts = total(ledger.days, vendor);
    assert.equal(counts.Calls, 1);
    assert.equal(counts.Measured, 1);
    assert.equal(counts.Failures, 0);
  }
  const quota = await api('quota/ext-turngate-connector');
  assert.equal(quota.ok, true);
  assert.equal(quota.usage.windows.DeepSeek.valueLabel, '¥10.00');
  assert.equal(quota.usage.windows['GPT · 5h'].usedPercent, 12);
  assert.ok(Object.keys(quota.usage.windows).every(name => !name.startsWith('GLM') && !/ · (today|measured|tokens)$/.test(name)));
  assert.ok(!quota.planLabel);
  const [overview, activity] = await Promise.all([page('/overview'), page('/activity')]);
  assert.equal(overview.today.Calls, 3);
  assert.equal(overview.today.Measured, 3);
  assert.equal(overview.quotas.find(q => q.label === 'GLM').status, 'unavailable');
  assert.equal(overview.quotas.find(q => q.label === 'DeepSeek').windows.quota_CNY.valueLabel, '10.00 CNY');
  assert.deepEqual(activity.days.at(-1), { date: ledger.today, known: true, value: 3, tokens: 102 + 2 * (12345 + 279) });
  console.log('Usage OK: 3 measured calls; 12% GPT, GLM unavailable, 10.00 CNY DeepSeek');
  const model = { providerID: 'turngate-gpt', id: ids.gpt };
  const initial = found.map(({ providerID, id }) => ({ providerID, id, variant: id === ids.gpt ? 'xhigh' : 'max' }));
  initial.push({ ...model, variant: 'none' });
  const sessions = await Promise.all(initial.map(item => sessionTurn(item)));
  const thinking = await thinkingStats();
  assert.deepEqual(thinking, Object.fromEntries(sessions.map(s => [s.variant, 1])));
  const after = (await json(c.baseURL, '/usage', c.key)).days;
  for (const vendor of ['gpt', 'glm', 'deepseek']) {
    const counts = total(after, vendor);
    const n = vendor === 'gpt' ? 3 : 2;
    assert.equal(counts.Calls, n);
    assert.equal(counts.Measured, n);
    assert.equal(counts.Input, (vendor === 'gpt' ? 100 : 12345) * n);
    assert.equal(counts.Output, (vendor === 'gpt' ? 2 : 279) * n);
    assert.equal(counts.Cached, (vendor === 'gpt' ? 10 : 9000) * n);
    assert.equal(counts.Failures, 0);
  }
  console.log('Four concurrent session replies, native tokens and Host aggregates verified');
  const limited = { providerID: 'turngate-deepseek', id: ids.deepseek };
  const requests = async () => (await (await fetch(c.upstream + '/stats')).json()).requests;
  for (const session of [false, true]) {
    const before = await requests();
    assert.equal((await fetch(c.upstream + '/reject-next', { method: 'POST' })).status, 204);
    if (session) await sessionTurn({ ...limited, variant: 'max' }, true);
    else await assert.rejects(api('experimental/generate/text', 'POST', { model: limited, prompt: 'fixture' }),
      /POST experimental\/generate\/text: HTTP [45]\d\d/);
    const counts = total((await json(c.baseURL, '/usage', c.key)).days, 'deepseek');
    assert.equal(counts.Calls, session ? 4 : 3);
    assert.equal(counts.Failures, session ? 2 : 1);
    assert.equal(counts.Measured, 2);
    assert.equal(await requests(), before + 1);
    assert.equal((await (await fetch(c.upstream + '/stats')).json()).rateLimited, session ? 2 : 1,
      'Expected the synthetic vendor to issue HTTP 429');
  }
  console.log('HTTP 429 caused one upstream call each for standalone and session generation');
  await checkState('generation and Usage');

  await api(path, 'PUT', { options: { apiKey: invalidKey } });
  await waitForUnload(firstURL);
  await checkState('invalid pairing');
  await api(path, 'PUT', { options: { apiKey: c.key } });
  await waitFor('repaired pairing', async () => (await models()).length === 3);
  const secondURL = await adapterURL();
  const repaired = await api('experimental/generate/text', 'POST', { model, prompt: 'fixture' });
  assert.ok(repaired.data.text === 'ok', 'Generation after re-pairing failed');
  assert.equal(total((await json(c.baseURL, '/usage', c.key)).days, 'gpt').Calls, 4);
  assert.equal((await api('quota/ext-turngate-connector')).usage.windows['GPT · 5h'].usedPercent, 12);
  await c.restartRelay();
  for (const session of sessions.slice(0, found.length)) await resumeWithTool(session);
  // Exercise the remaining presets through real sessions, one per vendor at a time.
  await Promise.all(found.map(async ({ providerID, id, variants }) => {
    for (const { id: variant } of variants) {
      const key = `${id}/${variant}`;
      if (thinking[key]) continue;
      await sessionTurn({ providerID, id, variant });
      assert.equal((await thinkingStats())[key], 1, `Missing native reasoning controls for ${key}`);
    }
    console.log('Synthetic vendor verified native reasoning controls:', id, variants.map(v => v.id).join('/'));
  }));
  await verifyConfiguredVariants();
  const saved = await readFile(c.ledger, 'utf8');
  for (const marker of ['turngate-first-turn', 'turngate-second-turn', 'turngate-fixture.txt', 'turngate-file-receipt', 'turngate-reasoning-marker', 'call_1']) {
    assert.ok(!saved.includes(marker), 'Host ledger contains session or tool data');
  }
  await api(root + '/capabilities', 'PUT', { granted: [] });
  await waitForUnload(secondURL);
  console.log('Invalid key, re-pairing and revocation verified; old listeners closed');
  const entries = await readdir(data, { recursive: true });
  assert.ok(!entries.some(file => file.endsWith('/SKILL.md')));
  await checkState('revocation');
  console.log('Device key absent from public API and plaintext state');
}

async function checkState(stage) {
  // Inspect only the disposable instance's own state, never its dependencies.
  for (const root of [data, env.HOME, env.XDG_CONFIG_HOME, env.XDG_DATA_HOME, env.XDG_STATE_HOME, env.OPENCODE_CONFIG_DIR]) {
    const files = await readdir(root, { recursive: true, withFileTypes: true }).catch(err => {
      if (err.code !== 'ENOENT') throw err;
      return [];
    });
    for (const file of files) {
      if (!file.isFile()) continue;
      const bytes = await readFile(join(file.parentPath, file.name)).catch(err => {
        if (err.code !== 'ENOENT') throw err;
      });
      assert.ok(!secrets.some(token => bytes?.includes(token)), `Plaintext device key in temporary ${file.name} after ${stage}`);
    }
  }
}

try {
  await prepare();
  await launch();
  await verify();
} catch (error) {
  console.error('Web diagnostics', child?.exitCode, child?.signalCode, [...diagnostics].slice(-18));
  throw error;
} finally {
  if (child && child.exitCode === null && child.signalCode === null) {
    child.kill('SIGTERM');
    const timer = setTimeout(() => child.kill('SIGKILL'), 15000);
    await exited;
    clearTimeout(timer);
  }
  await c.close();
}
