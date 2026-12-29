import type { DisplayModel, Provider, ProviderEditor } from '../contracts.js';
import type { Preferences } from './preferences.js';
import type { CatalogProvider } from '../compat/catalog.js';

// Apply local preferences only after the native client has resolved the model.
// Hidden rows still need their original limits for the extension's editor.
export function registerProvider(
  editor: ProviderEditor, provider: Provider | undefined, prefs: Preferences, variable: string,
  catalog: readonly CatalogProvider[],
): DisplayModel[] {
  if (!provider) return [];
  const rows: DisplayModel[] = [];
  const models = [];
  const vendors = new Map(catalog.flatMap(p => p.models.map(m => [m.id, p.vendor] as const)));
  for (const model of provider.models) {
    const vendor = vendors.get(model.modelID);
    if (!vendor) throw Error('Missing catalog vendor');
    const { context, output } = model.limit;
    const row: DisplayModel = { vendor, id: model.id, name: model.name, limit: { context, output }, ...prefs.get(model.id) };
    const limit = { ...model.limit };
    if (row.context && row.context >= output && row.context <= context) {
      limit.context = row.context;
      if (typeof limit.input === 'number') limit.input = Math.min(limit.input, limit.context);
    } else delete row.context;
    rows.push(row);
    if (!row.hidden) models.push({ ...model, name: row.alias || model.name, limit });
  }
  editor.add({ ...provider, models, sourceConnection: { type: 'env', name: variable } });
  return rows;
}
