// carbonate's Drive helper. See ../README.md for the protocol.
//
// SPDX-License-Identifier: GPL-3.0-only

import { randomUUID } from 'node:crypto';
import { rmSync } from 'node:fs';
import { createInterface } from 'node:readline';

import { CryptoProxy } from '@protontech/crypto';
import { Api as CryptoApi } from '@protontech/crypto/proxy/endpoint/api.ts';
import { computeKeyPassword, generateKeySalt, getRandomSrpVerifier, getSrp } from '@protontech/crypto/srp';
import {
    MemoryCache,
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
import { Changes } from './changes.ts';
import { Content } from './content.ts';
import { ProtonFlags, type Toggle } from './flags.ts';
import { serve } from './serve.ts';
import { Tree } from './tree.ts';

const API_HOST = 'drive-api.proton.me';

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

        // A session Proton has ended is no use to anyone: stay, and every
        // poll and every request is one more refusal for Proton to send.
        // carbonate shows the row, and a new Connect starts a new helper.
        emit({ event: 'signedOut' });
        process.stdout.write('', () => process.exit(3));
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

// state holds what main needs to reach after connect.
const state: { apiClient?: ApiClient; entitiesCache?: MemoryCache<string> } = {};

function connect(session: Session) {
    CryptoApi.init({});
    CryptoProxy.setEndpoint(new CryptoApi(), (endpoint) => endpoint.clearKeyStore());

    const credentials = new Credentials(session);
    const apiClient = (state.apiClient = new ApiClient({
        baseUrl: API_HOST,
        appVersion: session.appVersion,
        credentials,
        logger: quietLogger('account'),
    }));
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

    // Proton's flag service, the one its own apps ask.
    const flags = new ProtonFlags(async () => {
        const response = await apiClient.authenticatedRequest(`https://${API_HOST}/feature/v2/frontend`, {
            throwHttpErrors: false,
        });
        if (!response.ok) {
            throw new Error(`status ${response.status}`);
        }

        const body = (await response.json()) as { toggles?: Toggle[] };

        return Array.isArray(body.toggles) ? body.toggles : [];
    }, log);

    return new ProtonDriveClient({
        config: { baseUrl: API_HOST, clientUid: randomUUID() },
        featureFlagProvider: flags,
        httpClient: { fetchJson: request, fetchBlob: request },
        entitiesCache: (state.entitiesCache = new MemoryCache()),
        cryptoCache: new MemoryCache(),
        account: addresses,
        openPGPCryptoModule: new OpenPGPCryptoWithCryptoProxy(CryptoProxy),
        srpModule: srp,
        telemetry: { getLogger: quietLogger, recordMetric() {} },
    });
}

// How often to check whether following changes can pause.
const IDLE_CHECK_MS = 60_000;

async function main() {
    const socket = process.env.CARBONATE_DRIVE_SOCKET;
    if (!socket) {
        throw new Error('CARBONATE_DRIVE_SOCKET is not set');
    }

    const lines = createInterface({ input: process.stdin });

    // carbonate holds stdin open for as long as it wants the helper — while
    // it starts, too. Asked to go, it goes, after letting a token refresh in
    // flight finish: its new token has to reach carbonate.
    lines.on('close', () => {
        rmSync(socket, { force: true });

        const refreshing = state.apiClient?.refreshing();
        const quit = () => process.exit(0);
        if (refreshing) {
            refreshing.finally(quit);
            setTimeout(quit, 3_000).unref();
        } else {
            quit();
        }
    });

    const first = await new Promise<string>((resolve) => lines.once('line', resolve));

    const session = JSON.parse(first) as Session;
    const sdk = connect(session);
    const tree = new Tree(sdk);
    const content = new Content(sdk);

    // Reaching the root proves the session and the keys before carbonate is
    // told anything is ready.
    await tree.rootEntry();

    if (!tree.scope) {
        throw new Error('the Drive root has no event scope');
    }

    // A change to a node drops the listings it was and is in, and anything
    // kept of its contents. Proton asking for a full refresh, or the tree
    // going away, drops everything.
    const changes = new Changes(
        sdk,
        tree.scope,
        {
            node(nodeUid, parentUid) {
                content.forget(nodeUid);
                tree.changed(nodeUid, parentUid);
            },
            everything() {
                content.forgetAll();
                tree.refreshAll();

                // The SDK's own cache answers listings with what it knew;
                // after a full refresh, or a gap, it may know wrong.
                void state.entitiesCache?.clear();
            },
        },
        log,
    );

    await changes.start();
    setInterval(() => changes.idle(), IDLE_CHECK_MS).unref();

    serve({ tree, content, downloads: sdk, writes: sdk, touch: () => changes.touch(), log }, socket, () => emit({ event: 'ready' }));
}

main().catch((error) => {
    emit({ event: 'fatal', message: error instanceof Error ? error.message : String(error) });
    process.stdout.write('', () => process.exit(1));
});
