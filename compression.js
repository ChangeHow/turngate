import { spawn } from 'node:child_process';
import { existsSync } from 'node:fs';
import { fileURLToPath } from 'node:url';
export const maxBody = 32 << 20;
const native = new URL('./turngate-compress', import.meta.url);
const executable = fileURLToPath(existsSync(native) ? native
    : new URL(`./bin/turngate-compress-${process.platform}-${process.arch}`, import.meta.url));
// The child receives only length-prefixed bodies on two private pipes. No
// inherited environment, headers, files, network listener or per-call spawn.
function start(program, stopped) {
    const child = spawn(program, [], { env: {}, stdio: ['pipe', 'pipe', 'ignore'] });
    const closed = new Promise(resolve => child.once('close', () => resolve()));
    const pending = new Map();
    let next = 0;
    let frame;
    let ended = false;
    function stop() {
        if (ended)
            return;
        ended = true;
        stopped();
        child.stdin.destroy();
        child.stdout.destroy();
        child.kill();
        for (const job of pending.values())
            job.finish();
        pending.clear();
    }
    for (const stream of [child, child.stdin, child.stdout])
        stream.on('error', stop);
    child.once('close', stop);
    child.stdout.on('readable', () => {
        while (!ended) {
            if (!frame) {
                const header = child.stdout.read(8);
                if (!header)
                    return;
                if (header.length !== 8)
                    return stop();
                frame = { id: header.readUInt32BE(0), size: header.readUInt32BE(4) };
            }
            const job = pending.get(frame.id);
            if (!job || frame.size >= job.size)
                return stop();
            const data = frame.size ? child.stdout.read(frame.size) : undefined;
            if (data === null)
                return;
            if (data && data.length !== frame.size)
                return stop();
            pending.delete(frame.id);
            frame = undefined;
            job.finish(data);
        }
    });
    return {
        async close() {
            stop();
            await closed;
        },
        encode(data, encoding, signal) {
            return new Promise(resolve => {
                const id = next = (next + 1) >>> 0;
                const header = Buffer.allocUnsafe(9);
                header.writeUInt32BE(id, 0);
                header.writeUInt32BE(data.length, 4);
                header[8] = encoding === 'zstd' ? 2 : 1;
                // A cancelled frame still has to be drained so parallel jobs can finish.
                const abort = () => resolve(undefined);
                signal.addEventListener('abort', abort, { once: true });
                const timeout = setTimeout(stop, 10_000);
                pending.set(id, { size: data.length, finish(result) {
                        clearTimeout(timeout);
                        signal.removeEventListener('abort', abort);
                        resolve(result);
                    } });
                child.stdin.cork();
                child.stdin.write(header);
                child.stdin.write(data);
                child.stdin.uncork();
            });
        },
    };
}
export function compressor(program = executable) {
    let worker;
    let closed = false;
    return {
        async encode(data, encoding, signal) {
            if (closed || signal.aborted || !data.length || data.length > maxBody)
                return;
            worker ??= start(program, () => { worker = undefined; });
            return worker.encode(data, encoding, signal);
        },
        async close() {
            closed = true;
            await worker?.close();
        },
    };
}
