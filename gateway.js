export const baseURL = 'http://127.0.0.1:9173/v1';
export const quotaProvider = 'ext-turngate-connector';
export const vendors = ['gpt', 'glm', 'deepseek'];
export function object(value) {
    return typeof value === 'object' && value !== null && !Array.isArray(value) ? value : undefined;
}
export function gatewayKey(value) {
    return typeof value === 'string' && /^[\x21-\x7e]{32,}$/.test(value) && !value.includes(',') ? value : null;
}
export async function getJSON(path, key, signal, fetchImpl = fetch, targetURL = baseURL) {
    try {
        // Undici 8.9.0 validates a reused socket in an unref'ed immediate.
        // Keep that turn scheduled even when no other I/O is waking Node.
        if (process.versions.undici === '8.9.0')
            setImmediate(() => { });
        const response = await fetchImpl(`${targetURL}${path}`, {
            headers: { authorization: `Bearer ${key}`, accept: 'application/json' },
            redirect: 'error',
            signal: AbortSignal.any([signal, AbortSignal.timeout(8000)]),
        });
        if (!response.ok)
            return { status: response.status };
        const data = await response.json();
        const record = object(data);
        if (!record)
            return { status: 0 };
        return path === '/usage' && response.headers.get('Turngate-Usage-Delta') === 'today'
            ? { data: record, incremental: true } : { data: record };
    }
    catch {
        return { status: 0 };
    }
}
