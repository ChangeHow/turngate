import { createHash, randomUUID } from 'node:crypto';
import { readFile, rename, unlink, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { catalog } from '../compat/catalog.js';
export function catalogCache(dir, options, key, token) {
    const scope = createHash('sha256').update(JSON.stringify([
        options.gatewayURL, options.relayAddress, options.gatewayServerName, options.gatewayCA, key,
    ])).digest('hex');
    const path = join(dir, `catalog-${scope}.json`);
    return {
        scope: path,
        async load() {
            try {
                return catalog(JSON.parse(await readFile(path, 'utf8')), token);
            }
            catch {
                return [];
            }
        },
        async save(providers) {
            if (!providers.length)
                return unlink(path).catch(() => { });
            // Persist only validated route metadata. Rebuild native templates, speed
            // variants, preferences and the ephemeral transport on each startup.
            const routes = providers.flatMap(({ vendor, path, models }) => models.map(({ id, inputLimit }) => ({ vendor, path, id, inputLimit })));
            const temp = `${path}.${randomUUID()}.tmp`;
            try {
                await writeFile(temp, JSON.stringify(routes), { flag: 'wx', mode: 0o600 });
                await rename(temp, path);
            }
            finally {
                await unlink(temp).catch(() => { });
            }
        },
    };
}
