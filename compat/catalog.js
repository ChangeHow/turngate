import { object, vendors } from '../gateway.js';
const paths = { gpt: '/responses', glm: '/chat/completions', deepseek: '/chat/completions' };
// Only expose verified model-specific defaults to clients without a native template.
function fallbackEfforts(vendor, id) {
    return (vendor === 'glm' && id === 'glm-5.4') || (vendor === 'deepseek' && id === 'deepseek-flash')
        ? ['low', 'high', 'max'] : [];
}
// A Host may publish additional routes or metadata. Only known vendor/protocol
// pairs and validated IDs can reach a client, never arbitrary configuration.
export function catalog(data, deviceKey) {
    if (!Array.isArray(data))
        throw Error('Invalid model inventory');
    const seen = new Set();
    const routes = data.map((item) => object(item));
    const providers = [];
    for (const vendor of vendors) {
        const path = paths[vendor];
        const models = [];
        for (const route of routes) {
            if (route?.vendor !== vendor || route.path !== path)
                continue;
            const id = route.id;
            if (typeof id !== 'string' || !/^[\w./:-]{1,128}$/.test(id) || seen.has(id) || (deviceKey && id.includes(deviceKey))) {
                throw Error('Invalid model ID');
            }
            seen.add(id);
            const input = route.inputLimit;
            models.push({
                id, fallbackEfforts: fallbackEfforts(vendor, id),
                ...(vendor === 'gpt' && typeof input === 'number' && Number.isSafeInteger(input) && input > 0 ? { inputLimit: input } : {}),
            });
        }
        if (models.length)
            providers.push({ vendor, path, models });
    }
    return providers;
}
export function forClient(providers, client) {
    const configured = [];
    for (const provider of providers) {
        const configure = client[provider.path];
        if (configure)
            configured.push(configure(provider));
    }
    return configured;
}
