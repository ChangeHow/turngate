import { pathToFileURL } from 'node:url';
import { call, server } from './bridge.js';
import { object, quotaProvider } from './gateway.js';
export function startService(env = process.env) {
    const { OPENCHAMBER_SERVICE_DATA_DIR: dir, OPENCHAMBER_SERVICE_PORT: port, OPENCHAMBER_SERVICE_TOKEN: token } = env;
    if (!dir || !token || !/^\d+$/.test(port ?? ''))
        throw Error('Launch through OpenChamber');
    return server(req => req.headers.authorization === `Bearer ${token}`, async (input, path) => {
        const body = object(input);
        if (path === '/edit') {
            const { id, name, context, hidden } = body ?? {};
            return call(dir, { id, name, context, hidden }, path);
        }
        if (path !== '/quota')
            return call(dir, {}, path);
        if (body?.v !== 1 || body.method !== 'usage.read' || body.provider !== quotaProvider) {
            return { ok: false, error: { message: 'Invalid quota request' } };
        }
        // Never forward the native request's credential collection; the plugin owns the paired gateway key.
        return call(dir, { v: 1, method: 'usage.read', provider: body.provider });
    }).listen(Number(port), '127.0.0.1');
}
if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href)
    startService();
