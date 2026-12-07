# Plan: sign in through the browser

Status: **built**, for the window and for `carbonate auth` (which issue #35 — human verification asked for again after the CAPTCHA — made the obvious next step). Written 3 December 2026.
The evidence is in [FILES-PLAN.md](FILES-PLAN.md), spike question 1.

## Test results (3 December 2026)

A throwaway spike (`fork-probe -write`, not merged) on the free test account, through carbonate's
own code, under `external-drive-carbonate@0.0.1-alpha`:

| | Result |
|---|---|
| Resume and refresh the forked session | OK |
| Create and delete a contact | **OK** |
| Create an event | **403, 9100** "Access token does not have sufficient scope", on `GET /calendar/v1/<id>/members` |

- Calendar members hold the calendar keys. Without them carbonate can neither
  read nor write events. Only listing calendars works.
- The session's scopes (`full, self, user, loggedin, nondelinquent, drive,
  docs, verified, settings`) contain nothing for calendar. Proton gives a
  Drive fork no calendar access, and that is deliberate.

**Other names, tested afterwards.** The account page decides the rights from
the app (`app=` in the URL) and the client ID in the payload. The two must
match (`handleDesktopFork.ts` in ProtonMail/WebClients: the client ID must
contain the app name). Who may start a fork (`GET /auth/v4/sessions/forks`,
without an account):

| App version | Fork allowed | Note |
|---|---|---|
| `external-drive-…` | yes | free OK, no calendar scope |
| `external-pass-…` | yes | Pass only, not useful for carbonate |
| `external-calendar-…`, `external-mail-…`, `external-contacts-…`, `external-account-…` | no, 5002 | does not exist for third parties |
| `linux-mail@1.0.0` (carbonate's current name) | yes | free account: page says "signed in to Proton Mail for GNU/Linux", but collecting the session gives **422, 9200** |
| `web-calendar@…` | — | Proton's own web app; posing as it is forbidden by the guidelines and not tried |

So for a **free** account, calendar access for a third-party app is closed
on every route: `linux-mail` is paid-only, whether by password or through the
browser, and the names that do work for free accounts carry no calendar scope.

**Paid account, tested on 3 December 2026** (the author's own account,
read-only, session logged out afterwards). Browser login as `linux-mail@1.0.0`
with `app=mail` and client ID `linux-mail`:

- scopes: `full, self, organization, payments, keys, parent, user, loggedin,
  paid, nondelinquent, mail, calendar, pass, verified, settings, wallet, meet`
- users, addresses, calendars, contacts: OK
- **members and keys of a calendar: OK.** This is exactly what the Drive fork
  was refused.
- Drive: 403, 9100. This session has no `drive` scope.
- the key password came through the fork, so no password was ever typed into
  carbonate.

**Decision (replaces the earlier one):**

- **carbonate signs in only through the browser**, with two sessions, each
  under an honest name:
  1. **`linux-mail`** for calendar and contacts. It replaces the password
     login and grants the same rights. Paid accounts only, as the password
     login is today for new logins.
  2. **`external-drive-carbonate`** for Drive, as the helper's own session.
     This works on free accounts too. It is optional: "Connect Proton Drive".
- Password login goes away. Existing sessions keep resuming until they fail.
- Free accounts can only use Drive (and contacts through a fork, but there is
  no reason to build that). carbonate's README states this plainly.

- The sections below describe the original plan.
  - Still valid: the fork flow, the payload, the tests, the window design,
    removing `Login`, and storing the app version per session (now
    `linux-mail` for the main session).
  - Changed: the app version of the main session stays `linux-mail@1.0.0`
    instead of `external-drive-…`, and the `app=` parameter in the URL depends
    on the session (`mail` or `drive`).

## Why

Today carbonate signs in with a password, identifying itself as
`linux-mail@1.0.0`. Two things have changed:

1. **Free accounts can no longer sign in that way.** Proton answers a new
   login with 422, code 9200: "Unlock access by upgrading to any paid Proton
   Mail plan".
2. **Proton's own Drive CLI signs in through the browser.** The browser signs
   in at `account.proton.me` and forks a child session to the client that is
   waiting. Under `external-drive-carbonate@…` this works, on a free account
   too. That child session could read Drive, calendar, contacts, user and
   addresses.

Browser sign-in also brings:

- **carbonate never sees the Proton password.** Two-factor, CAPTCHA and
  security keys (FIDO2, which carbonate rejects today) are handled by Proton's
  own page.
- **It is the only login Drive allows.** FILES-PLAN.md depends on it.
- **Honest identification**, in the form Proton's third-party guidelines ask
  for, instead of posing as Proton's mail app.

## Decisions

| | Choice |
|---|---|
| New logins | **Browser only.** Password login and its CAPTCHA, two-factor and mailbox-password handling go away. |
| Existing sessions | **Keep working.** A stored `linux-mail` session resumes as it does now, until it fails. After that the only way back in is the browser. |
| App version | Main session `linux-mail@1.0.0` (`app=mail`, client ID `linux-mail`). Drive session `external-drive-carbonate@<version>-<channel>` (`app=drive`, client ID `external-drive`), taken from the build version. Stored per session. |
| Bridge password | Unchanged: still generated by carbonate, still encrypts the session, still what DAV clients use. |

## Step 0: test writes before building

The spike only read data. Before carbonate depends on this, check on the
**test account** whether a fork session under `external-drive-carbonate` may
also write:

- create an event and delete it again (`PUT …/events/sync`), and create a
  calendar (`POST /calendar/v1`, which already exists in carbonate);
- create a contact and delete it again.

Extend the spike with a `-write` flag that does this, cleans up
after itself, and only runs on an account named explicitly.

If writing is refused, the plan changes: browser login for Drive only, and the
problem of free accounts stays.

## How it works

Taken from Proton's account package (`incubating/account/js/src/authWeb.ts`)
and confirmed by the spike:

1. `GET /auth/v4/sessions/forks`, sent with the app version and no session,
   returns a `Selector` and a `UserCode`.
2. Make 32 random bytes as the key. The sign-in URL is
   `https://account.proton.me/desktop/login?app=drive&pv=3#payload=` followed
   by the URL-escaped `0:<UserCode>:<base64 key>:external-drive`. The key sits
   after the `#`, so it is never sent to a server.
3. Poll `GET /auth/v4/sessions/forks/<Selector>` every 5 s, for at most
   10 minutes. 422 means not signed in yet.
4. The answer contains `UID`, `AccessToken`, `RefreshToken` and `Payload`.
   The payload is AES-256-GCM (12-byte nonce first, tag last, AAD `"fork"`)
   around `{"keyPassword": …}`, which is the **salted** key password.
5. `GET /core/v4/users` supplies the user ID and name for the session.

## Changes

### `internal/proton`

- **`fork.go`**, new: `BeginFork(ctx) (*Fork, error)` returns the URL, and
  `(*Fork).Wait(ctx) (*session.Session, error)` collects the result. The
  payload decryption is a small pure function, with tests.
- **App version per session.**
  - `newManager` and `attempt` take the session's app version instead of the
    global `appVersion()`.
  - A session that forked under `external-drive-…` must refresh under that
    same name. Whether a refresh under a different name works was not tested,
    and we will not depend on it.
  - `CARBONATE_APP_VERSION` stays as an override, for debugging.
- **`Resume`/`unlockStored`**: a fork session has a `SaltedKeyPassword` but
  no `MailboxPassword`. If the salted password no longer opens the keys
  (because a key was added or rotated), the fallback through the salts is not
  possible. Return a clear error instead: "sign in again".
- **`Login`** and its CAPTCHA, two-factor and mailbox handling are removed in
  the same change. `verify.go` goes with them.

### `internal/session`

- `Session` gets `AppVersion string`. A session file without it is an old
  `linux-mail` session and resumes under `linux-mail@1.0.0`. `fileVersion`
  stays 1, because a field JSON leaves empty is backwards compatible.
  Test with an old file as a fixture.

### CLI (`cmd/carbonate`)

- `carbonate auth`, without a username:
  - prints the URL and tries to open it (`xdg-open`, which goes through the
    OpenURI portal inside the Flatpak);
  - waits, then stores the session and prints the bridge password as it does
    now.
- `-keep-bridge-password` and `retireOldSession` stay. Revoking the old
  session matters even more now, because every login creates an extra Proton
  session.
- `--password-stdin` goes. The usage text and the README change with it.
- Before the URL, print once: *"This is a third-party application not
  officially supported by Proton."* Proton's guidelines require that line
  wherever credentials are entered.

### Window (`cmd/carbonate-gui`)

- The login page becomes one button, **Sign in with Proton**, opened through
  `gtk.UriLauncher`, which uses the portal. Below it:
  - a "Copy link" option, for signing in on another device;
  - a spinner while it waits, and a Cancel button;
  - the third-party sentence.
- The fields for two-factor code, mailbox password and verification token go.
- Errors on this page get a fixed spot instead of a toast, which cuts off the
  error message today.

### Docs

- README "First run", SETUP.md and OPERATING.md: sign in through the browser.
- ARCHITECTURE.md:
  - "carbonate works on a free one" is out of date;
  - a section on the fork flow and the app version per session;
  - the reason `linux-mail` survives only for old sessions.

## Testing

With Go's own `testing` package, as the rest of the repo:

- **Payload:** encrypt in the test with a known key, then decrypt, check the
  tamper and wrong-key cases, and reject a short blob.
- **Fork flow against a fake:** go-proton-api's fake server has no fork
  endpoints. `internal/protontest` gets them: init, 422 for N polls, then the
  result. Test the time limit and cancelling too.
- **Session migration:** an old file without `AppVersion` resumes as
  `linux-mail`. A new one resumes under its own name, and the requests carry
  that name.
- **Resume without `MailboxPassword`** gives the "sign in again" error, not
  a panic or a vague message.
- **Live, by hand, on the test account:** browser sign-in through the Devel
  Flatpak, then GNOME Calendar and Contacts through GNOME Online Accounts.
  After that the window fix from `fix/activate-after-background-start` can
  finally be tested for real.

## Open

- **Fair use of the name.** The app version says `drive`, while the same
  session also serves calendar and contacts. Proton's guidelines require that
  name to describe the app accurately. It is defensible once carbonate does
  serve Drive, but Proton may see it differently. If it goes wrong, Proton can
  block one version without breaking the others.
- **Client ID.** `external-drive` is the ID for third-party forks. Proton has
  no ID for calendar or contacts clients.
- **Proton's refresh behaviour** for fork sessions over weeks: whether they
  lose scope the way `linux-mail` sessions do (`ErrSessionLostScope`). Watch
  this on the Devel build before releasing.
