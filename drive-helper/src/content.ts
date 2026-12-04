// SPDX-License-Identifier: GPL-3.0-only

import type { SeekableReadableStream } from '@protontech/drive-sdk';

import { limit } from './limit.ts';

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
export const READER_IDLE_MS = 30_000;

// At most this many readers are kept waiting. Each holds up to a block of
// buffered data, so the pool is small and the oldest goes first.
export const IDLE_READERS = 4;

// At most this many chunks are fetched from Proton at once. The SDK itself
// downloads at most five files at a time and makes the rest wait; staying
// under that leaves a slot for a whole-file download.
export const READ_CONCURRENCY = 4;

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

    constructor(downloads: Downloads, idleMs = READER_IDLE_MS, max = IDLE_READERS) {
        this.downloads = downloads;
        this.idleMs = idleMs;
        this.max = max;
    }

    async take(file: FileRef): Promise<Reader> {
        const key = revisionKey(file);
        const reader = this.idle.get(key);
        if (reader) {
            this.idle.delete(key);
            clearTimeout(reader.timer);

            return reader;
        }

        const controller = new AbortController();

        try {
            const downloader = await this.downloads.getFileDownloader(file.uid, controller.signal);

            // This throws for revisions uploaded without block sizes, after
            // the slot was taken: the abort below is what gives it back.
            return { controller, stream: downloader.getSeekableStream(), position: 0, ended: false };
        } catch (error) {
            controller.abort();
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

export function end(reader: Reader) {
    clearTimeout(reader.timer);
    reader.controller.abort();
}

// Content reads a file's chunks, from the cache where it can and from Proton
// where it must.
export class Content {
    readonly cache: ChunkCache;
    readonly readers: Readers;
    private readonly fetching = limit(READ_CONCURRENCY);

    constructor(downloads: Downloads, cache = new ChunkCache(), readers = new Readers(downloads)) {
        this.cache = cache;
        this.readers = readers;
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

        return this.fetching(async () => {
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
        });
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
