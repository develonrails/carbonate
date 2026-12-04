// SPDX-License-Identifier: GPL-3.0-only

import { chmodSync, rmSync } from 'node:fs';
import { createServer, type IncomingMessage, type Server, type ServerResponse } from 'node:http';

import { CHUNK, type Content, end, type FileRef, type Reader } from './content.ts';
import type { Entry, Tree } from './tree.ts';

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
// would hold the reader, and its download slot, forever.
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

// serveWhole streams a file from its start through the SDK's own download,
// which fetches its blocks twenty to a request and checks the signature of
// the whole manifest. skip drops bytes from the start, for the rare revision
// the seekable route cannot read. Leaving early aborts the download, which is
// what gives its slot back.
async function serveWhole(deps: Deps, entry: Entry, skip: number, res: ServerResponse) {
    const controller = new AbortController();
    res.on('close', () => controller.abort());

    try {
        const downloader = await deps.downloads.getFileDownloader(entry.uid, controller.signal);

        res.writeHead(200, { 'Content-Type': 'application/octet-stream' });

        let skipped = 0;
        const sink = new WritableStream<Uint8Array>({
            write: async (chunk) => {
                if (skipped < skip) {
                    const drop = Math.min(skip - skipped, chunk.byteLength);
                    skipped += drop;
                    chunk = chunk.subarray(drop);
                }

                if (chunk.byteLength) {
                    await write(res, chunk);
                }

                if (gone(res)) {
                    throw new Error('the client went away');
                }
            },
        });

        await downloader.downloadToStream(sink).completion();
    } catch (error) {
        if (!controller.signal.aborted) {
            throw error;
        }
    } finally {
        controller.abort();
    }

    if (!gone(res)) {
        res.end();
    }
}

// serveFrom streams a file from offset in aligned chunks, from the cache where
// it can, through a seekable reader where it must.
async function serveFrom(deps: Deps, entry: Entry, offset: number, res: ServerResponse) {
    const file = fileRef(entry);
    let reader: Reader | undefined;
    const take = async () => (reader ??= await deps.content.readers.take(file));

    let failed = false;
    let first = true;

    try {
        for (let index = Math.floor(offset / CHUNK); !gone(res); index++) {
            const chunk = await deps.content.chunk(file, index, take);

            if (first) {
                res.writeHead(200, { 'Content-Type': 'application/octet-stream' });
                first = false;
            }

            const from = index === Math.floor(offset / CHUNK) ? offset - index * CHUNK : 0;
            if (from < chunk.byteLength) {
                await write(res, chunk.subarray(from));
            }

            if (chunk.byteLength < CHUNK) {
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

    if (!gone(res)) {
        res.end();
    }
}

// seekableUnsupported is the SDK's way of saying a revision was uploaded
// without block sizes, so only the whole-file route can read it.
function seekableUnsupported(error: unknown) {
    return error instanceof Error && error.message.includes('claimed block sizes');
}

async function handle(deps: Deps, req: IncomingMessage, res: ServerResponse) {
    const url = new URL(req.url ?? '/', 'http://helper');
    const path = url.searchParams.get('path') ?? '/';

    await deps.touch();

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

            // From the start, the whole file is wanted — a copy, a viewer
            // opening it. Anywhere else is a seek.
            if (offset === 0) {
                return serveWhole(deps, entry, 0, res);
            }

            try {
                return await serveFrom(deps, entry, offset, res);
            } catch (error) {
                if (seekableUnsupported(error) && !res.headersSent) {
                    return serveWhole(deps, entry, offset, res);
                }

                throw error;
            }
        }
    }

    json(res, 404, { error: 'unknown request' });
}

export function serve(deps: Deps, socket: string, onReady: () => void): Server {
    const server = createServer((req, res) => {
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
