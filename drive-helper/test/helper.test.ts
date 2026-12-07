// SPDX-License-Identifier: GPL-3.0-only
//
// Run with `npm test`: Node strips the types itself, so these run the
// modules as they are, against fakes of the few SDK calls each one makes.

import assert from 'node:assert/strict';
import { mkdtempSync } from 'node:fs';
import { request } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';

import { Changes, IDLE_PAUSE_MS } from '../src/changes.ts';
import { CHUNK, ChunkCache, Content, Readers, Slots, type FileRef } from '../src/content.ts';
import { limit } from '../src/limit.ts';
import { serve, SWITCH_AFTER } from '../src/serve.ts';
import { LISTING_MAX_AGE_MS, toEntry, Tree, validName } from '../src/tree.ts';

// --- a fake Drive --------------------------------------------------------

// fakeStream behaves as the SDK's BufferedSeekableStream does where it
// matters: reads hand back what is there, and after the end it is closed —
// a seek back opens nothing, and reads come back empty.
function fakeStream(data: Uint8Array) {
    let position = 0;
    let closed = false;

    return {
        async read(n: number) {
            if (closed) {
                return { value: new Uint8Array(0), done: true };
            }

            const value = data.subarray(position, position + n);
            position += value.byteLength;
            const done = position >= data.byteLength;
            if (done) {
                closed = true;
            }

            return { value, done };
        },
        async seek(p: number) {
            position = p;
        },
        cancel: async () => {
            throw new TypeError('ReadableStream is locked');
        },
    };
}

function bytes(n: number) {
    const out = new Uint8Array(n);
    for (let i = 0; i < n; i++) {
        out[i] = i % 251;
    }

    return out;
}

// fakeDownloads counts what the SDK would count: slots taken, and slots given
// back — which only an abort does.
function fakeDownloads(data: Uint8Array, opts: { seekable?: boolean; delayMs?: number; badSignature?: boolean } = {}) {
    const state = { taken: 0, freed: 0, opened: 0, whole: 0 };

    return {
        state,
        async getFileDownloader(_uid: string, signal?: AbortSignal) {
            state.taken++;
            signal?.addEventListener('abort', () => state.freed++, { once: true });

            return {
                getSeekableStream() {
                    if (opts.seekable === false) {
                        throw new Error('Revision does not have defined claimed block sizes');
                    }

                    state.opened++;

                    const stream = fakeStream(data);
                    const read = stream.read;
                    stream.read = async (n: number) => {
                        if (opts.delayMs) {
                            await new Promise((r) => setTimeout(r, opts.delayMs));
                        }

                        return read(n);
                    };

                    return stream as never;
                },
                downloadToStream(stream: WritableStream<Uint8Array>) {
                    state.whole++;
                    const done = (async () => {
                        const writer = stream.getWriter();
                        for (let at = 0; at < data.byteLength; at += CHUNK) {
                            if (signal?.aborted) {
                                throw new Error('aborted');
                            }

                            await writer.write(data.subarray(at, at + CHUNK));
                        }

                        // The manifest is checked once every block is in.
                        if (opts.badSignature) {
                            throw new Error('manifest signature verification failed');
                        }

                        await writer.close();
                    })();

                    return { completion: () => done };
                },
            };
        },
    };
}

const file = (size: number, revision = 'r1'): FileRef => ({ uid: 'node', revision, size });

// --- limit -------------------------------------------------------------------

test('limit runs no more than n at once', async () => {
    const run = limit(2);
    let running = 0;
    let most = 0;

    await Promise.all(
        Array.from({ length: 8 }, () =>
            run(async () => {
                running++;
                most = Math.max(most, running);
                await new Promise((r) => setTimeout(r, 2));
                running--;
            }),
        ),
    );

    assert.equal(most, 2);
});

// --- names and the tree --------------------------------------------------------

test('names that are not path segments are refused', () => {
    for (const bad of ['', '.', '..', 'a/b', 'nul\0']) {
        assert.equal(validName(bad), false, JSON.stringify(bad));
    }

    assert.equal(validName('holiday.jpg'), true);
});

function node(uid: string, name: string, type: 'file' | 'folder' = 'file') {
    return {
        uid,
        name: { ok: true, value: name },
        type,
        modificationTime: new Date(0),
        treeEventScopeId: 'vol',
        activeRevision: type === 'file' ? { uid: `${uid}-r`, claimedSize: 3 } : undefined,
    } as never;
}

function fakeTree(children: Record<string, unknown[]>) {
    const calls: string[] = [];

    return {
        calls,
        source: {
            async getMyFilesRootFolder() {
                return node('root', '', 'folder');
            },
            async *iterateFolderChildren(uid: string) {
                calls.push(uid);
                yield* (children[uid] ?? []) as never[];
            },
        },
    };
}

test('the tree leaves out names that would walk out of a folder', async () => {
    const { source } = fakeTree({ root: [node('a', '..', 'folder'), node('b', 'x/y'), node('c', 'ok.txt')] });
    const tree = new Tree(source);

    const root = await tree.rootEntry();
    const names = [...(await tree.list(root.uid)).keys()];

    assert.deepEqual(names, ['ok.txt']);
    assert.equal(await tree.resolve('/../ok.txt'), undefined);
});

test('a move drops the folder it left, not only the one it went to', async () => {
    const { source, calls } = fakeTree({ root: [node('docs', 'Docs', 'folder'), node('old', 'Old', 'folder')], old: [node('f', 'f.txt')] });
    const tree = new Tree(source);

    await tree.resolve('/Old/f.txt');
    await tree.resolve('/Old/f.txt');
    assert.deepEqual(calls, ['root', 'old'], 'listed once each, then cached');

    // Proton reports the move with the new parent only.
    tree.changed('f', 'docs');
    await tree.resolve('/Old/f.txt');

    assert.deepEqual(calls, ['root', 'old', 'old'], 'the old folder was listed again');
});

test('a listing is fetched again once it is too old, even with no event', async () => {
    let now = 0;
    const { source, calls } = fakeTree({ root: [] });
    const tree = new Tree(source, () => now);

    const root = await tree.rootEntry();
    await tree.list(root.uid);
    now += LISTING_MAX_AGE_MS + 1;
    await tree.list(root.uid);

    assert.deepEqual(calls, ['root', 'root']);
});

// --- readers and download slots -----------------------------------------------

test('a revision the seekable route cannot read gives its slot back', async () => {
    const downloads = fakeDownloads(bytes(10), { seekable: false });
    const readers = new Readers(downloads);

    await assert.rejects(readers.take(file(10)));
    assert.equal(downloads.state.freed, downloads.state.taken, 'every slot taken was freed');
});

test('a reader that reached the end is never reused', async () => {
    const data = bytes(CHUNK + 10);
    const downloads = fakeDownloads(data);
    const content = new Content(downloads, new ChunkCache(0)); // no cache: every chunk from Proton
    const f = file(data.byteLength);

    // Read the end first, as a player reading an MP4's index does.
    let reader = await content.readers.take(f);
    const tail = await content.chunk(f, 1, async () => reader);
    assert.equal(tail.byteLength, 10);
    assert.equal(reader.ended, true);
    content.readers.give(f, reader);

    // Then the start: it must come back whole, from a fresh reader.
    reader = await content.readers.take(f);
    const head = await content.chunk(f, 0, async () => reader);
    assert.equal(head.byteLength, CHUNK);
    assert.deepEqual(head, data.subarray(0, CHUNK));
    assert.equal(downloads.state.opened, 2, 'the ended reader was not handed out again');
});

test('the idle pool is small, and what leaves it gives its slot back', async () => {
    const downloads = fakeDownloads(bytes(CHUNK * 3));
    const readers = new Readers(downloads, new Slots(), 30_000, 2);

    for (const revision of ['a', 'b', 'c', 'd']) {
        const f = file(CHUNK * 3, revision);
        readers.give(f, await readers.take(f));
    }

    assert.equal(readers.size, 2);
    assert.equal(downloads.state.freed, 2, 'the two pushed out were aborted');

    readers.dropAll();
    assert.equal(downloads.state.freed, 4);
});

test('a new revision is not served from the old one', async () => {
    const content = new Content(fakeDownloads(bytes(10)));
    const old = file(10, 'r1');

    let reader = await content.readers.take(old);
    await content.chunk(old, 0, async () => reader);
    assert.ok(content.cache.get('node@r1', 0));
    assert.equal(content.cache.get('node@r2', 0), undefined);

    content.forget('node');
    assert.equal(content.cache.get('node@r1', 0), undefined);
    assert.equal(content.cache.bytes, 0);
});

test('the cache keeps to its budget, oldest first, and never caches nothing', () => {
    const cache = new ChunkCache(3);
    cache.put('k', 0, new Uint8Array(2));
    cache.put('k', 1, new Uint8Array(2));
    cache.put('k', 2, new Uint8Array(0));

    assert.equal(cache.get('k', 0), undefined);
    assert.ok(cache.get('k', 1));
    assert.equal(cache.get('k', 2), undefined);
    assert.ok(cache.bytes <= 3);
});

// --- following changes ----------------------------------------------------------

test('following changes pauses when idle and catches up before answering', async () => {
    let now = 0;
    const scopes: string[] = [];
    const seen: string[] = [];
    let events = [{ type: 'fast_forward', eventId: 'e1' }] as unknown[];

    const changes = new Changes(
        {
            async getEventScheduler() {
                return { addScope: (s: string) => scopes.push(`+${s}`), removeScope: (s: string) => scopes.push(`-${s}`) };
            },
            async *iterateEvents() {
                yield* events as never[];
                events = [];
            },
        },
        'vol',
        { node: (uid) => seen.push(uid), everything: () => seen.push('*') },
        () => {},
        () => now,
    );

    await changes.start();
    await changes.catchUp();
    assert.deepEqual(seen, [], 'a fast-forward drops nothing');

    now += IDLE_PAUSE_MS + 1;
    changes.idle();
    assert.equal(changes.paused, true);
    assert.deepEqual(scopes, ['+vol', '-vol']);

    events = [{ type: 'node_updated', nodeUid: 'f', parentNodeUid: 'p', eventId: 'e2' }];
    await changes.touch();

    assert.deepEqual(seen, ['f'], 'the change was applied before touch returned');
    assert.equal(changes.paused, false);
    assert.deepEqual(scopes, ['+vol', '-vol', '+vol']);
});

// --- serving ------------------------------------------------------------------

function startServer(data: Uint8Array, opts: Parameters<typeof fakeDownloads>[1] = {}) {
    const downloads = fakeDownloads(data, opts);
    const content = new Content(downloads);
    const entry = { uid: 'node', name: 'f', type: 'file' as const, size: data.byteLength, mtime: '', revision: 'r1' };
    const tree = { resolve: async () => entry, list: async () => new Map() } as unknown as Tree;

    const socket = join(mkdtempSync(join(tmpdir(), 'helper-test-')), 's');
    const server = serve({ tree, content, downloads, writes: {} as never, touch: async () => {}, log: () => {} }, socket, () => {});

    return { downloads, content, socket, server };
}

function get(socket: string, path: string, take?: number): Promise<Buffer> {
    return new Promise((resolve, reject) => {
        const req = request({ socketPath: socket, path }, (res) => {
            const parts: Buffer[] = [];
            let got = 0;

            res.on('data', (part: Buffer) => {
                parts.push(part);
                got += part.byteLength;

                // Like a client that wanted a range and then hangs up.
                if (take !== undefined && got >= take) {
                    req.destroy();
                    resolve(Buffer.concat(parts));
                }
            });
            res.on('end', () => resolve(Buffer.concat(parts)));

            // A response cut short on purpose ends here, with what came.
            res.on('error', () => {});
            res.on('close', () => resolve(Buffer.concat(parts)));
        });

        req.on('error', (error) => (take === undefined ? reject(error) : undefined));
        req.end();
    });
}

test('a client hanging up mid-file frees what it held', async () => {
    const data = bytes(CHUNK * 6);
    const { downloads, content, socket, server } = startServer(data);

    try {
        await new Promise((r) => server.once('listening', r));

        // From the middle: the chunked route, through a reader.
        await get(socket, `/read?path=/f&offset=${CHUNK + 5}`, 1024);
        // From the start: the whole-file route, through downloadToStream.
        await get(socket, '/read?path=/f&offset=0', 1024);

        // Give the helper a moment to notice.
        await new Promise((r) => setTimeout(r, 100));

        // The whole-file download was aborted; the chunked reader went back
        // to the idle pool, which is the only thing still holding a slot.
        const held = downloads.state.taken - downloads.state.freed;
        assert.equal(held, 1, `${held} slots still held`);

        content.readers.dropAll();
        assert.equal(downloads.state.taken, downloads.state.freed, 'every slot back once the pool is emptied');
    } finally {
        server.close();
    }
});

test('a whole file comes back whole, and a bad offset is refused', async () => {
    const data = bytes(CHUNK * 2 + 7);
    const { socket, server } = startServer(data);

    try {
        await new Promise((r) => server.once('listening', r));

        const whole = await get(socket, '/read?path=/f&offset=0');
        assert.equal(whole.byteLength, data.byteLength);
        assert.deepEqual(new Uint8Array(whole), data);

        const from = await get(socket, `/read?path=/f&offset=${CHUNK + 3}`);
        assert.deepEqual(new Uint8Array(from), data.subarray(CHUNK + 3));

        const bad = await get(socket, '/read?path=/f&offset=-1');
        assert.match(bad.toString(), /bad offset/);
    } finally {
        server.close();
    }
});

test('a size or time no file can have is not passed on', () => {
    for (const [claimedSize, want] of [[1.5, 7], [1e300, 7], [-3, 7], [42, 42]] as const) {
        const entry = toEntry(
            {
                uid: 'f',
                type: 'file',
                modificationTime: new Date(Date.UTC(2026, 0, 1)),
                totalStorageSize: 7,
                activeRevision: { uid: 'r', claimedSize, claimedModificationTime: new Date(8.64e15) },
            } as never,
            'f',
        );

        assert.equal(entry.size, want, `claimed ${claimedSize}`);
        assert.equal(entry.mtime, '2026-01-01T00:00:00.000Z', 'the year 275760 is not a time');
    }
});

// --- what the second review found --------------------------------------------

test('slots: an idle reader is pushed out before anything waits, and a waiter can give up', async () => {
    const slots = new Slots(1);
    let evicted = 0;
    slots.evict = () => {
        if (evicted) {
            return false;
        }

        evicted++;
        slots.release();

        return true;
    };

    await slots.acquire();
    await slots.acquire(); // pushed out the "idle reader" holding the first
    assert.equal(evicted, 1);

    const gone = new AbortController();
    const waiting = slots.acquire(gone.signal);
    gone.abort();
    await assert.rejects(waiting);

    slots.release();
    assert.equal(slots.inUse, 0, 'the abandoned wait took nothing');
});

test('nine reads at once all finish: nothing waits on what it holds', async () => {
    const data = bytes(CHUNK * 4 + 11);
    const { downloads, content, socket, server } = startServer(data, { delayMs: 5 });

    try {
        await new Promise((r) => server.once('listening', r));

        const reads = Array.from({ length: 9 }, (_, i) => get(socket, `/read?path=/f&offset=${1 + i}`));
        const results = await Promise.race([
            Promise.all(reads),
            new Promise<never>((_, reject) => setTimeout(() => reject(new Error('reads hung')), 10_000)),
        ]);

        results.forEach((got, i) => assert.equal(got.byteLength, data.byteLength - 1 - i, `read ${i}`));

        content.readers.dropAll();
        assert.equal(content.slots.inUse, 0, 'every slot back');
        assert.equal(downloads.state.taken, downloads.state.freed);
    } finally {
        server.close();
    }
});

test('a read from the start begins in chunks, then hands over to the whole-file download', async () => {
    const data = bytes(SWITCH_AFTER * 3 + 5);
    const { downloads, content, socket, server } = startServer(data);

    try {
        await new Promise((r) => server.once('listening', r));

        const got = await get(socket, '/read?path=/f&offset=0');
        assert.deepEqual(new Uint8Array(got), data);
        assert.equal(downloads.state.whole, 1, 'handed over once');
        assert.ok(content.cache.get('node@r1', 0), 'the start was cached on the way');
    } finally {
        server.close();
    }
});

test('a file whose signature fails is cut short, not served whole', async () => {
    const data = bytes(SWITCH_AFTER * 3 + 5);
    const { socket, server } = startServer(data, { badSignature: true });

    try {
        await new Promise((r) => server.once('listening', r));

        const got = await get(socket, '/read?path=/f&offset=0').catch(() => Buffer.alloc(0));
        assert.ok(got.byteLength < data.byteLength, `${got.byteLength} of ${data.byteLength} bytes came through`);
    } finally {
        server.close();
    }
});

test('after a pause, every request waits for the catch-up, not only the first', async () => {
    let now = 0;
    let release!: () => void;
    const gate = new Promise<void>((r) => (release = r));
    let applied = false;
    let events: unknown[] = [{ type: 'fast_forward', eventId: 'e1' }];

    const changes = new Changes(
        {
            async getEventScheduler() {
                return { addScope() {}, removeScope() {} };
            },
            async *iterateEvents() {
                const batch = events;
                events = [];
                if (batch.length && (batch[0] as { eventId: string }).eventId === 'e2') {
                    await gate;
                }

                yield* batch as never[];
            },
        },
        'vol',
        { node: () => (applied = true), everything: () => {} },
        () => {},
        () => now,
    );

    await changes.start();
    await changes.catchUp();
    now += IDLE_PAUSE_MS + 1;
    changes.idle();

    events = [{ type: 'node_updated', nodeUid: 'f', eventId: 'e2' }];
    const first = changes.touch();
    const second = changes.touch();

    let secondDone = false;
    void second.then(() => (secondDone = true));
    await new Promise((r) => setTimeout(r, 20));
    assert.equal(secondDone, false, 'the second request did not run ahead of the catch-up');

    release();
    await Promise.all([first, second]);
    assert.equal(applied, true);
});

test('a catch-up that outlives its pause leaves following paused', async () => {
    let now = 0;
    let release!: () => void;
    const gate = new Promise<void>((r) => (release = r));
    const scopes: string[] = [];

    const changes = new Changes(
        {
            async getEventScheduler() {
                return {
                    addScope: (s: string) => scopes.push(`+${s}`),
                    removeScope: (s: string) => scopes.push(`-${s}`),
                };
            },
            async *iterateEvents() {
                // Offline, the SDK retries far longer than an idle pause.
                await gate;

                yield { type: 'fast_forward', eventId: 'e1' } as never;
            },
        },
        'vol',
        { node: () => {}, everything: () => {} },
        () => {},
        () => now,
    );

    await changes.start();
    now += IDLE_PAUSE_MS + 1;
    changes.idle();
    assert.deepEqual(scopes, ['+vol', '-vol']);

    // One request resumes, and then nothing asks again: the idle timer comes
    // round a second time while the catch-up is still running.
    const resumed = changes.touch();
    now += IDLE_PAUSE_MS + 1;
    changes.idle();
    assert.equal(changes.paused, true, 'the idle timer paused it again');

    release();
    await resumed;

    assert.deepEqual(scopes, ['+vol', '-vol'], 'the catch-up did not re-arm the poller');
    assert.equal(changes.paused, true, 'and it is still pausable');

    // A later request still resumes properly.
    await changes.touch();
    assert.deepEqual(scopes, ['+vol', '-vol', '+vol']);
    assert.equal(changes.paused, false);
});

test('a first catch-up that failed makes the next fast-forward drop everything', async () => {
    let fail = true;
    const dropped: string[] = [];

    const changes = new Changes(
        {
            async getEventScheduler() {
                return { addScope() {}, removeScope() {} };
            },
            async *iterateEvents() {
                if (fail) {
                    fail = false;
                    throw new Error('offline');
                }

                yield { type: 'fast_forward', eventId: 'e9' } as never;
            },
        },
        'vol',
        { node: () => {}, everything: () => dropped.push('*') },
        () => {},
    );

    await changes.catchUp();
    await changes.catchUp();
    assert.deepEqual(dropped, ['*'], 'what happened in the gap is not trusted');
});
