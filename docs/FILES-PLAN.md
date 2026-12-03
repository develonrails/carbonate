# Plan: Proton Drive as WebDAV

Status: **plan, nothing built.** Written 3 December 2026.

GNOME Online Accounts offers three things for a WebDAV account: calendar,
contacts and files. carbonate serves the first two. This plan is about the
third, so that **Settings → Online Accounts** puts Proton Drive in the sidebar
of GNOME Files. It also works for any other WebDAV client.

[ARCHITECTURE.md](ARCHITECTURE.md) says Drive is out of scope for carbonate. If
this plan goes ahead, that line changes.

## Why not go-proton-api

go-proton-api has Drive calls: shares, links, children, revisions and blocks.
Doing it in Go on that library is the obvious route, and the wrong one:

- **It is what rclone's `protondrive` backend runs on**, through
  Proton-API-Bridge. In 2026 that backend is mostly broken. It fails with 401s
  on refresh, 422 "outdated version of the app" on upload, and key unlock
  failures since v1.76. It has had no maintainer since late 2025.
- **Drive encryption is done by the client.** Node keys, name hashes, block
  encryption, manifest signatures and revisions would all be code we write and
  get right ourselves.
- **Proton is moving Drive to a new cryptographic model**, targeted for end
  2026 or early 2027. Every client that only knows the current model stops
  working on that day. Our own code would need a rewrite. The official SDK only
  needs a version bump.

## Why the official SDK

[ProtonDriveApps/sdk](https://github.com/ProtonDriveApps/sdk) is MIT-licensed.
It has clients in TypeScript (`client/js`, `@protontech/drive-sdk`) and C#. It
is the same code Proton's own apps and its `proton-drive` CLI use.

Proton allows it in personal, non-commercial projects, on these conditions
(README, "Usage Guidelines for Personal Projects"):

| Condition | What it means for carbonate |
|---|---|
| `x-pm-appversion: external-drive-{name}@{semver}` | Drive requests identify as `external-drive-carbonate@x.y.z`. Today carbonate sends `linux-mail@1.0.0`. See spike question 1. |
| Event-based sync, no polling, no frequent recursive walks | A cache of the tree, kept current through Drive events. A file manager browsing the mount must not turn into a walk of the whole Drive. |
| Official endpoints only, no proxying to other domains | Requests go to Proton's own domain. Forwarding them through our local process is fine; changing the target domain is not. |
| No Proton branding | Already the case. |
| Say at the login prompt that this is an unofficial third-party app | **Not there today.** The login in the CLI and in the window needs a line like "This is a third-party application not officially supported by Proton." |

The SDK is pre-release. Its interface can change, and Proton calls it "not yet
ready for third-party production use". We pin a version and update on purpose.

The SDK **does not do** login, session management or the address provider. The
app supplies those three. carbonate already has the first two.

## What the SDK needs from us

`new ProtonDriveClient({ httpClient, account, openPGPCryptoModule, srpModule,
entitiesCache, cryptoCache, ... })`. Two of those are where carbonate comes in:

- **`httpClient`** (`ProtonDriveHTTPClient`): `fetchJson` and `fetchBlob`.
  These are authenticated requests, with UID, access token and app version
  added by us, and a refresh when the token expires.
- **`account`** (`ProtonDriveAccount`): own addresses with their **unlocked
  private keys**, plus public keys of other addresses (for sharing).

Proton's CLI fills these with `proton-drive-sdk-account`, an account package in
`incubating/account/js` of the same repo. It handles addresses and unlocking
keys from the key password. We can use that too, but it is even less stable
than the SDK.

## Shape

```
GNOME Files / gvfs (dav://)
        │  WebDAV
        ▼
carbonate serve ──/caldav/, /carddav/──▶ existing (Go, go-proton-api)
        │
        └─/files/──▶ carbonate-drive (TypeScript, @protontech/drive-sdk)
                         │  own Drive session (browser login)
                         ▼
                     Proton Drive API
```

- **carbonate-drive** is a small helper process in TypeScript. It holds a
  `ProtonDriveClient`, a tree cache and the Drive event loop. It serves WebDAV
  on a Unix socket in `$XDG_RUNTIME_DIR`, and carbonate forwards `/files/` to
  it. carbonate starts and stops it. Without the helper the bridge works
  exactly as it does now.
- **The helper has its own Proton session**, created through the browser
  login (a session fork as `external-drive-carbonate`). The spike showed that
  carbonate's `linux-mail` session is the wrong one for Drive, and that a
  Drive fork cannot do calendar. Two sessions, each under an honest name:
  - **No sharing of refresh tokens.** Each session belongs to one process. The
    proxy idea (helper requests through carbonate) is dropped.
  - The fork supplies the salted key password itself, so carbonate does not
    pass on any key material.
  - The Drive session is stored encrypted next to `auth.json` (say
    `drive.json`), with the same bridge password, so that starting at login
    stays unattended. carbonate passes that password to the helper over the
    socket at startup, never through argv or environment variables.
  - Signing in to Drive is a separate step in the window: "Connect Proton
    Drive", which opens the browser. Calendar and contacts work without it.

## Spike first

These three questions decide whether this shape holds. Answer them before
building anything:

1. **App version per request.** Does Proton accept Drive requests with
   `external-drive-carbonate@…` on a session created as `linux-mail@1.0.0`? If
   not, options are logging in with the Drive version from the start, or a
   second session through session forking. Each has consequences for the login
   flow and for the existing CalDAV/CardDAV calls.

   *Answered on 3 December 2026, with a free test account.*

   What Proton does with each app version:

   | Request | `linux-mail@1.0.0` | `external-drive-carbonate@…` |
   |---|---|---|
   | Anonymous session (`POST /auth/v4/sessions`) | 200 | **422, 8004** "Operation not allowed" |
   | Password login (`POST /auth/v4`), free account | **422, 9200** "Unlock access by upgrading to any paid Proton Mail plan" | not reached: the anonymous session fails first |
   | Start a browser fork (`GET /auth/v4/sessions/forks`) | — | 200, Selector + UserCode |

   - **Password login is closed to third-party Drive apps.** Proton's Drive
     CLI does not use it. It signs in in the browser: it opens
     `account.proton.me/desktop/login?app=drive&pv=3#payload=0:<UserCode>:<key>:external-drive`,
     then polls `GET /auth/v4/sessions/forks/<Selector>` (422 until done). It
     receives UID, access and refresh token, plus an AES-256-GCM payload
     (nonce first, tag last, AAD `"fork"`) holding the salted key password.
     See `incubating/account/js/src/authWeb.ts`.
   - **A throwaway spike, `fork-probe`** (not merged), rebuilt that
     flow. It makes read-only requests, saves nothing, and logs the session
     out afterwards. Result on the free test account:
     - scopes: `full, self, user, loggedin, nondelinquent, drive, docs,
       verified, settings`
     - `/core/v4/users`, `/core/v4/addresses`, `/drive/volumes`,
       `/drive/shares`, `/calendar/v1` and `/contacts/v4/contacts`: **all OK**
     - Drive had no volume yet, because the account has never opened Drive.
     - the key password arrived: 31 bytes, the same form as carbonate's
       `SaltedKeyPassword`.
   - **What this means:**
     - Drive works with a browser fork under an honest app version, including
       on a free account.
     - The same session can **also read calendar and contacts**. So a fork
       login could also solve the 9200 that now blocks free accounts from
       carbonate (see below).
     - **Writing**, tested afterwards with `fork-probe -write`: contacts OK,
       but calendar fails with **403, 9100**. The session has no calendar
       scope, so carbonate cannot read the calendar keys and cannot read or
       write any events. See BROWSER-LOGIN-PLAN.md. **So browser login only
       for Drive**, not for calendar or contacts.
     - Open question: whether Proton considers it a fair use of the `drive`
       name when the same session also serves calendar and contacts. Its
       guidelines require the app version to describe the app accurately.
   - **Consequence for carbonate's login:** a fork session has no
     `MailboxPassword`, only the salted key password. `Resume` now unlocks with
     `MailboxPassword` (`internal/proton/client.go`), so it would have to
     unlock with `SaltedKeyPassword` directly.

   **9200 also affects carbonate today.** A *new* login with `linux-mail` is
   refused for free accounts. ARCHITECTURE.md ("carbonate works on a free
   one") and the comment above `defaultAppVersion` are out of date for new
   logins. Existing sessions keep working, as the author's account shows, but
   that account may be paid, so this proves nothing for free accounts.
2. **Which URL GNOME Online Accounts mounts.** *Answered from the source of
   gnome-online-accounts 3.58.1 (`goawebdavprovider.c`, `goadavclient.c`):
   `/files/` works.* The **Files** field in the dialog is checked on its own,
   with `OPTIONS`, and needs a `DAV` header containing `1`. Whatever it
   resolves to is stored as `Uri`, and `Uri` is what gvfs mounts. If the field
   is left empty, `Uri` becomes the server root, which is why existing accounts
   have `Uri=http://127.0.0.1:8080/`. So SETUP.md will say: Files =
   `http://127.0.0.1:8080/files/`. Existing accounts need `Uri` changed in
   `~/.config/goa-1.0/accounts.conf`, or the account removed and added again.
   gvfs sends the same username and bridge password, so `/files/` uses the
   authentication carbonate already has. Still to do: a live
   `gio mount dav://…/files/` once something is served there.
3. **Runtime in the Flatpak.** *Answered by research, not yet tried:*
   - **Node, not Bun.** There is no Bun SDK extension, flatpak-node-generator
     cannot read `bun.lock`, and Flathub requires runtime dependencies to be
     built from source. A prebuilt Bun inside the app risks being rejected.
   - **`org.freedesktop.Sdk.Extension.node26` at build time only.** Its
     `install.sh` copies `node` into `/app`, so nothing is needed at run time.
     The cost is about 100 MB of Flatpak. Node ≥ 25 has the
     `Uint8Array.toBase64` family the SDK needs, so no polyfill.
   - **From npm:** `@protontech/drive-sdk` (0.25.0 as of 1 Dec 2026, MIT) and
     `@protontech/crypto` (2.2.0, **GPL-3.0**, a peer dependency). Neither has
     native addons. Pin them in an npm lockfile and generate offline sources
     with flatpak-node-generator, alongside `go.mod.yml`.
   - **A bundler is required.** `@protontech/crypto` ships raw `.ts` with
     enums, and Node will not strip types inside `node_modules`. Bundle the
     helper to a single `.mjs` with esbuild-wasm, which has no platform binary.
     Leave the SDK's WASM search module out.
   - **Licence:** because of the GPL-3.0 crypto package, the bundled helper is
     distributed under GPL-3.0. carbonate itself stays MIT, since it talks to
     the helper over a socket, as a separate program. The helper's source must
     be published with it. Check this before the first release.
   - Not verified: whether the node26 extension is available for the GNOME 50
     SDK, and whether esbuild handles the `.ts` exports.

## Spike result (3 December 2026)

Proton's SDK (`@protontech/drive-sdk` 0.25.0, `@protontech/crypto` 2.2.0)
runs under plain Node 26, with a Drive session carbonate got from the browser
(`proton.BeginFork(ctx, proton.Drive)`), on a free test account:

- root folder reached in 0.5 s; children listed with their names decrypted;
- a 550 kB image downloaded in 0.44 s, signature verified;
- the session refreshed itself under `external-drive-carbonate@…`.

What it took (branch `spike/drive-sdk`, `spike/drive-sdk/list.ts`, not for
merging):

- Proton's account package (`incubating/account/js`, MIT, not on npm) copied
  in, for the API client, token refresh and address keys. Its
  `SessionCredentials` is a small in-memory class here; rotated tokens are
  written straight back.
- esbuild bundles it to one 1.6 MB `.mjs`, with
  `--alias:openpgp/lightweight=openpgp`, because `@protontech/crypto` imports
  openpgp's browser-only build. No `--conditions=browser`, and no
  `createRequire` banner: the SDK already declares one.
- The SDK logs every request at INFO through its default telemetry. The
  helper passes its own, quiet one.
- `FileDownloader.getSeekableStream()` exists, so a `GET` with `Range` can be
  answered without downloading the whole file first.

**Changed by the spike:** the helper owns the Drive session while it runs,
rather than sending each request through carbonate. Proton's account package
already refreshes tokens, and keeping that in one place is simpler than
proxying. carbonate keeps storing `drive.json`. It passes the session to the
helper at start and stores every rotated token the helper reports back, and
it stops refreshing the Drive session itself while the helper runs.

## Where it stands (3 December 2026, evening)

Branch `feat/drive-files`, on top of `feat/browser-sign-in` (PR #34). Work in
progress, no PR yet.

**Built, tests green:**

- `drive-helper/`, the Node helper (GPL-3.0). It does read-only stat, list
  and read over a Unix socket. Listings are cached per folder until Proton's
  events say otherwise, and for at most 10 minutes. At most 4 listings run at
  once. A 64 MiB cache holds decrypted 1 MiB chunks, and an open reader is
  reused for 30 s.
- `internal/drive`: starts the helper, stores the tokens it rotates, and
  serves a read-only `webdav.FileSystem`. Stats come from the last listing,
  so WebDAV's question per entry does not reach the helper. `Switch` is an
  empty folder until Drive is connected.
- The server serves files at `/`, so GNOME Online Accounts works with the
  Files field left empty. `caldav`, `carddav` and `.well-known` at the top of
  Drive are hidden. The bridge also runs with only Drive connected, for free
  accounts.
- The window starts and stops the helper with the bridge, and shows Drive
  problems on its row.
- The Devel manifest carries Node 26 (`org.freedesktop.Sdk.Extension.node26`)
  and a prebuilt `drive-helper/dist/drive-helper.mjs`.

**Next:**

1. Live test in the Devel build with the free test account: Drive → Disconnect
   (the author's account), then Connect with the test account. Check:
   - `gio mount dav://127.0.0.1:8081/` with the bridge password, then
     `gio list`, `gio cat` a file;
   - GNOME Files through a GNOME Online Accounts account;
   - Activity for helper errors.
2. Phase 2, writing, on the test account only: PUT (new file and new
   revision), MKCOL, MOVE, DELETE to the trash.
3. Phase 3, packaging: build the helper inside the Flatpak, offline, from
   `package-lock.json` (flatpak-node-generator), in the release manifest too.
   Until then a release build has no helper, and a connected Drive says so on
   its row.
4. Not for merging: `spike/drive-sdk/` and `cmd/drive-session-spike/`.

**On another machine:**

- Go, and gtk4 headers for the window (see CONTRIBUTING).
- Node ≥ 24 for `drive-helper` (`npm ci --ignore-scripts && npm run build && npm run check`).
- For the Devel Flatpak: `org.gnome.Sdk//50`, the golang and node26 SDK
  extensions, and a prebuilt helper.

## Phases

1. **Spike**: the three questions above, with a script that lists the Drive
   root through carbonate's session.
2. **Read-only**: PROPFIND and GET on `/files/`, the tree cache, Drive events.
   GNOME Files can browse and open files. This alone is already useful.
3. **Write**: PUT (upload, new revision), MKCOL, MOVE (rename and move),
   DELETE as move to trash, never permanent deletion.
4. **Crypto migration**: bump the SDK as soon as Proton releases the version
   with the new model, and test before the switchover date.

Out of scope: offline sync, Photos, sharing, and anything a mount cannot show.
For offline sync, [pdfs](https://proton.narl.io/drive/) (FUSE plus two-way
sync, Rust, third-party) is a better fit than a WebDAV mount.

## Calendar and contacts stay as they are

The SDK only covers Drive (plus Photos and public links). Proton has no SDK for
calendar or contacts, so those stay on go-proton-api and our own write path.

The account package in `incubating/` (login, sessions, addresses, in C# and JS)
could one day replace carbonate's own login code. That is a separate decision,
for when it is out of `incubating/`.
