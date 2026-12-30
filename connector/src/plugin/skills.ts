import { randomUUID } from 'node:crypto';
import { object } from '../gateway.js';
import type { Skills } from '../contracts.js';

// Volatile counters. Never log tool inputs or send session IDs over IPC.
export function skillActivity(now = () => new Date()) {
  const date = (offset = 0) => {
    const d = new Date(now());
    d.setDate(d.getDate() + offset);
    return [d.getFullYear(), String(d.getMonth() + 1).padStart(2, '0'), String(d.getDate()).padStart(2, '0')].join('-');
  };
  const start = date();
  const days = new Map<string, Map<string, { count: number; sessions: Set<string> }>>();
  function prune() {
    const first = date(-13);
    for (const key of days.keys()) if (key < first) days.delete(key);
  }
  function observe(event: { tool: string; sessionID: string; status: string; input: unknown }) {
    const day = date();
    if (!days.has(day)) { prune(); days.set(day, new Map()); }
    const records = days.get(day)!;
    function add(name: string) {
      const row = records.get(name) ?? { count: 0, sessions: new Set<string>() };
      row.count++;
      row.sessions.add(event.sessionID);
      records.set(name, row);
    }
    add('');
    if (event.tool !== 'skill' || event.status !== 'completed') return;
    const input = object(event.input);
    const id = input?.id ?? input?.name;
    if (typeof id === 'string' && /^[\w./:-]{1,128}$/.test(id)) add(id);
  }
  function report(): Skills {
    prune();
    const dates = Array.from({ length: 7 }, (_, i) => date(i - 6));
    const names = new Set(dates.flatMap(day => [...(days.get(day)?.keys() ?? [])]));
    names.delete('');
    const coverage = (name: string) => new Set(dates.flatMap(day => [...(days.get(day)?.get(name)?.sessions ?? [])])).size;
    const skills = [...names].map(name => ({
      name, sessions: coverage(name),
      daily: dates.map(day => days.get(day)?.get(name)?.count ?? 0),
      previous: start > date(-13) ? null : dates.reduce((n, _, i) => n + (days.get(date(i - 13))?.get(name)?.count ?? 0), 0),
    }));
    return { dates, sessions: coverage(''), skills };
  }
  return { observe, report };
}

function openChamberState() {
  const scopes = new Map<string | undefined, string>();
  return {
    activity: skillActivity(),
    pageScope(pairing?: string) {
      const existing = scopes.get(pairing);
      if (existing) return existing;
      const scope = randomUUID();
      scopes.set(pairing, scope);
      return scope;
    },
  };
}

const registry = Symbol.for('cc.changehow.turngate.openchamber.v1');
type InstanceState = ReturnType<typeof openChamberState>;
const instances = (globalThis as { [registry]?: Map<string, InstanceState> })[registry] ??= new Map<string, InstanceState>();

// One OpenCode process serves the instance's workspaces, which can reload this module independently.
export function openChamberStateFor(dataDirectory: string) {
  const existing = instances.get(dataDirectory);
  if (existing) return existing;
  const state = openChamberState();
  instances.set(dataDirectory, state);
  return state;
}
