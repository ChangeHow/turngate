import { parentPort, workerData } from 'node:worker_threads';
import { LogStore, type Row } from './diagnostics.js';

const port = parentPort!;
const store = new LogStore(workerData.dir, workerData.now);
port.on('message', async ({ op, rows, home, now }: { op: string; rows: Row[]; home: string; now: number }) => {
  let saved = false;
  try {
    store.write(rows);
    saved = true;
    if (op === 'prune') store.prune(now);
    if (op === 'close') store.close();
    port.postMessage({ saved, file: op === 'export' ? (await store.export(home, now)).file : undefined });
  } catch {
    port.postMessage({ saved });
  }
});
