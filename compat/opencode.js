import { object } from '../gateway.js';
import { forClient } from './catalog.js';
export const providerID = 'turngate';
export const providerName = 'Turngate';
const templates = {
    gpt: ['openai'],
    glm: ['zhipuai-coding-plan', 'zai-coding-plan', 'zhipuai', 'zai'],
    deepseek: ['deepseek'],
};
const efforts = new Set(['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max']);
const summaries = new Set(['auto', 'concise', 'detailed']);
// OpenCode exposes Codex speeds as separate picker IDs for one Responses
// model. Depending on model_speeds, the native tier lives in body or settings.
export const responseSpeeds = [
    { suffix: '-fast', tier: 'priority' },
    { suffix: '-ultrafast', tier: 'ultrafast' },
];
function speedTier(model) {
    const body = model.body?.service_tier;
    const setting = model.settings?.serviceTier;
    if (body !== undefined && setting !== undefined && body !== setting)
        return;
    return responseSpeeds.find(({ suffix, tier }) => model.id === model.modelID + suffix && (body ?? setting) === tier)?.tier;
}
function matches(model, id, modelID = id) {
    return model?.id === id && model.modelID === modelID && (!model.type || model.type === 'chat');
}
function limits(limit, inputLimit) {
    if (!inputLimit)
        return limit;
    const input = typeof limit.input === 'number' && limit.input > 0 ? Math.min(limit.input, inputLimit) : inputLimit;
    return { ...limit, input, context: Math.min(limit.context, input + limit.output) };
}
// A variant can also contain headers, credentials and arbitrary request overrides.
// Project only native reasoning controls onto Turngate's own adapters.
function catalogVariants(vendor, source) {
    const variants = [];
    for (const { id, settings, body } of source.variants) {
        if (!id)
            continue;
        const effort = settings?.reasoningEffort;
        // Variant IDs are local names, e.g. "deep" can select "high".
        const validEffort = typeof effort === 'string' && efforts.has(effort);
        if (vendor === 'gpt') {
            // OpenCode's Persistent session hook recognizes this exact pair.
            // "disabled" is not a general-purpose reasoning effort.
            if (id === 'persistent' ? effort !== 'disabled' : !validEffort)
                continue;
            const summary = settings?.reasoningSummary;
            const include = settings?.include;
            variants.push({ id, settings: {
                    reasoningEffort: effort,
                    ...(typeof summary === 'string' && summaries.has(summary) ? { reasoningSummary: summary } : {}),
                    ...(Array.isArray(include) && include.includes('reasoning.encrypted_content')
                        ? { include: ['reasoning.encrypted_content'] } : {}),
                } });
            continue;
        }
        // The compatible Chat adapter encodes reasoningEffort, but only the
        // vendor-specific Z.ai adapter would encode settings.thinking itself.
        const glm = vendor === 'glm';
        const thinking = object(glm ? settings?.thinking : body?.thinking);
        if (thinking?.type === 'disabled') {
            variants.push({ id, body: { thinking: { type: 'disabled' } } });
        }
        else if (thinking?.type === 'enabled' && (effort === undefined || (validEffort && effort !== 'none'))) {
            variants.push({
                id,
                ...(validEffort ? { settings: { reasoningEffort: effort } } : {}),
                body: { thinking: { type: 'enabled', ...(glm && thinking.clear_thinking === false ? { clear_thinking: false } : {}) } },
            });
        }
    }
    return variants;
}
// OpenCode applies user settings after external plugins. Only the resolved
// catalog includes those edits. Never retain raw models or request overrides.
export function configuredVariants(providers, available) {
    const wanted = new Map();
    for (const { vendor, models } of providers)
        for (const { id } of models)
            wanted.set(id, vendor);
    const configured = new Map();
    for (const model of available) {
        const vendor = wanted.get(model.modelID);
        if (!vendor || !templates[vendor].includes(model.providerID) || (model.type && model.type !== 'chat'))
            continue;
        if (model.id !== model.modelID && !(vendor === 'gpt' && speedTier(model)))
            continue;
        configured.set(`${model.providerID}/${model.id}`, catalogVariants(vendor, model));
    }
    return configured;
}
// Resolve even inactive templates on each OpenCode provider transform. The
// device needs neither vendor credentials nor a copy of OpenCode's catalog.
export function openCode(providers, targetURL, editor, configured, serverVersion) {
    // Before 2.6.7 even a resolved OpenAI preset cannot enable the session
    // hook on a different provider (anomalyco/opencode#74258).
    const openAIOnly = /^2\.(?:[0-5]\.\d+|6\.[0-6])\b/.test(serverVersion ?? '');
    const published = new Set(providers.flatMap(p => p.models.map(m => m.id)));
    function configure({ vendor, models, path }) {
        const chat = path === '/chat/completions';
        const sources = templates[vendor].map(key => ({ key, entries: editor?.get(key)?.models }));
        return models.flatMap(({ id: modelID, inputLimit, fallbackEfforts }) => {
            const model = {
                id: modelID, modelID, providerID, type: 'chat', enabled: true, status: 'active', cost: [],
                package: chat ? '@opencode/ai/providers/openai-compatible' : '@opencode/ai/providers/openai/responses',
                // The loopback URL cannot identify the vendor to the Chat adapter.
                ...(chat ? { compatibility: { reasoningField: 'reasoning_content', maxTokensField: 'max_tokens' } } : {}),
            };
            function project(key, source) {
                const { id, name, family, time, limit, capabilities } = source;
                const native = configured?.get(`${key}/${id}`) ?? catalogVariants(vendor, source);
                const variants = openAIOnly && vendor === 'gpt' ? native.filter(v => v.id !== 'persistent') : native;
                const defaultVariant = source.experimental?.defaultVariant;
                return {
                    ...model, id, name, time, limit: limits(limit, inputLimit), capabilities, variants, ...(family ? { family } : {}),
                    ...(defaultVariant && variants.some(v => v.id === defaultVariant) ? { experimental: { defaultVariant } } : {}),
                };
            }
            for (const { key, entries } of sources) {
                const base = entries?.get(modelID);
                if (!matches(base, modelID))
                    continue;
                const choices = [project(key, base)];
                if (vendor !== 'gpt')
                    return choices;
                for (const { suffix, tier } of responseSpeeds) {
                    const id = modelID + suffix;
                    if (id.length > 128 || published.has(id))
                        continue;
                    const source = entries?.get(id);
                    if (!matches(source, id, modelID) || speedTier(source) !== tier)
                        continue;
                    choices.push({ ...project(key, source), body: { service_tier: tier } });
                }
                return choices;
            }
            return [{
                    ...model, name: modelID, time: { released: 0 }, limit: { context: 32768, output: 8192 },
                    capabilities: { tools: true, input: ['text'], output: ['text'], temperature: chat },
                    variants: fallbackEfforts.map(effort => ({
                        id: effort, body: {
                            reasoning_effort: effort,
                            thinking: { type: 'enabled', ...(vendor === 'glm' ? { clear_thinking: false } : {}) },
                        },
                    })),
                }];
        }).sort((a, b) => b.time.released - a.time.released);
    }
    const models = forClient(providers, { '/responses': configure, '/chat/completions': configure }).flat();
    if (!models[0])
        return;
    // V2 requires a provider default, but resolves the runtime per model.
    return {
        info: {
            id: providerID, name: providerName, activation: 'auto', integrationID: providerID,
            package: models[0].package,
            settings: { baseURL: targetURL, transport: 'http', encoding: 'none' },
        },
        models,
    };
}
