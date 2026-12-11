// SPDX-License-Identifier: GPL-3.0-only

// Proton rolls Drive features out with flags, and the SDK asks for them
// through a provider the app supplies — without one, everything is off. The
// one it asks about today is DriveSmallFileUpload: a small file in a single
// request instead of about five (draft, verification data, block URL, block,
// commit).
//
// The answer comes from Proton's own flag service, as in Proton's apps, never
// from here: a flag switched on that Proton has not switched on for the
// account would send uploads to an endpoint it may refuse.

// How long an answer stands. The SDK asks before every upload; Proton is
// asked at most this often. A failed answer stands as long, as "off".
export const FLAGS_MAX_AGE_MS = 60 * 60_000;

export type Toggle = { name: string; enabled: boolean };

export class ProtonFlags {
    private readonly fetch: () => Promise<Toggle[]>;
    private readonly now: () => number;
    private readonly log: (message: string, error?: unknown) => void;

    private answer?: { at: number; enabled: Promise<Set<string>> };
    private told = new Map<string, boolean>();

    constructor(
        fetch: () => Promise<Toggle[]>,
        log: (message: string, error?: unknown) => void,
        now: () => number = Date.now,
    ) {
        this.fetch = fetch;
        this.log = log;
        this.now = now;
    }

    async isEnabled(flag: string): Promise<boolean> {
        if (!this.answer || this.now() - this.answer.at > FLAGS_MAX_AGE_MS) {
            // Whatever the answer holds is checked, and anything that goes
            // wrong — no answer, or one not shaped as expected — is "off".
            const enabled = this.fetch()
                .then(
                    (toggles) =>
                        new Set(
                            (Array.isArray(toggles) ? toggles : [])
                                .filter((t) => t && typeof t.name === 'string' && t.enabled === true)
                                .map((t) => t.name),
                        ),
                )
                .catch((error) => {
                    this.log('Proton feature flags', error);

                    return new Set<string>();
                });
            this.answer = { at: this.now(), enabled };
        }

        const on = (await this.answer.enabled).has(flag);

        // Said once, and again when it changes, so the log shows which way
        // uploads go.
        if (this.told.get(flag) !== on) {
            this.told.set(flag, on);
            this.log(`${flag} is ${on ? 'on' : 'off'} for this account`);
        }

        return on;
    }
}
