import assert from 'node:assert/strict';
import { execFileSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import { readFileSync, readdirSync } from 'node:fs';
import { join } from 'node:path';

// Synthetic tool turns with varied, publicly distributed source. Use only
// named toolchain packages, never a user's workspace or session history.
function stdlib(size) {
  const root = join(execFileSync('go', ['env', 'GOROOT'], { encoding: 'utf8' }).trim(), 'src');
  const dirs = ['bytes', 'encoding/json', 'fmt', 'go/ast', 'go/parser', 'go/token', 'go/types',
    'io', 'net', 'net/http', 'os', 'path/filepath', 'reflect', 'runtime', 'sort', 'strconv',
    'strings', 'sync', 'testing', 'text/template', 'time', 'unicode'];
  const files = dirs.flatMap(dir => readdirSync(join(root, dir))
    .filter(f => f.endsWith('.go') && !f.endsWith('_test.go')).map(f => `${dir}/${f}`)).sort();
  const head = '{"model":"fixture-deepseek","stream":true,"messages":[';
  const tail = '{"role":"user","content":"Summarize the changes."}]}';
  const turns = [];
  let left = size - head.length - tail.length;
  for (const path of files) {
    const id = `call_${turns.length}`;
    const tool = { type: 'function', id, function: { name: 'read', arguments: JSON.stringify({ path }) } };
    const turn = [
      { role: 'user', content: `Review ${path}.` },
      { role: 'assistant', content: '', tool_calls: [tool] },
      { role: 'tool', tool_call_id: id, content: readFileSync(join(root, path), 'utf8') },
    ].map(m => JSON.stringify(m)).join(',') + ',';
    const length = Buffer.byteLength(turn);
    if (length > left) continue;
    turns.push(turn);
    left -= length;
    if (left < 350) break;
  }
  assert.ok(turns.length && left < 1500, 'Not enough Go source for this workload');
  return Buffer.from(head + turns.join('') + ' '.repeat(left) + tail);
}

// Vary identifiers and literal values in the generated code baseline.
export function payload(size, kind = 'code') {
  if (kind === 'stdlib') return stdlib(size);
  assert.ok(['code', 'history', 'binary'].includes(kind));
  const head = '{"model":"fixture-deepseek","stream":true,"messages":[{"role":"user","content":"';
  const tail = '"}]}';
  const length = size - head.length - tail.length;
  const chunks = [];
  let used = 0, seed = 42;
  const next = () => {
    seed = (Math.imul(1664525, seed) + 1013904223) >>> 0;
    return seed.toString(36);
  };
  if (kind === 'binary') {
    chunks.push(randomBytes(Math.ceil(length * 3 / 4)).toString('base64').slice(0, length));
    used = length;
  }
  if (kind === 'history') {
    for (let round = 0; ; round++) {
      const file = `src/routes/${next()}.ts`;
      const turn = `Check ${file} for duplicate routes in ${next()}.` +
        `"},{"role":"assistant","content":"I will inspect ${file}.","tool_calls":[{"id":"call_${round}","type":"function","function":{"name":"read","arguments":"{\\"path\\":\\"${file}\\"}"}}]},` +
        `{"role":"tool","tool_call_id":"call_${round}","content":"` +
        `export function route(name: string) { return handlers[name] ?? fallback; }\\n`.repeat(16) +
        `"},{"role":"assistant","content":"The handler in ${file} falls back when the name is missing."},{"role":"user","content":"`;
      if (used + turn.length > length) break;
      chunks.push(turn);
      used += turn.length;
    }
  }
  for (let index = 0; used < length; index++) {
    const line = `export function lookup_${index}(key: string) { return table_${next()}[key] ?? '${next()}-${next()}'; }\\n`;
    if (used + line.length > length) break;
    chunks.push(line);
    used += line.length;
  }
  const bytes = Buffer.from(head + chunks.join('') + ' '.repeat(length - used) + tail);
  assert.equal(bytes.length, size);
  return bytes;
}

export function quantiles(times) {
  times.sort((a, b) => a - b);
  return [50, 95, 99].map(p => +times[Math.ceil(times.length * p / 100) - 1].toFixed(3));
}

export async function measure(url, key, raw, expected, compress) {
  const start = performance.now();
  const headers = { 'content-type': 'application/json' };
  if (key) headers.authorization = `Bearer ${key}`;
  if (compress) headers['content-encoding'] = 'gzip';
  const res = await fetch(url, {
    method: 'POST', body: compress ? await compress(raw) : raw, headers,
    signal: AbortSignal.timeout(90000), redirect: 'error',
  });
  assert.equal(res.status, 200);
  let first, text = '';
  // The synthetic fixture is ASCII. Include the entire first SSE frame, even
  // when the event delimiter spans multiple reads.
  for await (const chunk of res.body) {
    text += Buffer.from(chunk.buffer, chunk.byteOffset, chunk.byteLength).toString('latin1');
    if (first === undefined && text.includes('\n\n')) first = performance.now() - start;
  }
  const full = performance.now() - start;
  assert.ok(first !== undefined && text === expected, 'incomplete or altered stream');
  return { first, full };
}
