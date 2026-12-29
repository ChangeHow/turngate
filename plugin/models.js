// Apply local preferences only after the native client has resolved the model.
// Hidden rows still need their original limits for the extension's editor.
export function registerProviders(editor, providers, prefs, variable) {
    const rows = [];
    for (const provider of providers) {
        const models = [];
        for (const model of provider.models) {
            const { context, output } = model.limit;
            const row = { id: model.id, name: model.name, limit: { context, output }, ...prefs.get(model.id) };
            const limit = { ...model.limit };
            if (row.context && row.context >= output && row.context <= context) {
                limit.context = row.context;
                if (typeof limit.input === 'number')
                    limit.input = Math.min(limit.input, limit.context);
            }
            else
                delete row.context;
            rows.push(row);
            if (!row.hidden)
                models.push({ ...model, name: row.alias || model.name, limit });
        }
        editor.add({ ...provider, models, sourceConnection: { type: 'env', name: variable } });
    }
    return rows;
}
