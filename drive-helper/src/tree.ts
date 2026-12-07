// SPDX-License-Identifier: GPL-3.0-only

import type { NodeEntity } from '@protontech/drive-sdk';

import { limit } from './limit.ts';

// At most this many folders are listed from Proton at once. A search in
// GNOME Files opens folder after folder; Proton asks clients to keep their
// parallelism down, and the SDK's own limit is for one client, not for a
// file manager fanning out.
export const LISTING_CONCURRENCY = 4;

// A listing is dropped by the event that changes it. This is the backstop,
// should an event ever be missed: never older than this.
export const LISTING_MAX_AGE_MS = 10 * 60_000;

export type Entry = {
    uid: string;
    name: string;
    type: 'file' | 'folder';
    size: number;
    mtime: string;
    mime?: string;
    // revision is the active revision's uid. Contents are cached under it,
    // so a new revision is never served from the old one's bytes.
    revision?: string;
};

// validName keeps out what cannot be a path segment. Names are end-to-end
// encrypted, so Proton's servers cannot check them: an editor of a shared
// folder could name something "..", and a WebDAV client walking the tree
// would then go round in circles.
export function validName(name: string): boolean {
    return name !== '' && name !== '.' && name !== '..' && !name.includes('/') && !name.includes('\0');
}

// The size and time a file claims come from whoever uploaded it, encrypted
// where Proton cannot check them — in a shared folder, from anyone who can
// edit it. A size of 1.5 or 1e300, or the year 275760, would make carbonate
// refuse the whole listing. What cannot be a size or a time is not used.
function size(...candidates: Array<number | undefined>): number {
    for (const n of candidates) {
        if (n !== undefined && Number.isSafeInteger(n) && n >= 0) {
            return n;
        }
    }

    return 0;
}

const EARLIEST = Date.UTC(1, 0, 1);
const LATEST = Date.UTC(9999, 11, 31);

function time(...candidates: Array<Date | undefined>): string {
    for (const d of candidates) {
        const t = d?.getTime();
        if (t !== undefined && Number.isFinite(t) && t >= EARLIEST && t <= LATEST) {
            return new Date(t).toISOString();
        }
    }

    return new Date(0).toISOString();
}

export function toEntry(node: NodeEntity, name: string): Entry {
    const folder = node.type === 'folder';
    const revision = node.activeRevision;

    return {
        uid: node.uid,
        name,
        type: folder ? 'folder' : 'file',
        // The claimed size is the plaintext one. What the server stores is
        // encrypted and larger, so it is only a fallback.
        size: folder ? 0 : size(revision?.claimedSize, node.totalStorageSize),
        mtime: time(
            folder ? node.folder?.claimedModificationTime : revision?.claimedModificationTime,
            node.modificationTime,
        ),
        mime: folder ? undefined : node.mediaType,
        revision: folder ? undefined : revision?.uid,
    };
}

// What the tree needs from the SDK.
export interface TreeSource {
    getMyFilesRootFolder(): Promise<NodeEntity>;
    iterateFolderChildren(folderUid: string): AsyncIterable<NodeEntity>;
}

// resolved is the listing once it has arrived; until then a change cannot be
// written into it, only make it be fetched again.
type Listing = { at: number; entries: Promise<Map<string, Entry>>; resolved?: Map<string, Entry> };

// Tree resolves paths to nodes. Listings are cached per folder and dropped
// when Drive reports a change beneath it — Proton's guidelines ask clients to
// follow events rather than poll, and a file manager asks for the same folder
// over and over. Keyed by folder, not by path, so a rename of a folder does
// not leave stale paths beneath it.
export class Tree {
    private readonly source: TreeSource;
    private readonly now: () => number;
    private readonly listing = limit(LISTING_CONCURRENCY);

    private root?: Promise<Entry>;
    private listings = new Map<string, Listing>();

    // parents remembers which listing each node was seen in, so that a move
    // — reported with its new parent only — also drops the old one.
    private parents = new Map<string, string>();

    // The tree Drive reports changes for: the volume My files lives in.
    scope?: string;

    constructor(source: TreeSource, now: () => number = Date.now) {
        this.source = source;
        this.now = now;
    }

    rootEntry(): Promise<Entry> {
        this.root ??= this.source.getMyFilesRootFolder().then((node) => {
            this.scope = node.treeEventScopeId;

            return toEntry(node, '');
        });
        this.root.catch(() => (this.root = undefined));

        return this.root;
    }

    list(folderUid: string): Promise<Map<string, Entry>> {
        const cached = this.listings.get(folderUid);
        if (cached && this.now() - cached.at < LISTING_MAX_AGE_MS) {
            return cached.entries;
        }

        // One fetch per folder however many ask at once: the promise is
        // shared from the moment the first asks.
        const entries = this.listing(() => this.fetch(folderUid));
        const listing: Listing = { at: this.now(), entries };
        this.listings.set(folderUid, listing);
        entries.then(
            (map) => (listing.resolved = map),
            () => {},
        );
        entries.catch(() => {
            if (this.listings.get(folderUid)?.entries === entries) {
                this.listings.delete(folderUid);
            }
        });

        return entries;
    }

    private async fetch(folderUid: string): Promise<Map<string, Entry>> {
        const entries = new Map<string, Entry>();

        for await (const node of this.source.iterateFolderChildren(folderUid)) {
            // A name that does not decrypt, or is not a name at all, cannot
            // be given a path. Better left out than shown as something
            // nobody can open.
            if (!node.name.ok || !validName(node.name.value) || node.trashTime) {
                continue;
            }

            entries.set(node.name.value, toEntry(node, node.name.value));
            this.parents.set(node.uid, folderUid);
        }

        return entries;
    }

    async resolve(path: string): Promise<Entry | undefined> {
        let current = await this.rootEntry();

        for (const segment of path.split('/').filter(Boolean)) {
            if (current.type !== 'folder' || !validName(segment)) {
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

    // changed drops what a change to a node makes stale: the listing it was
    // last seen in, the listing it is in now, and — deleted or not — its
    // own, should it be a folder.
    changed(nodeUid: string, parentUid?: string) {
        const previous = this.parents.get(nodeUid);
        if (previous) {
            this.listings.delete(previous);
        }

        if (parentUid) {
            this.listings.delete(parentUid);
        }

        this.listings.delete(nodeUid);
    }

    // added and removed write carbonate's own change into the listing it
    // makes stale, instead of dropping it: copying a hundred files into a
    // folder would otherwise fetch that folder from Proton a hundred times,
    // once for each file looked up after the one before. Drive's event for
    // the change drops the listing in its own time, once per poll, as for
    // any change. A listing still on its way is dropped instead.
    added(folderUid: string, entry: Entry) {
        const listing = this.listings.get(folderUid);
        if (listing?.resolved) {
            listing.resolved.set(entry.name, entry);
            this.parents.set(entry.uid, folderUid);
        } else if (listing) {
            this.listings.delete(folderUid);
        }
    }

    removed(folderUid: string, name: string) {
        const listing = this.listings.get(folderUid);
        if (listing?.resolved) {
            listing.resolved.delete(name);
        } else if (listing) {
            this.listings.delete(folderUid);
        }
    }

    // refreshAll is for Proton asking for a full refresh.
    refreshAll() {
        this.listings.clear();
        this.parents.clear();
        this.root = undefined;
    }
}
