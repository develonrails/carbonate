# drive-helper

A small Node program that gives carbonate access to Proton Drive through
Proton's own [Drive SDK](https://github.com/ProtonDriveApps/sdk), which takes
care of Drive's end-to-end encryption. carbonate starts it, hands it the Drive
session on stdin, and talks to it over a Unix socket; carbonate itself serves
the files to GNOME Files as WebDAV. See `../docs/FILES-PLAN.md`.

Licensed **GPL-3.0-only** (see `COPYING`), because it bundles
`@protontech/crypto`, which is GPL-3.0. carbonate itself stays MIT: it runs this
as a separate program and only talks to it over a socket.

`src/account/` is Proton's account package (`incubating/account/js` in the SDK
repository), MIT, copied in because it is not published to npm.

## Protocol

stdin, one JSON line at start:

    {"uid": "...", "refreshToken": "...", "keyPassword": "...", "appVersion": "external-drive-carbonate@..."}

stdout, JSON lines:

    {"event": "ready"}                                  root reachable, socket listening
    {"event": "session", "uid": "...", "refreshToken": "..."}   store this: Proton rotated it
    {"event": "signedOut"}                              Proton ended the session
    {"event": "fatal", "message": "..."}

HTTP on the socket in `CARBONATE_DRIVE_SOCKET`, read-only for now:

    GET /stat?path=/a/b          {"name", "type": "file"|"folder", "size", "mtime", "mime"}
    GET /list?path=/a            {"entries": [ ...same... ]}
    GET /read?path=/a/b&offset=N the file's bytes from N to the end

The helper exits when stdin closes, so it never outlives carbonate.

## Build

    npm ci --ignore-scripts
    npm run build        # dist/drive-helper.mjs
