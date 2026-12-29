import { object } from '../gateway.js';
export const providerID = (vendor) => `turngate-${vendor}`;
const templates = {
    gpt: ['openai'],
    glm: ['zhipuai-coding-plan', 'zhipuai'],
    deepseek: ['deepseek'],
};
const efforts = new Set(['none', 'minimal', 'low', 'medium', 'high', 'xhigh', 'max']);
const summaries = new Set(['auto', 'concise', 'detailed']);
function matches(model, id) {
    return model?.id === id && model.modelID === id && (!model.type || model.type === 'chat');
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
            if (!validEffort)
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
        const vendor = wanted.get(model.id);
        if (vendor && templates[vendor].includes(model.providerID) && matches(model, model.id)) {
            configured.set(`${model.providerID}/${model.id}`, catalogVariants(vendor, model));
        }
    }
    return configured;
}
// Resolve even inactive templates on each OpenCode provider transform. The
// device needs neither vendor credentials nor a copy of OpenCode's catalog.
export function openCode(targetURL, editor, configured) {
    function configure({ vendor, models, path }) {
        const id = providerID(vendor);
        const chat = path === '/chat/completions';
        return {
            info: {
                id, name: providerName(vendor),
                activation: 'auto', integrationID: id,
                package: chat ? '@opencode/ai/providers/openai-compatible' : '@opencode/ai/providers/openai/responses',
                settings: { baseURL: targetURL, transport: 'http', encoding: 'none' },
            },
            models: models.map(({ id: modelID, fallbackEfforts }) => {
                const model = {
                    id: modelID, modelID, providerID: id, type: 'chat', enabled: true, status: 'active', cost: [],
                    // The loopback URL cannot identify the vendor to the Chat adapter.
                    ...(chat ? { compatibility: { reasoningField: 'reasoning_content', maxTokensField: 'max_tokens' } } : {}),
                };
                for (const key of templates[vendor]) {
                    const source = editor?.get(key)?.models.get(modelID);
                    if (!matches(source, modelID))
                        continue;
                    const { name, family, time, limit, capabilities } = source;
                    const variants = configured?.get(`${key}/${modelID}`) ?? catalogVariants(vendor, source);
                    const defaultVariant = source.experimental?.defaultVariant;
                    return {
                        ...model, name, time, limit, capabilities, variants, ...(family ? { family } : {}),
                        ...(defaultVariant && variants.some(v => v.id === defaultVariant) ? { experimental: { defaultVariant } } : {}),
                    };
                }
                return {
                    ...model, name: modelID, time: { released: 0 }, limit: { context: 32768, output: 8192 },
                    capabilities: { tools: true, input: ['text'], output: ['text'], temperature: chat },
                    variants: fallbackEfforts.map(effort => ({
                        id: effort, body: {
                            reasoning_effort: effort,
                            thinking: { type: 'enabled', ...(vendor === 'glm' ? { clear_thinking: false } : {}) },
                        },
                    })),
                };
            }),
        };
    }
    return { '/responses': configure, '/chat/completions': configure };
}
export function providerName(vendor) {
    return `Turngate ${vendor === 'gpt' ? 'GPT' : vendor === 'glm' ? 'GLM' : 'DeepSeek'}`;
}
