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

export type NodeResult = { uid: string; ok: true } | { uid: string; ok: false; error: Error };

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

export type WriteDeps = { tree: Tree; content: Content; writes: Writes };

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
    const { parent, name } = split(path);
    const into = await folder(deps, parent);
    const existing = (await deps.tree.list(into.uid)).get(name);

    if (existing?.type === 'folder') {
        throw new WriteError(409, 'a folder of that name is in the way');
    }

    // "close" comes for a body read to its end as well; only one that never
    // arrived whole is a client gone away.
    const controller = new AbortController();
    body.on('close', () => {
        if (!body.complete) {
            controller.abort();
        }
    });

    const metadata: UploadMetadata = { mediaType: mediaType(name), expectedSize: size, modificationTime: new Date() };

    try {
        const uploader = existing
            ? await deps.writes.getFileRevisionUploader(existing.uid, metadata, controller.signal)
            : await deps.writes.getFileUploader(into.uid, name, metadata, controller.signal);

        const stream = Readable.toWeb(body) as ReadableStream;
        const result = await (await uploader.uploadFromStream(stream, [])).completion();

        if (!body.complete) {
            // The body ended before the client finished sending it, and the
            // SDK had no size to hold it to.
            throw new WriteError(400, 'the upload was cut short');
        }

        return result;
    } catch (error) {
        if (sameName(error)) {
            throw new WriteError(409, 'a file of that name appeared meanwhile');
        }

        throw error;
    } finally {
        // The listing it is in, and anything kept of its old contents.
        deps.tree.changed(existing?.uid ?? '', into.uid);
        if (existing) {
            deps.content.forget(existing.uid);
        }
    }
}

export async function mkdir(deps: WriteDeps, path: string) {
    const { parent, name } = split(path);
    const into = await folder(deps, parent);

    try {
        await deps.writes.createFolder(into.uid, name, new Date());
    } catch (error) {
        if (sameName(error)) {
            throw new WriteError(409, 'something of that name is already there');
        }

        throw error;
    } finally {
        deps.tree.changed('', into.uid);
    }
}

async function one(results: AsyncIterable<NodeResult>) {
    for await (const result of results) {
        if (!result.ok) {
            throw sameName(result.error) ? new WriteError(409, 'something of that name is already there') : result.error;
        }
    }
}

// move renames, moves, or both. Moving first and renaming after means a
// rename into a folder that already has the old name fails as a conflict,
// rather than leaving the node half moved under a name it was not given.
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

    try {
        if (into.uid !== out.uid) {
            if ((await deps.tree.list(into.uid)).has(source.name) && source.name !== target.name) {
                // Moving under the old name would collide; Drive has no
                // move-and-rename in one step.
                throw new WriteError(409, 'something of the old name is in the way there');
            }

            await one(deps.writes.moveNodes([node.uid], into.uid));
        }

        if (source.name !== target.name) {
            try {
                await deps.writes.renameNode(node.uid, target.name);
            } catch (error) {
                throw sameName(error) ? new WriteError(409, 'something of that name is already there') : error;
            }
        }
    } finally {
        deps.tree.changed(node.uid, into.uid);
        deps.tree.changed(node.uid, out.uid);
    }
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

    const { parent } = split(path);
    const out = await folder(deps, parent);

    try {
        await one(deps.writes.trashNodes([node.uid]));
    } finally {
        deps.tree.changed(node.uid, out.uid);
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
        await one(deps.writes.copyNodes([{ uid: node.uid, name: target.name }], into.uid));
    } finally {
        deps.tree.changed('', into.uid);
    }
}
