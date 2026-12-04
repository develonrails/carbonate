// SPDX-License-Identifier: GPL-3.0-only

import type { SeekableReadableStream } from '@protontech/drive-sdk';

// Files are read, cached and served in chunks of this size, always aligned
// to it, so that a chunk read once can be found again by its index. Drive
// stores files in 4 MiB blocks; a quarter of one keeps the first bytes quick.
export const CHUNK = 1 << 20;

// Decrypted chunks kept in memory, across files, for reads that come back:
// a viewer seeking, a player buffering ahead and then back. Least recently
// used goes first.
export const CACHE_BUDGET = 64 << 20;

// An open reader is kept this long after a request, for the next one —
// usually the continuation of the same file — to carry on from where it
// stopped, without fetching the revision and the block again.
export const READER_IDLE_MS = 10_000;

// At most this many readers are kept waiting. Each holds a download slot and
// up to a block of buffered data, so the pool is small and the oldest goes
// first — and goes sooner still when something new needs its slot.
export const IDLE_READERS = 2;

// SDK_SLOTS is how many downloads the SDK runs at once; the rest wait in its
// queue. Carbonate counts the same slots itself (see Slots).
export const SDK_SLOTS = 5;

// Slots mirrors the SDK's download slots, so that carbonate never asks for
// one the SDK will not have: an idle reader holds a slot too, and a request
// waiting in the SDK's queue cannot be told the client has gone. Here, it
// can — acquire gives up when its signal aborts — and an idle reader is
// pushed out before anything new is made to wait.
export class Slots {
    private used = 0;
    private waiting: Array<{ resolve: () => void; reject: (e: unknown) => void }> = [];
    private readonly size: number;

    // evict, when all slots are taken, frees one held by an idle reader, if
    // there is one; it returns whether it did.
    evict: () => boolean = () => false;

    constructor(size = SDK_SLOTS) {
        this.size = size;
    }

    async acquire(signal?: AbortSignal): Promise<void> {
        signal?.throwIfAborted();

        if (this.used >= this.size) {
            this.evict();
        }

        if (this.used < this.size) {
            this.used++;

            return;
        }

        await new Promise<void>((resolve, reject) => {
            const waiter = {
                resolve: () => {
                    signal?.removeEventListener('abort', abort);
                    resolve();
                },
                reject,
            };
            const abort = () => {
                this.waiting = this.waiting.filter((w) => w !== waiter);
                reject(signal?.reason ?? new Error('aborted'));
            };

            signal?.addEventListener('abort', abort, { once: true });
            this.waiting.push(waiter);
        });
    }

    release() {
        const next = this.waiting.shift();
        if (next) {
            // The slot passes straight to the next in line.
            next.resolve();

            return;
        }

        this.used--;
    }

    get inUse() {
        return this.used;
    }
}

// The part of a file a reader is for.
export type FileRef = { uid: string; revision: string; size: number };

// What reading needs from the SDK.
export interface Downloads {
    getFileDownloader(nodeUid: string, signal?: AbortSignal): Promise<{ getSeekableStream(): SeekableReadableStream }>;
}

// A reader is an open seekable stream, and the means to end it. The SDK only
// gives a download slot back when its download ends, fails or is aborted —
// cancelling the stream does not do it — so every reader carries the
// AbortController it was opened with, and is always ended by aborting it.
export type Reader = {
    controller: AbortController;
    slots: Slots;
    released: boolean;
    stream: SeekableReadableStream;
    position: number;
    // ended is set once the stream reached the end of the file. The SDK
    // closes it then: seeking back opens nothing and reads come back empty,
    // so an ended reader is never used again.
    ended: boolean;
    timer?: ReturnType<typeof setTimeout>;
};

export function revisionKey(file: FileRef): string {
    return `${file.uid}@${file.revision}`;
}

export class ChunkCache {
    private chunks = new Map<string, Uint8Array>();
    private size = 0;
    private readonly budget: number;

    constructor(budget = CACHE_BUDGET) {
        this.budget = budget;
    }

    get(key: string, index: number): Uint8Array | undefined {
        const k = `${key}:${index}`;
        const chunk = this.chunks.get(k);
        if (chunk) {
            // Map iteration order is insertion order: re-inserting marks it
            // as recently used.
            this.chunks.delete(k);
            this.chunks.set(k, chunk);
        }

        return chunk;
    }

    put(key: string, index: number, chunk: Uint8Array) {
        const k = `${key}:${index}`;
        if (chunk.byteLength === 0 || this.chunks.has(k) || chunk.byteLength > this.budget) {
            return;
        }

        this.chunks.set(k, chunk);
        this.size += chunk.byteLength;

        for (const [oldest, old] of this.chunks) {
            if (this.size <= this.budget) {
                break;
            }

            this.chunks.delete(oldest);
            this.size -= old.byteLength;
        }
    }

    // drop forgets every chunk of a node, whatever its revision.
    drop(nodeUid: string) {
        for (const [k, chunk] of this.chunks) {
            if (k.startsWith(`${nodeUid}@`)) {
                this.chunks.delete(k);
                this.size -= chunk.byteLength;
            }
        }
    }

    clear() {
        this.chunks.clear();
        this.size = 0;
    }

    get bytes() {
        return this.size;
    }
}

// Readers keeps a few idle readers, one per revision. A second request for a
// revision whose reader is busy gets one of its own, which is not kept.
export class Readers {
    private idle = new Map<string, Reader>();
    private readonly downloads: Downloads;
    private readonly idleMs: number;
    private readonly max: number;
    readonly slots: Slots;

    constructor(downloads: Downloads, slots = new Slots(), idleMs = READER_IDLE_MS, max = IDLE_READERS) {
        this.downloads = downloads;
        this.slots = slots;
        this.idleMs = idleMs;
        this.max = max;

        slots.evict = () => {
            const oldest = this.idle.keys().next();
            if (oldest.done) {
                return false;
            }

            this.drop(oldest.value);

            return true;
        };
    }

    // take returns the idle reader for the file, or opens one. signal is the
    // request's: if its client goes while this waits for a slot, it stops
    // waiting.
    async take(file: FileRef, signal?: AbortSignal): Promise<Reader> {
        const key = revisionKey(file);
        const reader = this.idle.get(key);
        if (reader) {
            this.idle.delete(key);
            clearTimeout(reader.timer);

            return reader;
        }

        await this.slots.acquire(signal);

        const controller = new AbortController();
        const opened: Reader = {
            controller,
            slots: this.slots,
            released: false,
            stream: undefined as never,
            position: 0,
            ended: false,
        };

        try {
            const downloader = await this.downloads.getFileDownloader(file.uid, controller.signal);

            // This throws for revisions uploaded without block sizes, after
            // the slot was taken: end() below is what gives it back.
            opened.stream = downloader.getSeekableStream();

            return opened;
        } catch (error) {
            end(opened);
            throw error;
        }
    }

    give(file: FileRef, reader: Reader) {
        const key = revisionKey(file);

        if (reader.ended || this.idle.has(key)) {
            end(reader);

            return;
        }

        reader.timer = setTimeout(() => this.drop(key), this.idleMs);
        reader.timer.unref?.();
        this.idle.set(key, reader);

        for (const oldest of this.idle.keys()) {
            if (this.idle.size <= this.max) {
                break;
            }

            this.drop(oldest);
        }
    }

    private drop(key: string) {
        const reader = this.idle.get(key);
        if (reader) {
            this.idle.delete(key);
            end(reader);
        }
    }

    dropNode(nodeUid: string) {
        for (const key of [...this.idle.keys()]) {
            if (key.startsWith(`${nodeUid}@`)) {
                this.drop(key);
            }
        }
    }

    dropAll() {
        for (const key of [...this.idle.keys()]) {
            this.drop(key);
        }
    }

    get size() {
        return this.idle.size;
    }
}

// end closes a reader for good, and gives its slot back — once.
export function end(reader: Reader) {
    clearTimeout(reader.timer);
    reader.controller.abort();

    if (!reader.released) {
        reader.released = true;
        reader.slots.release();
    }
}

// Content reads a file's chunks, from the cache where it can and from Proton
// where it must.
export class Content {
    readonly cache: ChunkCache;
    readonly readers: Readers;

    constructor(downloads: Downloads, cache = new ChunkCache(), readers = new Readers(downloads)) {
        this.cache = cache;
        this.readers = readers;
    }

    get slots() {
        return this.readers.slots;
    }

    forget(nodeUid: string) {
        this.cache.drop(nodeUid);
        this.readers.dropNode(nodeUid);
    }

    forgetAll() {
        this.cache.clear();
        this.readers.dropAll();
    }

    // chunk returns chunk index of the file: CHUNK bytes, fewer for the last
    // one, none past the end. reader is only called once a chunk has to come
    // from Proton, so a read served from memory costs Proton nothing.
    async chunk(file: FileRef, index: number, reader: () => Promise<Reader>): Promise<Uint8Array> {
        const key = revisionKey(file);
        const cached = this.cache.get(key, index);
        if (cached) {
            return cached;
        }

        const start = index * CHUNK;
        if (start >= file.size) {
            return new Uint8Array(0);
        }

        {
            const r = await reader();

            if (r.position !== start) {
                await r.stream.seek(start);
                r.position = start;
            }

            // The stream may hand back less than asked; a chunk is only
            // cached whole, so it is filled before it is used.
            const parts: Uint8Array[] = [];
            let length = 0;

            while (length < CHUNK) {
                const { value, done } = await r.stream.read(CHUNK - length);
                if (value?.byteLength) {
                    parts.push(value);
                    length += value.byteLength;
                }

                if (done) {
                    r.ended = true;
                    break;
                }

                if (!value?.byteLength) {
                    break;
                }
            }

            r.position += length;

            const chunk = concat(parts, length);
            this.cache.put(key, index, chunk);

            return chunk;
        }
    }
}

function concat(parts: Uint8Array[], length: number): Uint8Array {
    if (parts.length === 1) {
        return parts[0];
    }

    const out = new Uint8Array(length);
    let at = 0;
    for (const part of parts) {
        out.set(part, at);
        at += part.byteLength;
    }

    return out;
}
