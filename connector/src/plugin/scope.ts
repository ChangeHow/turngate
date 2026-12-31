import { randomUUID } from 'node:crypto';

// One process serves multiple workspaces, each with its own module graph.
const registry = Symbol.for('cc.changehow.turngate.openchamber.scopes');
type Scopes = Map<string | undefined, string>;
const instances = (globalThis as { [registry]?: Map<string, Scopes> })[registry] ??= new Map<string, Scopes>();

export function openChamberStateFor(dataDirectory: string) {
  const scopes = instances.get(dataDirectory) ?? new Map<string | undefined, string>();
  instances.set(dataDirectory, scopes);
  return {
    pageScope(pairing?: string) {
      const scope = scopes.get(pairing) ?? randomUUID();
      scopes.set(pairing, scope);
      return scope;
    },
  };
}
