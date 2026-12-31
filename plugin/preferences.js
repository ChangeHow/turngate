import { randomUUID } from 'node:crypto';
import { readFile, rename, unlink, writeFile } from 'node:fs/promises';
import { join } from 'node:path';
import { object } from '../gateway.js';
function validName(value) {
    return typeof value === 'string' && value.length <= 64 && !/[\x00-\x1f\x7f]/.test(value);
}
export async function load(dir) {
    let text;
    try {
        text = await readFile(join(dir, 'models.json'), 'utf8');
    }
    catch (error) {
        if (object(error)?.code === 'ENOENT')
            return new Map();
        throw error;
    }
    const entries = object(JSON.parse(text));
    if (!entries)
        throw Error('Invalid model preferences');
    const prefs = new Map();
    for (const [id, input] of Object.entries(entries)) {
        const value = object(input);
        if (!value || !/^[\w./:-]{1,128}$/.test(id))
            throw Error('Invalid model preference');
        const pref = {};
        if (value.hidden === true)
            pref.hidden = true;
        if (validName(value.alias) && value.alias)
            pref.alias = value.alias;
        if (typeof value.context === 'number' && Number.isSafeInteger(value.context))
            pref.context = value.context;
        prefs.set(id, pref);
    }
    return prefs;
}
export async function edit(dir, models, input) {
    const { id, hidden, name, context } = input;
    const targets = models.filter(model => id === model.id || (id === '*' && typeof hidden === 'boolean'));
    if (!targets.length)
        return null;
    const prefs = await load(dir);
    for (const model of targets) {
        const pref = prefs.get(model.id) ?? {};
        if (typeof hidden === 'boolean') {
            if (hidden)
                pref.hidden = true;
            else
                delete pref.hidden;
        }
        else {
            if (!validName(name))
                return null;
            if (name.trim())
                pref.alias = name.trim();
            else
                delete pref.alias;
            if (context == null)
                delete pref.context;
            else if (typeof context === 'number' && Number.isSafeInteger(context) &&
                context >= model.limit.output && context <= model.limit.context)
                pref.context = context;
            else
                return null;
        }
        if (Object.keys(pref).length)
            prefs.set(model.id, pref);
        else
            prefs.delete(model.id);
    }
    const path = join(dir, 'models.json');
    const temp = `${path}.${randomUUID()}.tmp`;
    try {
        await writeFile(temp, JSON.stringify(Object.fromEntries(prefs)), { mode: 0o600, flag: 'wx' });
        await rename(temp, path);
    }
    finally {
        await unlink(temp).catch(() => { });
    }
    return prefs;
}
