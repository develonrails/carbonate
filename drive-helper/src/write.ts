// SPDX-License-Identifier: GPL-3.0-only

import type { IncomingMessage } from 'node:http';
import { Readable } from 'node:stream';

import type { Content } from './content.ts';
import { type Entry, type Tree, validName } from './tree.ts';

// What writing needs from the SDK.
export interface Writes {
    getFileUploader(
        parentFolderUid: string,
        name: string,
        metadata: UploadMetadata,
        signal?: AbortSignal,
    ): Promise<Uploader>;
    getFileRevisionUploader(nodeUid: string, metadata: UploadMetadata, signal?: AbortSignal): Promise<Uploader>;
    createFolder(parentNodeUid: string, name: string, modificationTime?: Date): Promise<{ uid: string }>;
    renameNode(nodeUid: string, newName: string): Promise<unknown>;
    moveNodes(nodeUids: string[], newParentNodeUid: string, signal?: AbortSignal): AsyncIterable<NodeResult>;
    trashNodes(nodeUids: string[], signal?: AbortSignal): AsyncIterable<NodeResult>;
    copyNodes(nodes: Array<{ uid: string; name: string }>, newParentNodeUid: string, signal?: AbortSignal): AsyncIterable<NodeResult>;
}

export type UploadMetadata = { mediaType: string; expectedSize: number | null; modificationTime?: Date };

export type Uploader = {
    uploadFromStream(
        stream: ReadableStream,
        thumbnails: never[],
    ): Promise<{ completion(): Promise<{ nodeUid: string; nodeRevisionUid: string }> }>;
};

export type NodeResult = { uid: string; ok: true; newUid?: string } | { uid: string; ok: false; error: Error };

// WriteError carries the status the helper answers with; carbonate turns it
// into what WebDAV expects: 404 a missing parent, 409 a name already taken,
// 403 anything that may not be done at all.
export class WriteError extends Error {
    readonly status: number;

    constructor(status: number, message: string) {
        super(message);
        this.status = status;
    }
}

// Names in Drive are encrypted, so Proton cannot check them; the SDK refuses
// what is longer than this.
const MAX_NAME = 255;

function split(path: string): { parent: string; name: string } {
    const segments = path.split('/').filter(Boolean);
    const name = segments.pop() ?? '';

    if (!validName(name) || name.length > MAX_NAME) {
        throw new WriteError(403, 'not a name Drive can hold');
    }

    return { parent: '/' + segments.join('/'), name };
}

// sameName tells the SDK's "a node with this name already exists" apart from
// other refusals. By name rather than by class: this file also runs under
// Node directly in tests, without the SDK loaded.
function sameName(error: unknown) {
    return error instanceof Error && error.name === 'NodeWithSameNameExistsValidationError';
}

// mediaType is what Drive is told a new file is, for its icons and previews
// in Proton's own apps. By extension, as GNOME Files sends no type with an
// upload; whatever is not listed is just bytes.
const TYPES: Record<string, string> = {
    txt: 'text/plain',
    md: 'text/markdown',
    csv: 'text/csv',
    html: 'text/html',
    json: 'application/json',
    xml: 'application/xml',
    pdf: 'application/pdf',
    zip: 'application/zip',
    jpg: 'image/jpeg',
    jpeg: 'image/jpeg',
    png: 'image/png',
    gif: 'image/gif',
    webp: 'image/webp',
    svg: 'image/svg+xml',
    heic: 'image/heic',
    mp3: 'audio/mpeg',
    ogg: 'audio/ogg',
    flac: 'audio/flac',
    mp4: 'video/mp4',
    mov: 'video/quicktime',
    webm: 'video/webm',
    odt: 'application/vnd.oasis.opendocument.text',
    ods: 'application/vnd.oasis.opendocument.spreadsheet',
    odp: 'application/vnd.oasis.opendocument.presentation',
    docx: 'application/vnd.openxmlformats-officedocument.wordprocessingml.document',
    xlsx: 'application/vnd.openxmlformats-officedocument.spreadsheetml.sheet',
    pptx: 'application/vnd.openxmlformats-officedocument.presentationml.presentation',
};

export function mediaType(name: string): string {
    const dot = name.lastIndexOf('.');

    return (dot > 0 && TYPES[name.slice(dot + 1).toLowerCase()]) || 'application/octet-stream';
}

export type WriteDeps = { tree: Tree; content: Content; writes: Writes; signal?: AbortSignal };

async function folder(deps: WriteDeps, path: string): Promise<Entry> {
    const entry = await deps.tree.resolve(path);
    if (!entry) {
        throw new WriteError(404, 'no such folder');
    }

    if (entry.type !== 'folder') {
        throw new WriteError(409, 'not a folder');
    }

    return entry;
}

// upload stores what the request body carries at path: a new file, or a new
// revision of the file already there — never a replacement that loses the
// old one, which stays in the file's history.
//
// size is the length the client announced, or null when there was none. With
// a size, the SDK refuses an upload that comes up short, so a client that
// hangs up halfway leaves nothing behind; the abort below is the same promise
// for uploads without one. Either way nothing appears in Drive until the
// last block is in and the revision is committed.
export async function upload(deps: WriteDeps, path: string, size: number | null, body: IncomingMessage) {
    // Listened for first: a client that cancels while the folder is being
    // looked up should cost Proton nothing at all. "close" comes for a body
    // read to its end as well; only one that never arrived whole is a
    // client gone away.
    const controller = new AbortController();
    const abort = () => {
        if (!body.complete) {
            controller.abort();
        }
    };
    body.on('close', abort);
    if (body.destroyed) {
        abort();
    }

    const { parent, name } = split(path);
    const into = await folder(deps, parent);
    const existing = (await deps.tree.list(into.uid)).get(name);

    if (existing?.type === 'folder') {
        throw new WriteError(409, 'a folder of that name is in the way');
    }

    controller.signal.throwIfAborted();

    const metadata: UploadMetadata = { mediaType: mediaType(name), expectedSize: size, modificationTime: new Date() };

    try {
        const uploader = existing
            ? await deps.writes.getFileRevisionUploader(existing.uid, metadata, controller.signal)
            : await deps.writes.getFileUploader(into.uid, name, metadata, controller.signal);

        // A body that stops short makes this stream fail, which fails the
        // upload before its revision is committed.
        const stream = Readable.toWeb(body) as ReadableStream;
        const result = await (await uploader.uploadFromStream(stream, [])).completion();

        if (size === null) {
            // How much arrived is not known here; the listing is fetched
            // again rather than guessed at.
            deps.tree.changed(result.nodeUid, into.uid);
        } else {
            deps.tree.added(into.uid, {
                uid: result.nodeUid,
                name,
                type: 'file',
                size,
                mtime: metadata.modificationTime!.toISOString(),
                mime: metadata.mediaType,
                revision: result.nodeRevisionUid,
            });
        }

        return result;
    } catch (error) {
        // Whether Drive has it is not known for certain: ask again.
        deps.tree.changed(existing?.uid ?? '', into.uid);

        if (sameName(error)) {
            throw new WriteError(409, 'a file of that name appeared meanwhile');
        }

        throw error;
    } finally {
        if (existing) {
            deps.content.forget(existing.uid);
        }
    }
}

export async function mkdir(deps: WriteDeps, path: string) {
    const { parent, name } = split(path);
    const into = await folder(deps, parent);

    try {
        const made = await deps.writes.createFolder(into.uid, name, new Date());

        deps.tree.added(into.uid, { uid: made.uid, name, type: 'folder', size: 0, mtime: new Date().toISOString() });
    } catch (error) {
        deps.tree.changed('', into.uid);

        if (sameName(error)) {
            throw new WriteError(409, 'something of that name is already there');
        }

        throw error;
    }
}

async function one(results: AsyncIterable<NodeResult>): Promise<NodeResult | undefined> {
    let last: NodeResult | undefined;

    for await (const result of results) {
        if (!result.ok) {
            throw sameName(result.error) ? new WriteError(409, 'something of that name is already there') : result.error;
        }

        last = result;
    }

    return last;
}

// move renames, moves, or both. Drive has no move-and-rename in one step:
// it moves, then renames — or, when the old name is taken in the new folder,
// renames first and moves after. carbonate checks before it gets here that
// one of the two orders can work.
export async function move(deps: WriteDeps, from: string, to: string) {
    const node = await deps.tree.resolve(from);
    if (!node || from.split('/').filter(Boolean).length === 0) {
        throw new WriteError(404, 'nothing to move there');
    }

    const source = split(from);
    const target = split(to);
    const into = await folder(deps, target.parent);
    const out = await folder(deps, source.parent);

    if (node.type === 'folder' && (to + '/').startsWith(from.replace(/\/*$/, '/'))) {
        throw new WriteError(403, 'a folder cannot go inside itself');
    }

    const rename = async () => {
        if (source.name !== target.name) {
            try {
                await deps.writes.renameNode(node.uid, target.name);
            } catch (error) {
                throw sameName(error) ? new WriteError(409, 'something of that name is already there') : error;
            }
        }
    };

    try {
        if (into.uid === out.uid) {
            await rename();
        } else if (source.name !== target.name && (await deps.tree.list(into.uid)).has(source.name)) {
            await rename();
            await one(deps.writes.moveNodes([node.uid], into.uid, deps.signal));
        } else {
            await one(deps.writes.moveNodes([node.uid], into.uid, deps.signal));
            await rename();
        }
    } catch (error) {
        // Half done, perhaps: both listings are asked for again. A folder's
        // own listing is keyed by its uid, which a move does not change.
        deps.tree.changed('', into.uid);
        deps.tree.changed('', out.uid);

        throw error;
    }

    deps.tree.removed(out.uid, source.name);
    deps.tree.added(into.uid, { ...node, name: target.name });
}

// trash moves to Drive's trash, from where it can be restored in Proton's
// apps for as long as Proton keeps it. Nothing here deletes permanently.
export async function trash(deps: WriteDeps, path: string) {
    const node = await deps.tree.resolve(path);
    if (!node) {
        throw new WriteError(404, 'nothing there');
    }

    if (path.split('/').filter(Boolean).length === 0) {
        throw new WriteError(403, 'the top of Drive cannot be trashed');
    }

    const { parent, name } = split(path);
    const out = await folder(deps, parent);

    try {
        await one(deps.writes.trashNodes([node.uid], deps.signal));
        deps.tree.removed(out.uid, name);
    } catch (error) {
        deps.tree.changed('', out.uid);

        throw error;
    } finally {
        deps.content.forget(node.uid);
    }
}

// copy has Proton copy a file or folder, under the name given, without a byte
// of it passing through here: WebDAV's own COPY would download every file and
// upload it again.
export async function copy(deps: WriteDeps, from: string, to: string) {
    const node = await deps.tree.resolve(from);
    if (!node || from.split('/').filter(Boolean).length === 0) {
        throw new WriteError(404, 'nothing to copy there');
    }

    const target = split(to);
    const into = await folder(deps, target.parent);

    if (node.type === 'folder' && (to + '/').startsWith(from.replace(/\/*$/, '/'))) {
        throw new WriteError(403, 'a folder cannot go inside itself');
    }

    try {
        const result = await one(deps.writes.copyNodes([{ uid: node.uid, name: target.name }], into.uid, deps.signal));
        const newUid = result && 'newUid' in result ? (result.newUid as string) : undefined;

        if (newUid) {
            // The copy's revision has a uid of its own, not known here; its
            // contents are cached under the node until one is.
            deps.tree.added(into.uid, { ...node, uid: newUid, name: target.name, revision: undefined });
        } else {
            deps.tree.changed('', into.uid);
        }
    } catch (error) {
        deps.tree.changed('', into.uid);

        throw error;
    }
}
