import { randomUUID } from 'node:crypto';
// One process serves multiple workspaces, each with its own module graph.
const registry = Symbol.for('cc.changehow.turngate.openchamber.scopes');
const instances = globalThis[registry] ??= new Map();
export function openChamberStateFor(dataDirectory) {
    const scopes = instances.get(dataDirectory) ?? new Map();
    instances.set(dataDirectory, scopes);
    return {
        pageScope(pairing) {
            const scope = scopes.get(pairing) ?? randomUUID();
            scopes.set(pairing, scope);
            return scope;
        },
    };
}
