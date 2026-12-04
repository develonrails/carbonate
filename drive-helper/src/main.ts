// carbonate's Drive helper. See ../README.md for the protocol.
//
// SPDX-License-Identifier: GPL-3.0-only

import { randomUUID } from 'node:crypto';
import { chmodSync, rmSync } from 'node:fs';
import { createServer, type IncomingMessage, type ServerResponse } from 'node:http';
import { createInterface } from 'node:readline';

import { CryptoProxy } from '@protontech/crypto';
import { Api as CryptoApi } from '@protontech/crypto/proxy/endpoint/api.ts';
import { computeKeyPassword, generateKeySalt, getRandomSrpVerifier, getSrp } from '@protontech/crypto/srp';
import {
    DriveEventType,
    MemoryCache,
    type NodeEntity,
    type SeekableReadableStream,
    OpenPGPCryptoWithCryptoProxy,
    ProtonDriveClient,
    type ProtonDriveHTTPClientBlobRequest,
    type ProtonDriveHTTPClientJsonRequest,
} from '@protontech/drive-sdk';

import { AccountApi } from './account/accountApi';
import { Addresses } from './account/addresses';
import { ApiClient } from './account/apiClient';
import type { SessionCredentials, SessionInfo } from './account/sessionCredentials';
import { Srp } from './account/srp';

const API_HOST = 'drive-api.proton.me';

// Files are read, cached and served in chunks of this size, always aligned
// to it, so that a chunk read once can be found again by its index. Drive
// stores files in 4 MiB blocks; a quarter of one keeps the first bytes quick.
const CHUNK = 1 << 20;

// Decrypted chunks kept in memory, across files, for reads that come back:
// a viewer seeking, a player buffering ahead and then back, GNOME Files
// reading the start of a file twice. Least recently used goes first.
const CACHE_BUDGET = 64 << 20;

// An open reader is kept this long after a request, for the next one —
// usually the continuation of the same file — to carry on from where it
// stopped, without fetching the revision and the block again.
const READER_IDLE_MS = 30_000;

// At most this many folders are listed from Proton at once. A search in
// GNOME Files opens folder after folder; Proton asks clients to keep their
// parallelism down, and the SDK's own limit is for one client, not for a
// file manager fanning out.
const LISTING_CONCURRENCY = 4;

// A listing is dropped by the event that changes it. This is the backstop,
// should an event ever be missed: never older than this.
const LISTING_MAX_AGE_MS = 10 * 60_000;

// limit runs at most n of the functions given to it at once.
function limit(n: number) {
    let running = 0;
    const waiting: Array<() => void> = [];

    return async <T>(fn: () => Promise<T>): Promise<T> => {
        if (running >= n) {
            await new Promise<void>((resolve) => waiting.push(resolve));
        }

        running++;
        try {
            return await fn();
        } finally {
            running--;
            waiting.shift()?.();
        }
    };
}

type Session = { uid: string; refreshToken: string; keyPassword: string; appVersion: string };

function emit(event: Record<string, unknown>) {
    process.stdout.write(JSON.stringify(event) + '\n');
}

function log(message: string, error?: unknown) {
    const detail = error instanceof Error ? `: ${error.message}` : error ? `: ${String(error)}` : '';
    process.stderr.write(`drive-helper: ${message}${detail}\n`);
}

// The session lives here, in memory. Every rotation is reported to carbonate,
// which stores it: Proton discards the old refresh token, so a copy that was
// not stored is a session lost.
class Credentials implements SessionCredentials {
    uid: string | undefined;
    accessToken: string | undefined;
    refreshToken: string | undefined;
    private listeners: Array<() => void> = [];

    constructor(private readonly session: Session) {
        this.uid = session.uid;
        this.refreshToken = session.refreshToken;
    }

    on(_: 'sessionInfoChanged', callback: () => void) {
        this.listeners.push(callback);
    }
    isLoggedIn() {
        return !!this.uid;
    }
    isTelemetryEnabled() {
        return false;
    }
    getUserKeyPassword() {
        return this.session.keyPassword;
    }
    async load() {}
    async setUserKeyPassword(password: string) {
        this.session.keyPassword = password;
    }
    async setSessionInfo(info: SessionInfo) {
        this.uid = info.uid;
        this.accessToken = info.accessToken;
        if (info.refreshToken) {
            this.refreshToken = info.refreshToken;
        }
        emit({ event: 'session', uid: this.uid, refreshToken: this.refreshToken });
        this.listeners.forEach((callback) => callback());
    }
    async setTelemetryEnabled() {}
    async signOut() {
        this.uid = this.accessToken = this.refreshToken = undefined;
        emit({ event: 'signedOut' });
    }
}

// The SDK narrates every request at INFO. Only what went wrong reaches
// carbonate's log.
const quietLogger = (name: string) => ({
    debug() {},
    info() {},
    warn(message: string) {
        log(`${name}: ${message}`);
    },
    error(message: string, error?: unknown) {
        log(`${name}: ${message}`, error);
    },
});

function connect(session: Session) {
    CryptoApi.init({});
    CryptoProxy.setEndpoint(new CryptoApi(), (endpoint) => endpoint.clearKeyStore());

    const credentials = new Credentials(session);
    const apiClient = new ApiClient({
        baseUrl: API_HOST,
        appVersion: session.appVersion,
        credentials,
        logger: quietLogger('account'),
    });
    const accountApi = new AccountApi(apiClient);
    const addresses = new Addresses(accountApi, credentials, CryptoProxy, quietLogger('addresses'));
    const srp = new Srp(accountApi, { computeKeyPassword, generateKeySalt, getRandomSrpVerifier, getSrp });

    const request = (o: ProtonDriveHTTPClientJsonRequest | ProtonDriveHTTPClientBlobRequest) =>
        apiClient.authenticatedRequest(o.url, {
            method: o.method,
            ...('json' in o && o.json !== undefined ? { json: o.json } : o.body !== undefined ? { body: o.body } : {}),
            headers: o.headers,
            timeout: o.timeoutMs,
            signal: o.signal,
            throwHttpErrors: false,
        });

    return new ProtonDriveClient({
        config: { baseUrl: API_HOST, clientUid: randomUUID() },
        httpClient: { fetchJson: request, fetchBlob: request },
        entitiesCache: new MemoryCache(),
        cryptoCache: new MemoryCache(),
        account: addresses,
        openPGPCryptoModule: new OpenPGPCryptoWithCryptoProxy(CryptoProxy),
        srpModule: srp,
        telemetry: { getLogger: quietLogger, recordMetric() {} },
    });
}

type Entry = {
    uid: string;
    name: string;
    type: 'file' | 'folder';
    size: number;
    mtime: string;
    mime?: string;
};

function toEntry(node: NodeEntity, name: string): Entry {
    const folder = node.type === 'folder';
    const revision = node.activeRevision;

    return {
        uid: node.uid,
        name,
        type: folder ? 'folder' : 'file',
        // The claimed size is the plaintext one. What the server stores is
        // encrypted and larger, so it is only a fallback.
        size: folder ? 0 : (revision?.claimedSize ?? node.totalStorageSize ?? 0),
        mtime: (
            (folder ? node.folder?.claimedModificationTime : revision?.claimedModificationTime) ?? node.modificationTime
        ).toISOString(),
        mime: folder ? undefined : node.mediaType,
    };
}

// Tree resolves paths to nodes. Listings are cached per folder and dropped
// when Drive reports a change beneath it — Proton's guidelines ask clients to
// follow events rather than poll, and a file manager asks for the same folder
// over and over. Keyed by folder, not by path, so a rename of a folder does
// not leave stale paths beneath it.
class Tree {
    private root?: Promise<Entry>;

    // The tree Drive reports changes for: the volume My files lives in.
    scope?: string;
    private listings = new Map<string, { at: number; entries: Promise<Map<string, Entry>> }>();
    private listing = limit(LISTING_CONCURRENCY);

    constructor(private readonly sdk: ProtonDriveClient) {}

    rootEntry(): Promise<Entry> {
        this.root ??= this.sdk.getMyFilesRootFolder().then((node) => {
            this.scope = node.treeEventScopeId;

            return toEntry(node, '');
        });
        this.root.catch(() => (this.root = undefined));

        return this.root;
    }

    list(folderUid: string): Promise<Map<string, Entry>> {
        const cached = this.listings.get(folderUid);
        if (cached && Date.now() - cached.at < LISTING_MAX_AGE_MS) {
            return cached.entries;
        }

        // One fetch per folder however many ask at once: the promise is
        // shared from the moment the first asks.
        const entries = this.listing(() => this.fetch(folderUid));
        this.listings.set(folderUid, { at: Date.now(), entries });
        entries.catch(() => this.listings.delete(folderUid));

        return entries;
    }

    private async fetch(folderUid: string): Promise<Map<string, Entry>> {
        const entries = new Map<string, Entry>();

        for await (const node of this.sdk.iterateFolderChildren(folderUid)) {
            // A name that does not decrypt cannot be given a path. Better
            // left out than shown as something nobody can open.
            if (!node.name.ok || node.trashTime) {
                continue;
            }

            entries.set(node.name.value, toEntry(node, node.name.value));
        }

        return entries;
    }

    async resolve(path: string): Promise<Entry | undefined> {
        let current = await this.rootEntry();

        for (const segment of path.split('/').filter(Boolean)) {
            if (current.type !== 'folder') {
                return undefined;
            }

            const next = (await this.list(current.uid)).get(segment);
            if (!next) {
                return undefined;
            }

            current = next;
        }

        return current;
    }

    invalidate(folderUid?: string) {
        if (folderUid) {
            this.listings.delete(folderUid);
        } else {
            this.listings.clear();
        }
    }
}

function json(res: ServerResponse, status: number, body: unknown) {
    res.writeHead(status, { 'Content-Type': 'application/json' });
    res.end(JSON.stringify(body));
}

const publicEntry = ({ uid: _uid, ...rest }: Entry) => rest;

class ChunkCache {
    private chunks = new Map<string, Uint8Array>();
    private size = 0;

    private key(uid: string, index: number) {
        return `${uid}:${index}`;
    }

    get(uid: string, index: number): Uint8Array | undefined {
        const key = this.key(uid, index);
        const chunk = this.chunks.get(key);
        if (chunk) {
            // Map iteration order is insertion order: re-inserting marks it
            // as recently used.
            this.chunks.delete(key);
            this.chunks.set(key, chunk);
        }

        return chunk;
    }

    put(uid: string, index: number, chunk: Uint8Array) {
        const key = this.key(uid, index);
        if (this.chunks.has(key) || chunk.byteLength > CACHE_BUDGET) {
            return;
        }

        this.chunks.set(key, chunk);
        this.size += chunk.byteLength;

        for (const [oldest, old] of this.chunks) {
            if (this.size <= CACHE_BUDGET) {
                break;
            }

            this.chunks.delete(oldest);
            this.size -= old.byteLength;
        }
    }

    clear() {
        this.chunks.clear();
        this.size = 0;
    }

    drop(uid: string) {
        for (const [key, chunk] of this.chunks) {
            if (key.startsWith(`${uid}:`)) {
                this.chunks.delete(key);
                this.size -= chunk.byteLength;
            }
        }
    }
}

type Reader = { stream: SeekableReadableStream; position: number; timer?: ReturnType<typeof setTimeout> };

// Readers keeps one idle reader per file. A second request for a file whose
// reader is busy gets one of its own, which is not kept.
class Readers {
    private idle = new Map<string, Reader>();

    constructor(private readonly sdk: ProtonDriveClient) {}

    async take(uid: string): Promise<Reader> {
        const reader = this.idle.get(uid);
        if (reader) {
            this.idle.delete(uid);
            clearTimeout(reader.timer);

            return reader;
        }

        return { stream: (await this.sdk.getFileDownloader(uid)).getSeekableStream(), position: 0 };
    }

    give(uid: string, reader: Reader) {
        if (this.idle.has(uid)) {
            reader.stream.cancel().catch(() => {});

            return;
        }

        reader.timer = setTimeout(() => this.drop(uid), READER_IDLE_MS);
        this.idle.set(uid, reader);
    }

    dropAll() {
        for (const uid of [...this.idle.keys()]) {
            this.drop(uid);
        }
    }

    drop(uid: string) {
        const reader = this.idle.get(uid);
        if (reader) {
            this.idle.delete(uid);
            clearTimeout(reader.timer);
            reader.stream.cancel().catch(() => {});
        }
    }
}

// Content reads a file's chunks, from the cache where it can and from Proton
// where it must.
class Content {
    readonly cache = new ChunkCache();
    readonly readers: Readers;

    constructor(sdk: ProtonDriveClient) {
        this.readers = new Readers(sdk);
    }

    forget(uid: string) {
        this.cache.drop(uid);
        this.readers.drop(uid);
    }

    forgetAll() {
        this.cache.clear();
        this.readers.dropAll();
    }

    // chunk returns chunk index of the file: CHUNK bytes, fewer for the
    // last one, none past the end.
    async chunk(uid: string, index: number, reader: () => Promise<Reader>): Promise<Uint8Array> {
        const cached = this.cache.get(uid, index);
        if (cached) {
            return cached;
        }

        const r = await reader();
        const start = index * CHUNK;

        if (r.position !== start) {
            await r.stream.seek(start);
            r.position = start;
        }

        // The stream may hand back less than asked; a chunk is only cached
        // whole, so it is filled before it is used.
        const parts: Uint8Array[] = [];
        let length = 0;

        while (length < CHUNK) {
            const { value, done } = await r.stream.read(CHUNK - length);
            if (value?.byteLength) {
                parts.push(value);
                length += value.byteLength;
            }

            if (done || !value?.byteLength) {
                break;
            }
        }

        r.position += length;

        const chunk = parts.length === 1 ? parts[0] : Buffer.concat(parts);
        this.cache.put(uid, index, chunk);

        return chunk;
    }
}

async function serveRead(content: Content, entry: Entry, offset: number, req: IncomingMessage, res: ServerResponse) {
    let closed = false;
    req.on('close', () => (closed = true));

    // The reader is only taken once a chunk is missing from the cache, so a
    // read served from memory costs Proton nothing.
    let reader: Reader | undefined;
    const take = async () => (reader ??= await content.readers.take(entry.uid));

    res.writeHead(200, { 'Content-Type': 'application/octet-stream' });

    let failed = false;

    try {
        for (let index = Math.floor(offset / CHUNK); !closed; index++) {
            const chunk = await content.chunk(entry.uid, index, take);
            const from = index === Math.floor(offset / CHUNK) ? offset - index * CHUNK : 0;

            if (from < chunk.byteLength && !res.write(chunk.subarray(from))) {
                await new Promise((resolve) => res.once('drain', resolve));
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
                reader.stream.cancel().catch(() => {});
            } else {
                content.readers.give(entry.uid, reader);
            }
        }
    }

    res.end();
}

function serve(tree: Tree, content: Content, socket: string) {
    const server = createServer(async (req, res) => {
        const url = new URL(req.url ?? '/', 'http://helper');
        const path = url.searchParams.get('path') ?? '/';

        try {
            const entry = await tree.resolve(path);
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

                    const entries = [...(await tree.list(entry.uid)).values()].map(publicEntry);

                    return json(res, 200, { entries });
                }

                case '/read':
                    if (entry.type !== 'file') {
                        return json(res, 400, { error: 'not a file' });
                    }

                    return await serveRead(content, entry, Number(url.searchParams.get('offset') ?? 0), req, res);
            }

            json(res, 404, { error: 'unknown request' });
        } catch (error) {
            log(`${url.pathname} ${path}`, error);

            if (res.headersSent) {
                res.destroy();
            } else {
                json(res, 502, { error: error instanceof Error ? error.message : String(error) });
            }
        }
    });

    rmSync(socket, { force: true });
    server.listen(socket, () => {
        chmodSync(socket, 0o600);
        emit({ event: 'ready' });
    });
}

// followChanges keeps the listings and the cached contents true to Drive, by
// the route Proton asks clients to take: its event scheduler polls the tree
// (every 30 s for one's own volume), and iterateEvents hands over what changed
// since the last event seen — keeping the SDK's own cache in step too.
//
// A change to a node drops its parent's listing and anything kept of its
// contents: a new revision must not be served from the old one's chunks.
// Proton asking for a full refresh, or the tree going away, drops everything.
async function followChanges(sdk: ProtonDriveClient, tree: Tree, content: Content) {
    const scope = tree.scope;
    if (!scope) {
        throw new Error('the Drive root has no event scope');
    }

    let lastEventId: string | undefined;

    const scheduler = await sdk.getEventScheduler(async (polled) => {
        if (polled !== scope) {
            return;
        }

        try {
            for await (const event of sdk.iterateEvents(scope, lastEventId)) {
                switch (event.type) {
                    case DriveEventType.NodeCreated:
                    case DriveEventType.NodeUpdated:
                    case DriveEventType.NodeDeleted:
                        content.forget(event.nodeUid);
                        tree.invalidate(event.parentNodeUid);
                        break;
                    case DriveEventType.FastForward:
                        break;
                    default:
                        content.forgetAll();
                        tree.invalidate();
                }

                if ('eventId' in event && event.eventId && event.eventId !== 'none') {
                    lastEventId = event.eventId;
                }
            }
        } catch (error) {
            // The next poll tries again from the same event.
            log('events', error);
        }
    });

    scheduler.addScope(scope);
}

async function main() {
    const socket = process.env.CARBONATE_DRIVE_SOCKET;
    if (!socket) {
        throw new Error('CARBONATE_DRIVE_SOCKET is not set');
    }

    const lines = createInterface({ input: process.stdin });
    const first = await new Promise<string>((resolve, reject) => {
        lines.once('line', resolve);
        lines.once('close', () => reject(new Error('stdin closed before the session arrived')));
    });

    const session = JSON.parse(first) as Session;
    const sdk = connect(session);
    const tree = new Tree(sdk);
    const content = new Content(sdk);

    // Reaching the root proves the session and the keys before carbonate is
    // told anything is ready.
    await tree.rootEntry();

    await followChanges(sdk, tree, content);

    serve(tree, content, socket);

    // carbonate holds stdin open for as long as it wants the helper.
    lines.on('close', () => {
        rmSync(socket, { force: true });
        process.exit(0);
    });
}

main().catch((error) => {
    emit({ event: 'fatal', message: error instanceof Error ? error.message : String(error) });
    process.exit(1);
});
