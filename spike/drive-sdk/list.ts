// Throwaway spike, not for merging. Lists the Drive root of the account in
// the session file given, and downloads the first file it finds, through
// Proton's own Drive SDK under plain Node — the question being whether that
// works with a session carbonate got from the browser.
//
//   node dist/list.mjs session.json
//
// The session file is the one drive-session-spike writes. It is rewritten as
// Proton rotates the refresh token.

import { readFileSync, writeFileSync } from 'node:fs';
import { randomUUID } from 'node:crypto';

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

const file = process.argv[2];
if (!file) {
    console.error('usage: node dist/list.mjs <session.json>');
    process.exit(2);
}

type Stored = { email: string; uid: string; refreshToken: string; keyPassword: string; appVersion: string };
const stored: Stored = JSON.parse(readFileSync(file, 'utf8'));

const save = () => writeFileSync(file, JSON.stringify(stored), { mode: 0o600 });

// The session lives in memory; the rotated refresh token goes straight back
// to the file, or the next run would hold a dead one.
class Credentials implements SessionCredentials {
    uid: string | undefined = stored.uid;
    accessToken: string | undefined = undefined;
    refreshToken: string | undefined = stored.refreshToken;
    private listeners: Array<() => void> = [];

    on(_: 'sessionInfoChanged', cb: () => void) {
        this.listeners.push(cb);
    }
    isLoggedIn() {
        return !!this.uid;
    }
    isTelemetryEnabled() {
        return false;
    }
    getUserKeyPassword() {
        return stored.keyPassword;
    }
    async load() {}
    async setUserKeyPassword(p: string) {
        stored.keyPassword = p;
        save();
    }
    async setSessionInfo(info: SessionInfo) {
        this.uid = info.uid;
        this.accessToken = info.accessToken;
        if (info.refreshToken) {
            this.refreshToken = info.refreshToken;
        }
        stored.uid = this.uid;
        stored.refreshToken = this.refreshToken!;
        save();
        this.listeners.forEach((cb) => cb());
    }
    async setTelemetryEnabled() {}
    async signOut() {
        console.error('Proton signed this session out');
    }
}

const logger = {
    debug: () => {},
    info: () => {},
    warn: (...a: unknown[]) => console.error('warn:', ...a),
    error: (...a: unknown[]) => console.error('error:', ...a),
};

CryptoApi.init({});
CryptoProxy.setEndpoint(new CryptoApi(), (endpoint) => endpoint.clearKeyStore());

const credentials = new Credentials();
const apiClient = new ApiClient({
    baseUrl: 'drive-api.proton.me',
    appVersion: stored.appVersion,
    credentials,
    logger,
});
const accountApi = new AccountApi(apiClient);
const addresses = new Addresses(accountApi, credentials, CryptoProxy, logger);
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

const sdk = new ProtonDriveClient({
    config: { baseUrl: 'drive-api.proton.me', clientUid: randomUUID() },
    httpClient: { fetchJson: request, fetchBlob: request },
    entitiesCache: new MemoryCache(),
    cryptoCache: new MemoryCache(),
    account: addresses,
    openPGPCryptoModule: new OpenPGPCryptoWithCryptoProxy(CryptoProxy),
    srpModule: srp,
});

const started = Date.now();
const root = await sdk.getMyFilesRootFolder();
console.log(`signed in as ${stored.email}; root folder reached in ${Date.now() - started} ms`);

let firstFile: string | undefined;
let folders = 0;
let files = 0;

for await (const node of sdk.iterateFolderChildren(root)) {
    const name = node.name.ok ? node.name.value : '(name could not be decrypted)';

    if (node.type === 'folder') {
        folders++;
    } else {
        files++;
        firstFile ??= node.uid;
    }

    console.log(`  ${node.type === 'folder' ? 'dir ' : 'file'}  ${name}`);
}

console.log(`${folders} folder(s), ${files} file(s) in the root`);

if (firstFile) {
    const downloader = await sdk.getFileDownloader(firstFile);
    let bytes = 0;
    const sink = new WritableStream<Uint8Array>({
        write(chunk) {
            bytes += chunk.byteLength;
        },
    });

    const t = Date.now();
    await downloader.downloadToStream(sink).completion();
    console.log(`downloaded the first file: ${bytes} bytes in ${Date.now() - t} ms, signature verified`);
}

process.exit(0);
