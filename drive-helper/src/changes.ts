// SPDX-License-Identifier: GPL-3.0-only

import type { DriveEvent } from '@protontech/drive-sdk';

// After this long without a request, changes stop being followed. The SDK's
// scheduler would otherwise ask Proton every 30 seconds, all day, whether
// anything changed in a Drive nobody is looking at — as much as an open Drive
// tab. The next request catches up first, then following resumes.
export const IDLE_PAUSE_MS = 5 * 60_000;

// A poll this soon after a catch-up has nothing to add.
const POLL_AFTER_CATCH_UP_MS = 5_000;

// A request after an idle pause waits this long at most for the catch-up.
// Offline, the SDK retries for much longer; the files are better served a
// little stale than not at all.
export const CATCH_UP_WAIT_MS = 5_000;

// What following changes needs from the SDK.
export interface EventSource {
    getEventScheduler(callback: (scope: string) => Promise<void>): Promise<{
        addScope(scope: string): void;
        removeScope(scope: string): void;
    }>;
    iterateEvents(scope: string, lastEventId?: string): AsyncIterable<DriveEvent>;
}

// What to do with each change.
export interface ChangeHandler {
    node(nodeUid: string, parentUid: string | undefined): void;
    everything(): void;
}

// Changes keeps the listings and the cached contents true to Drive, by the
// route Proton asks clients to take: its event scheduler polls the tree, and
// iterateEvents hands over what changed since the last event seen — keeping
// the SDK's own cache in step too.
export class Changes {
    private readonly source: EventSource;
    private readonly scope: string;
    private readonly handler: ChangeHandler;
    private readonly now: () => number;
    private readonly log: (message: string, error?: unknown) => void;

    private scheduler?: { addScope(scope: string): void; removeScope(scope: string): void };
    private lastEventId?: string;
    private catchingUp?: Promise<void>;
    private resuming?: Promise<void>;
    private caughtUpAt = 0;
    private lastUse: number;

    // missed is set when a catch-up failed before the first event was ever
    // seen. The next one only fast-forwards, past whatever happened in the
    // gap — so everything is dropped instead.
    private missed = false;

    paused = false;

    constructor(
        source: EventSource,
        scope: string,
        handler: ChangeHandler,
        log: (message: string, error?: unknown) => void,
        now: () => number = Date.now,
    ) {
        this.source = source;
        this.scope = scope;
        this.handler = handler;
        this.log = log;
        this.now = now;
        this.lastUse = now();
    }

    async start() {
        this.scheduler = await this.source.getEventScheduler(async (polled) => {
            if (polled === this.scope && this.now() - this.caughtUpAt > POLL_AFTER_CATCH_UP_MS) {
                await this.catchUp();
            }
        });
        this.scheduler.addScope(this.scope);
    }

    // catchUp applies whatever changed since the last event seen. Only one
    // runs at a time; who asks while one runs waits for it.
    catchUp(): Promise<void> {
        this.catchingUp ??= this.iterate().finally(() => {
            this.catchingUp = undefined;
            this.caughtUpAt = this.now();
        });

        return this.catchingUp;
    }

    private async iterate() {
        try {
            for await (const event of this.source.iterateEvents(this.scope, this.lastEventId)) {
                this.apply(event);

                if ('eventId' in event && event.eventId && event.eventId !== 'none') {
                    this.lastEventId = event.eventId;
                }
            }
        } catch (error) {
            // The next poll tries again from the same event.
            if (this.lastEventId === undefined) {
                this.missed = true;
            }

            this.log('events', error);
        }
    }

    private apply(event: DriveEvent) {
        if ('nodeUid' in event) {
            this.handler.node(event.nodeUid, event.parentNodeUid);

            return;
        }

        // The first poll only fast-forwards to the latest event; there is
        // nothing to drop. Anything else without a node is Proton asking for
        // a full refresh, or the tree going away.
        // Compared as a string: the enum is the SDK's, and this file is also
        // run by Node directly in tests, which cannot strip an enum import.
        if (String(event.type) !== 'fast_forward' || this.missed) {
            this.missed = false;
            this.handler.everything();
        }
    }

    // touch is called for every request. After an idle pause it catches up
    // before the request is answered, then resumes following.
    //
    // Every request that arrives while that runs waits for it too, not only
    // the first — and none waits longer than CATCH_UP_WAIT_MS.
    async touch() {
        this.lastUse = this.now();

        if (this.paused) {
            this.paused = false;
            this.resuming = this.catchUp().finally(() => {
                this.resuming = undefined;
                this.scheduler?.addScope(this.scope);
            });
        }

        if (this.resuming) {
            let timer: ReturnType<typeof setTimeout> | undefined;
            const timeout = new Promise<void>((resolve) => {
                timer = setTimeout(resolve, CATCH_UP_WAIT_MS);
                timer.unref?.();
            });

            await Promise.race([this.resuming, timeout]);
            clearTimeout(timer);
        }
    }

    // idle pauses following once nothing has asked for a while. Called on a
    // timer.
    idle() {
        if (!this.paused && this.scheduler && this.now() - this.lastUse > IDLE_PAUSE_MS) {
            this.scheduler.removeScope(this.scope);
            this.paused = true;
        }
    }
}
