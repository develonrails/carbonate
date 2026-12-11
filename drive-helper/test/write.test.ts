// SPDX-License-Identifier: GPL-3.0-only
//
// Writing, against a fake Drive that keeps nodes in memory and holds uploads
// to the size they announced, as the SDK does.

import assert from 'node:assert/strict';
import { mkdtempSync } from 'node:fs';
import { request } from 'node:http';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { test } from 'node:test';

import { Content } from '../src/content.ts';
import { serve } from '../src/serve.ts';
import { Tree } from '../src/tree.ts';
import { mediaType, type NodeResult, type UploadMetadata } from '../src/write.ts';

type Node = {
    uid: string;
    name: string;
    parent?: string;
    type: 'file' | 'folder';
    revisions: Uint8Array[];
    mediaType?: string;
    trashed?: boolean;
};

class SameName extends Error {
    name = 'NodeWithSameNameExistsValidationError';
}

function fakeDrive() {
    let next = 0;
    const nodes = new Map<string, Node>();
    const root: Node = { uid: 'root', name: '', type: 'folder', revisions: [] };
    nodes.set('root', root);

    const children = (parent: string) => [...nodes.values()].filter((n) => n.parent === parent && !n.trashed);
    const taken = (parent: string, name: string) => children(parent).some((n) => n.name === name);
    const entity = (n: Node) => ({
        uid: n.uid,
        type: n.type,
        name: { ok: true, value: n.name },
        mediaType: n.mediaType,
        treeEventScopeId: 'vol',
        activeRevision:
            n.type === 'file'
                ? { uid: `${n.uid}@${n.revisions.length}`, claimedSize: n.revisions.at(-1)?.byteLength }
                : undefined,
    });

    // An uploader reads the whole stream, and commits only if it got what
    // was announced — the SDK's integrity check — and was not aborted.
    const uploader = (commit: (data: Uint8Array) => string, meta: UploadMetadata, signal?: AbortSignal) => ({
        async uploadFromStream(stream: ReadableStream) {
            return {
                async completion() {
                    const parts: Uint8Array[] = [];
                    const reader = stream.getReader();
                    for (;;) {
                        signal?.throwIfAborted();
                        const { value, done } = await reader.read();
                        if (done) {
                            break;
                        }
                        parts.push(value);
                    }
                    signal?.throwIfAborted();

                    const data = Buffer.concat(parts);
                    if (meta.expectedSize !== null && data.byteLength !== meta.expectedSize) {
                        throw new Error('integrity: size mismatch');
                    }

                    const nodeUid = commit(new Uint8Array(data));

                    return { nodeUid, nodeRevisionUid: `${nodeUid}@r` };
                },
            };
        },
    });

    const drive = {
        nodes,
        children,
        listings: 0,
        byName(parent: string, name: string) {
            return children(parent).find((n) => n.name === name);
        },
        async getMyFilesRootFolder() {
            return entity(root) as never;
        },
        async *iterateFolderChildren(uid: string) {
            drive.listings++;
            for (const n of children(uid)) {
                yield entity(n) as never;
            }
        },
        async getFileUploader(parent: string, name: string, meta: UploadMetadata, signal?: AbortSignal) {
            return uploader(
                (data) => {
                    if (taken(parent, name)) {
                        throw new SameName('exists');
                    }
                    const uid = `n${next++}`;
                    nodes.set(uid, { uid, name, parent, type: 'file', revisions: [data], mediaType: meta.mediaType });

                    return uid;
                },
                meta,
                signal,
            );
        },
        async getFileRevisionUploader(uid: string, meta: UploadMetadata, signal?: AbortSignal) {
            return uploader(
                (data) => {
                    nodes.get(uid)!.revisions.push(data);

                    return uid;
                },
                meta,
                signal,
            );
        },
        async createFolder(parent: string, name: string) {
            if (taken(parent, name)) {
                throw new SameName('exists');
            }
            const uid = `n${next++}`;
            nodes.set(uid, { uid, name, parent, type: 'folder', revisions: [] });

            return { uid };
        },
        async renameNode(uid: string, name: string) {
            const n = nodes.get(uid)!;
            if (taken(n.parent!, name)) {
                throw new SameName('exists');
            }
            n.name = name;
        },
        async *moveNodes(uids: string[], parent: string): AsyncGenerator<NodeResult> {
            for (const uid of uids) {
                const n = nodes.get(uid)!;
                if (taken(parent, n.name)) {
                    yield { uid, ok: false, error: new SameName('exists') };
                    continue;
                }
                n.parent = parent;
                yield { uid, ok: true };
            }
        },
        async *copyNodes(list: Array<{ uid: string; name: string }>, parent: string): AsyncGenerator<NodeResult> {
            for (const { uid, name } of list) {
                if (taken(parent, name)) {
                    yield { uid, ok: false, error: new SameName('exists') };
                    continue;
                }
                const n = nodes.get(uid)!;
                const copy = `n${next++}`;
                nodes.set(copy, { ...n, uid: copy, name, parent, revisions: [...n.revisions] });
                yield { uid, ok: true, newUid: copy };
            }
        },
        async *trashNodes(uids: string[]): AsyncGenerator<NodeResult> {
            for (const uid of uids) {
                nodes.get(uid)!.trashed = true;
                yield { uid, ok: true };
            }
        },
    };

    return drive;
}

function start() {
    const drive = fakeDrive();
    const tree = new Tree(drive);
    const content = new Content({ getFileDownloader: async () => assert.fail('nothing is read here') });
    const socket = join(mkdtempSync(join(tmpdir(), 'write-test-')), 's');
    const server = serve(
        { tree, content, downloads: drive as never, writes: drive, touch: async () => {}, log: () => {} },
        socket,
        () => {},
    );

    return { drive, socket, server };
}

function call(
    socket: string,
    method: string,
    path: string,
    body?: Uint8Array,
    opts: { cutAfter?: number; chunked?: boolean } = {},
): Promise<{ status: number; body: string }> {
    return new Promise((resolve, reject) => {
        const headers: Record<string, string | number> = {};
        if (body && !opts.chunked) {
            headers['Content-Length'] = body.byteLength;
        }

        const req = request({ socketPath: socket, method, path, headers, agent: false }, (res) => {
            let text = '';
            res.on('data', (part) => (text += part));
            res.on('end', () => resolve({ status: res.statusCode ?? 0, body: text }));
        });
        req.on('error', reject);

        if (body && opts.cutAfter !== undefined) {
            // A client that goes away halfway through sending.
            req.write(body.subarray(0, opts.cutAfter));
            setTimeout(() => {
                req.destroy();
                resolve({ status: 0, body: '' });
            }, 50);

            return;
        }

        req.end(body);
    });
}

const q = (p: string, extra = '') => `?path=${encodeURIComponent(p)}${extra}`;

test('an upload becomes a file, typed by its name', async () => {
    const { drive, socket, server } = start();

    const res = await call(socket, 'PUT', `/write${q('/notes.txt', '&size=5')}`, Buffer.from('hello'));
    assert.equal(res.status, 200, res.body);

    const node = drive.byName('root', 'notes.txt');
    assert.equal(Buffer.from(node!.revisions[0]).toString(), 'hello');
    assert.equal(node!.mediaType, 'text/plain');

    server.close();
});

test('an upload over a file is a new revision of it, not a replacement', async () => {
    const { drive, socket, server } = start();

    await call(socket, 'PUT', `/write${q('/a.bin', '&size=3')}`, Buffer.from('one'));
    const uid = drive.byName('root', 'a.bin')!.uid;

    const res = await call(socket, 'PUT', `/write${q('/a.bin', '&size=3')}`, Buffer.from('two'));
    assert.equal(res.status, 200, res.body);

    const node = drive.byName('root', 'a.bin')!;
    assert.equal(node.uid, uid, 'the same file');
    assert.equal(node.revisions.length, 2, 'the old contents kept as a revision');
    assert.equal(drive.children('root').length, 1);

    server.close();
});

test('an upload that comes up short of its size leaves nothing behind', async () => {
    const { drive, socket, server } = start();

    await call(socket, 'PUT', `/write${q('/half.bin', '&size=1000')}`, new Uint8Array(1000), { cutAfter: 400 });
    await new Promise((r) => setTimeout(r, 50));

    assert.equal(drive.byName('root', 'half.bin'), undefined);

    server.close();
});

test('an upload without a size that is cut off leaves nothing behind either', async () => {
    const { drive, socket, server } = start();

    await call(socket, 'PUT', `/write${q('/half.bin', '&size=-1')}`, new Uint8Array(1000), {
        cutAfter: 400,
        chunked: true,
    });
    await new Promise((r) => setTimeout(r, 50));

    assert.equal(drive.byName('root', 'half.bin'), undefined);

    server.close();
});

test('an empty file can be made', async () => {
    const { drive, socket, server } = start();

    const res = await call(socket, 'PUT', `/write${q('/empty', '&size=0')}`, new Uint8Array(0));
    assert.equal(res.status, 200, res.body);
    assert.equal(drive.byName('root', 'empty')!.revisions[0].byteLength, 0);

    server.close();
});

test('folders: made once, refused twice, and nothing lands under a missing one', async () => {
    const { socket, server } = start();

    assert.equal((await call(socket, 'POST', `/mkdir${q('/Docs')}`)).status, 200);
    assert.equal((await call(socket, 'POST', `/mkdir${q('/Docs')}`)).status, 409);
    assert.equal((await call(socket, 'POST', `/mkdir${q('/Nope/Sub')}`)).status, 404);
    assert.equal((await call(socket, 'PUT', `/write${q('/Nope/f', '&size=1')}`, Buffer.from('x'))).status, 404);
    assert.equal((await call(socket, 'PUT', `/write${q('/Docs', '&size=1')}`, Buffer.from('x'))).status, 409);

    server.close();
});

test('a listing shows a write at once, without waiting for Drive events', async () => {
    const { socket, server } = start();

    // Listed — and so cached — before the folder exists.
    await call(socket, 'GET', `/list${q('/')}`);
    await call(socket, 'POST', `/mkdir${q('/Docs')}`);

    const listing = JSON.parse((await call(socket, 'GET', `/list${q('/')}`)).body);
    assert.deepEqual(
        listing.entries.map((e: { name: string }) => e.name),
        ['Docs'],
    );

    server.close();
});

test('renames, moves, and both at once', async () => {
    const { drive, socket, server } = start();

    await call(socket, 'POST', `/mkdir${q('/A')}`);
    await call(socket, 'POST', `/mkdir${q('/B')}`);
    await call(socket, 'PUT', `/write${q('/A/f.txt', '&size=1')}`, Buffer.from('x'));
    const uid = drive.byName(drive.byName('root', 'A')!.uid, 'f.txt')!.uid;

    assert.equal((await call(socket, 'POST', `/move${q('/A/f.txt', '&to=/A/g.txt')}`)).status, 200);
    assert.equal(drive.nodes.get(uid)!.name, 'g.txt');

    assert.equal((await call(socket, 'POST', `/move${q('/A/g.txt', '&to=/B/g.txt')}`)).status, 200);
    assert.equal(drive.nodes.get(uid)!.parent, drive.byName('root', 'B')!.uid);

    assert.equal((await call(socket, 'POST', `/move${q('/B/g.txt', '&to=/A/h.txt')}`)).status, 200);
    assert.equal(drive.nodes.get(uid)!.parent, drive.byName('root', 'A')!.uid);
    assert.equal(drive.nodes.get(uid)!.name, 'h.txt');

    server.close();
});

test('a move into a folder that has the old name renames first', async () => {
    const { drive, socket, server } = start();

    await call(socket, 'POST', `/mkdir${q('/A')}`);
    await call(socket, 'POST', `/mkdir${q('/B')}`);
    await call(socket, 'PUT', `/write${q('/A/x', '&size=1')}`, Buffer.from('1'));
    await call(socket, 'PUT', `/write${q('/B/x', '&size=1')}`, Buffer.from('2'));

    assert.equal((await call(socket, 'POST', `/move${q('/A/x', '&to=/B/y')}`)).status, 200);
    assert.ok(drive.byName(drive.byName('root', 'B')!.uid, 'y'), 'moved as y');
    assert.ok(drive.byName(drive.byName('root', 'B')!.uid, 'x'), 'the x already there untouched');

    server.close();
});

test('a move is refused into itself, onto a taken name, and from nowhere', async () => {
    const { socket, server } = start();

    await call(socket, 'POST', `/mkdir${q('/A')}`);
    await call(socket, 'POST', `/mkdir${q('/A/Inner')}`);
    await call(socket, 'POST', `/mkdir${q('/B')}`);

    assert.equal((await call(socket, 'POST', `/move${q('/A', '&to=/A/Inner/A')}`)).status, 403);
    assert.equal((await call(socket, 'POST', `/move${q('/A', '&to=/B')}`)).status, 409);
    assert.equal((await call(socket, 'POST', `/move${q('/Gone', '&to=/B/Gone')}`)).status, 404);
    assert.equal((await call(socket, 'POST', `/move${q('/', '&to=/B/root')}`)).status, 404);

    server.close();
});

test('trashing moves to the trash, never the top of Drive', async () => {
    const { drive, socket, server } = start();

    await call(socket, 'PUT', `/write${q('/old.txt', '&size=1')}`, Buffer.from('x'));
    const uid = drive.byName('root', 'old.txt')!.uid;

    assert.equal((await call(socket, 'POST', `/trash${q('/old.txt')}`)).status, 200);
    assert.equal(drive.nodes.get(uid)!.trashed, true, 'in the trash, not gone');
    assert.equal((await call(socket, 'GET', `/stat${q('/old.txt')}`)).status, 404);

    assert.equal((await call(socket, 'POST', `/trash${q('/')}`)).status, 403);
    assert.equal((await call(socket, 'POST', `/trash${q('/missing')}`)).status, 404);

    server.close();
});

test('names Drive cannot hold are refused', async () => {
    const { socket, server } = start();

    for (const name of ['..', '.', 'x'.repeat(256)]) {
        const res = await call(socket, 'POST', `/mkdir${q('/' + name)}`);
        assert.ok(res.status === 403 || res.status === 404, `${name.slice(0, 10)}: ${res.status}`);
    }

    server.close();
});

test('media types come from the extension, and default to bytes', () => {
    assert.equal(mediaType('Photo.JPG'), 'image/jpeg');
    assert.equal(mediaType('report.pdf'), 'application/pdf');
    assert.equal(mediaType('.bashrc'), 'application/octet-stream');
    assert.equal(mediaType('archive.tar.zst'), 'application/octet-stream');
});

test('a copy is made by Proton, under the new name, and not over a taken one', async () => {
    const { drive, socket, server } = start();

    await call(socket, 'POST', `/mkdir${q('/B')}`);
    await call(socket, 'PUT', `/write${q('/a.txt', '&size=3')}`, Buffer.from('abc'));

    assert.equal((await call(socket, 'POST', `/copy${q('/a.txt', '&to=/B/copy.txt')}`)).status, 200);
    const copied = drive.byName(drive.byName('root', 'B')!.uid, 'copy.txt');
    assert.equal(Buffer.from(copied!.revisions[0]).toString(), 'abc');
    assert.ok(drive.byName('root', 'a.txt'), 'the original stays');

    assert.equal((await call(socket, 'POST', `/copy${q('/a.txt', '&to=/B/copy.txt')}`)).status, 409);
    assert.equal((await call(socket, 'POST', `/copy${q('/B', '&to=/B/B')}`)).status, 403);

    server.close();
});

// The way GNOME Files copies a folder in: one file after another, each looked
// up before and after. Each write goes into the cached listing; the folder is
// not fetched from Proton again for every file.
test('a hundred uploads into one folder list it from Proton once, not a hundred times', async () => {
    const { drive, socket, server } = start();

    await call(socket, 'POST', `/mkdir${q('/Many')}`);
    const before = drive.listings;

    for (let i = 0; i < 100; i++) {
        await call(socket, 'GET', `/stat${q(`/Many/f${i}.txt`)}`);
        await call(socket, 'PUT', `/write${q(`/Many/f${i}.txt`, '&size=1')}`, Buffer.from('x'));
        const stat = await call(socket, 'GET', `/stat${q(`/Many/f${i}.txt`)}`);
        assert.equal(stat.status, 200, `f${i} is seen at once`);
    }

    assert.ok(drive.listings - before <= 2, `the folder was listed ${drive.listings - before} times`);

    const listing = JSON.parse((await call(socket, 'GET', `/list${q('/Many')}`)).body);
    assert.equal(listing.entries.length, 100);

    server.close();
});

test('moves, copies and trashes show at once in both listings', async () => {
    const { socket, server } = start();

    await call(socket, 'POST', `/mkdir${q('/A')}`);
    await call(socket, 'POST', `/mkdir${q('/B')}`);
    await call(socket, 'PUT', `/write${q('/A/f', '&size=1')}`, Buffer.from('x'));
    const names = async (p: string) =>
        JSON.parse((await call(socket, 'GET', `/list${q(p)}`)).body).entries.map((e: { name: string }) => e.name).sort();

    await call(socket, 'POST', `/move${q('/A/f', '&to=/B/g')}`);
    assert.deepEqual(await names('/A'), []);
    assert.deepEqual(await names('/B'), ['g']);

    await call(socket, 'POST', `/copy${q('/B/g', '&to=/A/h')}`);
    assert.deepEqual(await names('/A'), ['h']);

    await call(socket, 'POST', `/trash${q('/B/g')}`);
    assert.deepEqual(await names('/B'), []);

    server.close();
});

test("Proton's flags: asked once an hour, off when unanswered, never assumed on", async () => {
    const { ProtonFlags, FLAGS_MAX_AGE_MS } = await import('../src/flags.ts');
    let now = 0;
    let asked = 0;
    let answer: () => Promise<Array<{ name: string; enabled: boolean }>> = async () => [
        { name: 'DriveSmallFileUpload', enabled: true },
        { name: 'Other', enabled: false },
    ];
    const flags = new ProtonFlags(
        () => {
            asked++;

            return answer();
        },
        () => {},
        () => now,
    );

    assert.equal(await flags.isEnabled('DriveSmallFileUpload'), true);
    assert.equal(await flags.isEnabled('Other'), false);
    assert.equal(await flags.isEnabled('Unknown'), false);
    assert.equal(asked, 1, 'one question for many uploads');

    now += FLAGS_MAX_AGE_MS + 1;
    answer = async () => {
        throw new Error('offline');
    };
    assert.equal(await flags.isEnabled('DriveSmallFileUpload'), false, 'no answer is off');
    assert.equal(await flags.isEnabled('DriveSmallFileUpload'), false);
    assert.equal(asked, 2, 'a failure is not asked again at once');
});

test("Proton's flags: an answer not shaped as expected is off, not an error", async () => {
    const { ProtonFlags } = await import('../src/flags.ts');
    const flags = new ProtonFlags(async () => [null, { name: 'DriveSmallFileUpload', enabled: 'yes' }, 7] as never, () => {});

    assert.equal(await flags.isEnabled('DriveSmallFileUpload'), false);
});
