// Only fixed classifications and numbers cross the reporting boundary. Never
// accept a message, URL, model name, request, error object or stack as a field.
const scopes = ['setup', 'loopback', 'models', 'catalog', 'responses', 'chat', 'quota', 'usage',
  'gpt', 'glm', 'deepseek', 'preferences', 'compression'] as const;
const outcomes = ['local', 'remote', 'missing', 'invalid', 'unavailable', 'unsaved', 'ok', 'http',
  'dns', 'tls', 'refused', 'reset', 'network', 'timeout', 'cancelled', 'interrupted', 'fallback'] as const;
type Scope = typeof scopes[number];
export type Outcome = typeof outcomes[number];
type Counter = {
  scope: Scope; outcome: Outcome; status: number; count: number; total: number; max: number; last: number;
};

export function networkFailure(code: unknown): Outcome {
  if (typeof code !== 'string') return 'network';
  if (code === 'ENOTFOUND' || code === 'EAI_AGAIN') return 'dns';
  if (/^(?:ERR_TLS_|ERR_SSL_|CERT_|ERR_OSSL_|UNABLE_TO_|DEPTH_ZERO_|SELF_SIGNED_)/.test(code)) return 'tls';
  if (code === 'ECONNREFUSED') return 'refused';
  if (code === 'ECONNRESET' || code === 'EPIPE') return 'reset';
  if (code === 'ETIMEDOUT') return 'timeout';
  return 'network';
}

export class Diagnostics {
  private readonly counters = new Map<string, Counter>();

  add(scope: Scope, outcome: Outcome, status = 0, elapsed = 0) {
    const ms = Math.max(0, Math.round(elapsed));
    this.merge({ scope, outcome, status, count: 1, total: ms, max: ms, last: Math.floor(Date.now() / 60000) });
  }

  // A service can see multiple local OpenCode locations. Revalidate their
  // counters before merging; never forward arbitrary IPC fields to GitHub.
  merge(row: Counter) {
    if (!row || !scopes.includes(row.scope) || !outcomes.includes(row.outcome)) return;
    const { scope, outcome, status, count, total, max, last } = row;
    if (![status, count, total, max, last].every(n => Number.isSafeInteger(n) && n >= 0)
      || status > 599 || !count || last > 144000000000) return;
    const key = `${scope}:${outcome}:${status}`;
    const previous = this.counters.get(key);
    this.counters.delete(key);
    this.counters.set(key, { scope, outcome, status, count: count + (previous?.count ?? 0),
      total: total + (previous?.total ?? 0), max: Math.max(max, previous?.max ?? 0), last: Math.max(last, previous?.last ?? 0) });
    if (this.counters.size > 64) this.counters.delete(this.counters.keys().next().value!);
  }

  snapshot() {
    return { counters: [...this.counters.values()] };
  }

  report(instances: number) {
    const lines = [`${process.platform}/${process.arch} · instances=${instances}`,
      'UTC (last) | scope | result | HTTP | count | avg/max ms'];
    for (const row of this.snapshot().counters.sort((a, b) => b.last - a.last)) {
      const time = new Date(row.last * 60000).toISOString().slice(0, 16).replace('T', ' ');
      lines.push(`${time} | ${row.scope} | ${row.outcome} | ${row.status || '-'} | ${row.count} | ${Math.round(row.total / row.count)}/${row.max}`);
    }
    return { instances, report: lines.join('\n') };
  }
}
