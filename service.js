import { pathToFileURL } from 'node:url';
import { call, server } from './bridge.js';
import { Diagnostics } from './diagnostics.js';
import { object, quotaProvider } from './gateway.js';
// A successful IPC exchange can still return stale or unavailable data.
function outcome(result) {
    if ('connected' in result) {
        if (result.error)
            return 'invalid';
        if (!result.connected)
            return 'unavailable';
        return result.warning ? 'fallback' : 'ok';
    }
    if ('tools' in result)
        return !result.tools ? 'unavailable' : result.unsaved ? 'unsaved' : 'ok';
    if ('days' in result)
        return result.days ? 'ok' : 'unavailable';
    if ('report' in result)
        return !result.report ? 'unavailable' : result.report.unsaved ? 'unsaved' : 'ok';
    if ('today' in result)
        return !result.today ? 'unavailable' : result.unsaved ? 'unsaved' : 'ok';
    if ('quotas' in result) {
        const { quotas } = result;
        if (!quotas.length)
            return 'unavailable';
        if (quotas.some(q => q.status === 'unavailable'))
            return quotas.some(q => q.status === 'ok') ? 'partial' : 'unavailable';
        return quotas.every(q => q.status === 'unsupported') ? 'unsupported' : 'ok';
    }
    return !result.ok ? 'invalid' : result.data.ok ? 'ok' : 'unavailable';
}
export function startService(env = process.env) {
    const { OPENCHAMBER_SERVICE_DATA_DIR: dir, OPENCHAMBER_SERVICE_PORT: port, OPENCHAMBER_SERVICE_TOKEN: token } = env;
    if (!dir || !token || !/^\d+$/.test(port ?? ''))
        throw Error('Launch through OpenChamber');
    const log = new Diagnostics(dir);
    const actions = { '/quota': 'native', '/status': 'status', '/edit': 'edit', '/refresh': 'refresh',
        '/quotas': 'quotas', '/activity': 'activity', '/today': 'today', '/week': 'usage',
        '/week/vendor': 'usage', '/week/models': 'usage', '/tools': 'activity' };
    const service = server(req => req.headers.authorization === `Bearer ${token}`, async (input, path) => {
        const start = performance.now();
        const action = actions[path];
        try {
            const body = object(input);
            let data = {};
            if (path === '/edit') {
                const { id, name, context, hidden } = body ?? {};
                data = { id, name, context, hidden };
            }
            else if ((path === '/activity' || path === '/quotas') && body?.reuse === true) {
                data = { reuse: true };
            }
            else if (path === '/week/vendor' || path === '/week/models') {
                data = { date: body?.date, vendor: body?.vendor, hours: body?.hours };
            }
            else if (path === '/quota') {
                if (body?.v !== 1 || body.method !== 'usage.read' || body.provider !== quotaProvider) {
                    log.add(action, 'invalid');
                    return { ok: false, error: { message: 'Invalid quota request' } };
                }
                // Never forward the native request's credential collection.
                data = { v: 1, method: 'usage.read', provider: body.provider };
            }
            const result = await call(dir, data, path);
            log.add(action, outcome(result), 200, performance.now() - start);
            return result;
        }
        catch {
            log.add(action, 'unavailable', 503, performance.now() - start);
            throw Error('Connector unavailable');
        }
    }, async () => {
        const start = performance.now();
        try {
            const result = await log.export(env.HOME);
            log.add('export', 'ok', 200, performance.now() - start);
            return result;
        }
        catch {
            log.add('export', 'unavailable', 503, performance.now() - start);
            throw Error('Export unavailable');
        }
    }).listen(Number(port), '127.0.0.1');
    service.once('close', () => log.close());
    return service;
}
if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href)
    startService();
