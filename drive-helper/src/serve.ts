// SPDX-License-Identifier: GPL-3.0-only

import { chmodSync, rmSync } from 'node:fs';
import { createServer, type IncomingMessage, type Server, type ServerResponse } from 'node:http';

import { CHUNK, type Content, end, type FileRef, type Reader } from './content.ts';
import { limit } from './limit.ts';
import type { Entry, Tree } from './tree.ts';
import { copy, mkdir, move, trash, upload, WriteError, type Writes } from './write.ts';

// A read from the start goes chunk by chunk — the first byte quickly, the
// start of the file cached for the seek back a player makes — until this much
// has gone out in order. By then it is a copy, and the rest comes through the
// SDK's whole-file download: twenty blocks to a metadata request instead of
// one, and the manifest's signature checked.
export const SWITCH_AFTER = 8 * CHUNK;

// A revision the seekable route cannot read can only be read from its start,
// skipping what comes before the offset. Beyond this, that is refused rather
// than downloading a large file up to the seek on every seek.
export const MAX_SKIP = 64 * CHUNK;

// What a whole-file read needs from the SDK.
export interface WholeDownloads {
    getFileDownloader(
        nodeUid: string,
        signal?: AbortSignal,
    ): Promise<{ downloadToStream(stream: WritableStream<Uint8Array>): { completion(): Promise<void> } }>;
}

export type Deps = {
    tree: Tree;
    content: Content;
    downloads: WholeDownloads;
    writes: Writes;
    // touch is awaited before every request: after an idle pause it brings
    // the listings up to date first.
    touch: () => Promise<void>;
    log: (message: string, error?: unknown) => void;
};

function json(res: ServerResponse, status: number, body: unknown) {
    res.writeHead(status, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify(body));
}

const publicEntry = ({ uid: _uid, revision: _revision, ...rest }: Entry) => rest;

// gone is true once the client went away, or the response was finished.
function gone(res: ServerResponse) {
    return res.destroyed || res.writableEnded;
}

// write waits until the data is handed on, or until the client is gone —
// "drain" never comes on a connection that closed, and waiting for it alone
// would hold a download slot forever.
function write(res: ServerResponse, data: Uint8Array): Promise<void> {
    if (gone(res) || res.write(data)) {
        return Promise.resolve();
    }

    return new Promise((resolve) => {
        const done = () => {
            res.off('drain', done);
            res.off('close', done);
            resolve();
        };

        res.once('drain', done);
        res.once('close', done);
    });
}

function fileRef(entry: Entry): FileRef {
    return { uid: entry.uid, revision: entry.revision ?? 'current', size: entry.size };
}

// begin sends the headers, once.
function begin(res: ServerResponse) {
    if (!res.headersSent) {
        res.writeHead(200, { 'Content-Type': 'application/octet-stream' });
    }
}

// serveWhole streams a file from skip onwards through the SDK's own download.
// The last bytes are held back until the download's completion confirms the
// manifest's signature: if it does not, the connection is cut short instead,
// so the client sees a failed read rather than a file that looks whole.
async function serveWhole(deps: Deps, entry: Entry, skip: number, res: ServerResponse, signal: AbortSignal) {
    await deps.content.slots.acquire(signal);

    const controller = new AbortController();
    const abort = () => controller.abort();
    signal.addEventListener('abort', abort, { once: true });

    let held: Uint8Array | undefined;

    try {
        const downloader = await deps.downloads.getFileDownloader(entry.uid, controller.signal);

        begin(res);

        let position = 0;
        const sink = new WritableStream<Uint8Array>({
            write: async (chunk) => {
                const start = position;
                position += chunk.byteLength;

                if (position <= skip) {
                    return;
                }

                if (start < skip) {
                    chunk = chunk.subarray(skip - start);
                }

                // Whatever reaches the claimed end waits for the signature.
                if (position >= entry.size) {
                    held = held ? concat(held, chunk) : chunk;

                    return;
                }

                if (held) {
                    await write(res, held);
                    held = undefined;
                }

                await write(res, chunk);

                if (gone(res)) {
                    throw new Error('the client went away');
                }
            },
        });

        await downloader.downloadToStream(sink).completion();

        if (held && !gone(res)) {
            await write(res, held);
        }

        if (!gone(res)) {
            res.end();
        }
    } catch (error) {
        if (!signal.aborted) {
            // Verification failed, or the download did: cut the response
            // short so that it reads as the failure it is.
            res.destroy();
            throw error;
        }
    } finally {
        signal.removeEventListener('abort', abort);
        controller.abort();
        deps.content.slots.release();
    }
}

function concat(a: Uint8Array, b: Uint8Array) {
    const out = new Uint8Array(a.byteLength + b.byteLength);
    out.set(a);
    out.set(b, a.byteLength);

    return out;
}

// serveFrom streams a file from offset in aligned chunks, from the cache where
// it can, through a seekable reader where it must. A read from the start
// hands over to serveWhole once it has shown itself to be a copy.
async function serveFrom(deps: Deps, entry: Entry, offset: number, res: ServerResponse, signal: AbortSignal) {
    const file = fileRef(entry);
    let reader: Reader | undefined;
    const take = async () => (reader ??= await deps.content.readers.take(file, signal));

    let failed = false;
    let sent = 0;
    let handOver = false;

    try {
        for (let index = Math.floor(offset / CHUNK); !gone(res); index++) {
            const chunk = await deps.content.chunk(file, index, take);
            const start = index * CHUNK;

            begin(res);

            const from = index === Math.floor(offset / CHUNK) ? offset - start : 0;
            if (from < chunk.byteLength) {
                await write(res, chunk.subarray(from));
                sent += chunk.byteLength - from;
            }

            if (chunk.byteLength < CHUNK) {
                // The real end, before the claimed one: what an old upload
                // without a claimed size reports is its encrypted size.
                if (start + chunk.byteLength < entry.size) {
                    entry.size = start + chunk.byteLength;
                }

                break;
            }

            if (offset === 0 && sent >= SWITCH_AFTER && entry.size - sent > SWITCH_AFTER) {
                handOver = true;
                break;
            }
        }
    } catch (error) {
        failed = true;
        throw error;
    } finally {
        // A reader that failed is in an unknown state; it is not reused.
        if (reader) {
            if (failed) {
                end(reader);
            } else {
                deps.content.readers.give(file, reader);
            }
        }
    }

    if (handOver && !gone(res)) {
        return serveWhole(deps, entry, sent, res, signal);
    }

    if (!gone(res)) {
        res.end();
    }
}

// seekableUnsupported is the SDK's way of saying a revision was uploaded
// without block sizes, so only the whole-file route can read it.
function seekableUnsupported(error: unknown) {
    return error instanceof Error && error.message.includes('claimed block sizes');
}

// At most this many changes go to Proton at once; the rest wait their turn
// here, as listings do. GNOME Files works through a copy one file at a time,
// but several jobs at once, or another WebDAV client, need not.
export const CHANGE_CONCURRENCY = 4;
const changing = limit(CHANGE_CONCURRENCY);

// change handles what changes Drive, each answered with 200 once Drive has
// it, or with the status carbonate maps to WebDAV's.
function change(deps: Deps, url: URL, req: IncomingMessage, res: ServerResponse) {
    return changing(() => changeNow(deps, url, req, res));
}

async function changeNow(deps: Deps, url: URL, req: IncomingMessage, res: ServerResponse) {
    const path = url.searchParams.get('path') ?? '/';

    // A change carbonate gave up on — its client gone, or its time up — is
    // not finished for nobody.
    const gone = new AbortController();
    res.on('close', () => {
        if (!res.writableEnded) {
            gone.abort();
        }
    });

    const writeDeps = { tree: deps.tree, content: deps.content, writes: deps.writes, signal: gone.signal };

    try {
        switch (`${req.method} ${url.pathname}`) {
            case 'PUT /write': {
                const raw = url.searchParams.get('size');
                const size = raw === null || raw === '-1' ? null : Number(raw);
                if (size !== null && (!Number.isSafeInteger(size) || size < 0)) {
                    return json(res, 400, { error: 'bad size' });
                }

                await upload(writeDeps, path, size, req);

                return json(res, 200, {});
            }

            case 'POST /mkdir':
                await mkdir(writeDeps, path);

                return json(res, 200, {});

            case 'POST /move':
                await move(writeDeps, path, url.searchParams.get('to') ?? '');

                return json(res, 200, {});

            case 'POST /copy':
                await copy(writeDeps, path, url.searchParams.get('to') ?? '');

                return json(res, 200, {});

            case 'POST /trash':
                await trash(writeDeps, path);

                return json(res, 200, {});
        }
    } catch (error) {
        if (error instanceof WriteError) {
            return json(res, error.status, { error: error.message });
        }

        throw error;
    }

    json(res, 404, { error: 'unknown request' });
}

async function handle(deps: Deps, req: IncomingMessage, res: ServerResponse) {
    const url = new URL(req.url ?? '/', 'http://helper');
    const path = url.searchParams.get('path') ?? '/';

    await deps.touch();

    if (req.method !== 'GET') {
        return change(deps, url, req, res);
    }

    const entry = await deps.tree.resolve(path);
    if (!entry) {
        return json(res, 404, { error: 'not found' });
    }

    switch (url.pathname) {
        case '/stat':
            return json(res, 200, publicEntry(entry));

        case '/list': {
            if (entry.type !== 'folder') {
                return json(res, 400, { error: 'not a folder' });
            }

            const entries = [...(await deps.tree.list(entry.uid)).values()].map(publicEntry);

            return json(res, 200, { entries });
        }

        case '/read': {
            if (entry.type !== 'file') {
                return json(res, 400, { error: 'not a file' });
            }

            const offset = Number(url.searchParams.get('offset') ?? 0);
            if (!Number.isSafeInteger(offset) || offset < 0) {
                return json(res, 400, { error: 'bad offset' });
            }

            // Aborted when the client goes, so that a request still waiting
            // for a download slot stops waiting.
            const client = new AbortController();
            res.on('close', () => client.abort());

            try {
                return await serveFrom(deps, entry, offset, res, client.signal);
            } catch (error) {
                if (seekableUnsupported(error) && !res.headersSent) {
                    if (offset > MAX_SKIP) {
                        return json(res, 416, { error: 'this file was uploaded by an older app, and can only be read from near its start' });
                    }

                    return serveWhole(deps, entry, offset, res, client.signal);
                }

                if (client.signal.aborted) {
                    return;
                }

                throw error;
            }
        }
    }

    json(res, 404, { error: 'unknown request' });
}

export function serve(deps: Deps, socket: string, onReady: () => void): Server {
    // No time limit on a request: an upload is read at Proton's pace, and a
    // large one takes longer than Node's default five minutes. The socket is
    // carbonate's alone, and carbonate ends a request whose client went.
    const server = createServer({ requestTimeout: 0 }, (req, res) => {
        handle(deps, req, res).catch((error) => {
            const url = new URL(req.url ?? '/', 'http://helper');
            deps.log(`${url.pathname}`, error);

            if (res.headersSent) {
                res.destroy();
            } else {
                json(res, 502, { error: error instanceof Error ? error.message : String(error) });
            }
        });
    });

    rmSync(socket, { force: true });
    server.listen(socket, () => {
        chmodSync(socket, 0o600);
        onReady();
    });

    return server;
}
