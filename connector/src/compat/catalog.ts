import { object, vendors } from '../gateway.js';
import type { Vendor } from '../contracts.js';

const paths = { gpt: '/responses', glm: '/chat/completions', deepseek: '/chat/completions' } as const;
type Protocol = (typeof paths)[Vendor];

export interface CatalogProvider {
  readonly vendor: Vendor;
  readonly path: Protocol;
  readonly models: readonly { id: string; inputLimit?: number; fallbackEfforts: readonly string[] }[];
}

// Only expose verified model-specific defaults to clients without a native template.
function fallbackEfforts(vendor: Vendor, id: string) {
  return (vendor === 'glm' && id === 'glm-5.4') || (vendor === 'deepseek' && id === 'deepseek-flash')
    ? ['low', 'high', 'max'] : [];
}

// A Host may publish additional routes or metadata. Only known vendor/protocol
// pairs and validated IDs can reach a client, never arbitrary configuration.
export function catalog(data: unknown, deviceKey?: string): CatalogProvider[] {
  if (!Array.isArray(data)) throw Error('Invalid model inventory');
  const seen = new Set<string>();
  const routes = data.map((item: unknown) => object(item));
  const providers: CatalogProvider[] = [];
  for (const vendor of vendors) {
    const path = paths[vendor];
    const models = [];
    for (const route of routes) {
      if (route?.vendor !== vendor || route.path !== path) continue;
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
    if (models.length) providers.push({ vendor, path, models });
  }
  return providers;
}

// Clients opt into native protocols. A missing adapter never triggers conversion.
export type ClientAdapter<T> = Partial<Record<Protocol, (provider: CatalogProvider) => T>>;

export function forClient<T>(providers: readonly CatalogProvider[], client: ClientAdapter<T>): T[] {
  const configured: T[] = [];
  for (const provider of providers) {
    const configure = client[provider.path];
    if (configure) configured.push(configure(provider));
  }
  return configured;
}
