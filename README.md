<p align="center">
  <img src="build/flatpak/io.github.develonrails.Carbonate.svg" width="128" alt="">
</p>

<h1 align="center">Carbonate</h1>

<p align="center">Your Proton calendars, contacts and files, in the apps you already use.</p>

Carbonate is a third-party bridge for Proton. It serves Proton Calendar and
Proton Contacts as CalDAV and CardDAV, so standards-compliant clients —
GNOME Calendar, Thunderbird, Evolution, Calendar.app, DAVx5 — can talk to
Proton, and puts Proton Drive in the sidebar of GNOME Files. Everything is
decrypted on your own machine; you sign in on Proton's own website.

<p align="center">
  <img src="docs/screenshots/main-light-dark.png" width="560" alt="Carbonate's window, the left half in the light style and the right half in the dark style: Calendar &amp; Contacts and Drive, each with a Connect button">
</p>

> [!WARNING]
> **carbonate is a work in progress, and not yet released.** There is no
> tagged version and nothing on Flathub yet: installing tracks `main`, so an
> update can bring anything that landed since. It talks to a private API that
> Proton can change without warning, and it holds the keys to your calendar
> and contacts. Treat it as something to experiment with, keep a way back to
> the web app, and expect to re-read this file after pulling.

> **Status: calendars and contacts both work**, in both directions, verified
> against a live Proton account — attendees, reminders, recurring events and
> invitations included. **Drive works** in GNOME Files. See
> [Status](#status) for what is still missing.

## Documentation

| | |
|---|---|
| [docs/SETUP.md](docs/SETUP.md) | Connecting a client — GNOME Online Accounts, GNOME Calendar, GNOME Contacts, everything else |
| [docs/OPERATING.md](docs/OPERATING.md) | Running it day to day — the bridge password, sessions, logs, what to do when nothing syncs |
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | How it works inside, and what Proton's private API actually does |
| [docs/CONTRIBUTING.md](docs/CONTRIBUTING.md) | Building, testing, packaging |

## Why

Proton has no CalDAV or CardDAV support and no public API. That is a deliberate
consequence of end-to-end encryption: DAV is a server-side protocol that expects
the server to read and edit your data, and Proton's servers cannot. The bridge
model — the one Proton Mail Bridge already uses for IMAP and SMTP — is the way
out: decrypt locally, then re-expose the plaintext over a standard protocol on
localhost.

Two projects got there first, and carbonate stands on both:

- [hydroxide](https://github.com/emersion/hydroxide) — CardDAV, IMAP and SMTP.
  Casually maintained; archived on GitHub in August 2026 and moved to Codeberg.
- [protoxide](https://github.com/mathewcsims/protoxide) — CalDAV, two-way sync.

Neither does calendar *and* contacts in one daemon, and neither refreshes its
session silently — with both, you re-authenticate by hand when the token
expires. Those two gaps are carbonate's reason to exist.

## Design

```
CalDAV/CardDAV client  →  go-webdav backend  →  local cache (decrypted)
                                                      ↑
                                     refetch only when Proton's
                                       change token has moved
                                                      ↓
                                        go-proton-api  →  Proton API
```

Proton's data model happens to be the DAV formats already:

- **Contacts** are vCards, split into cards by protection level (cleartext,
  signed, encrypted+signed).
- **Events** are iCalendar, split across `SharedEvents`, `CalendarEvents`,
  `AttendeesEvents` and `PersonalEvents`, each with signed and encrypted
  sections under a per-calendar key.

Reading means reassembling those parts; writing means splitting them back apart
correctly. go-proton-api offers no calendar write endpoints, so carbonate calls
Proton's sync endpoint itself. [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) has
the detail, including the ways Proton rejects a bad write.

## Install

The Flatpak carries the window, the command-line tool and a recent GTK, so
there is nothing to build and no GLib version to worry about.

**carbonate is not on Flathub yet.** Until it is, add the repository CI
publishes from the current `main`:

```sh
flatpak remote-add --user --if-not-exists --from \
    carbonate https://develonrails.github.io/carbonate/carbonate.flatpakrepo

flatpak install --user carbonate io.github.develonrails.Carbonate
```

You add the remote once. After that `flatpak update` picks up every new build,
and so does GNOME Software — the same as any other Flatpak you have installed.
Builds move with `main` and carry no upgrade guarantees.

Each build is signed, and the key travels inside the repository file above, so
adding the remote is also what establishes what to trust.

There is a single-file bundle on [the `continuous`
release](https://github.com/develonrails/carbonate/releases/tag/continuous) for
installing without a remote. Prefer the repository: a bundle cannot be updated
in place. Every one is the same ref at the same version, so a second `install`
stops at "already installed"; `flatpak update` has no remote to pull from; and
GNOME Software refuses it outright while trying to invent an origin for the
debug extension.

Once there is a Flathub listing this becomes:

```sh
flatpak install flathub io.github.develonrails.Carbonate   # not yet available
```

To build it yourself, see [docs/CONTRIBUTING.md](docs/CONTRIBUTING.md).

## First run

Open Carbonate and press **Connect** next to **Calendar & Contacts**. Your
browser opens Proton's own sign-in page; sign in there — with whatever second
factor, security key or verification your account asks for — and Carbonate
picks up the connection and starts serving. It never sees your Proton
password. **Calendar & Contacts settings** shows the address and the bridge
password to give your calendar app. Turning on **Start at login** asks your system for
permission to run in the background, so the bridge is already there the next
time your apps look for it — you can withdraw that later in your system's
background app settings.

> [!NOTE]
> Proton only gives calendar access to apps like this one on a **paid Proton
> Mail plan**. On a free account the sign-in succeeds, and Carbonate then says
> Proton refused it. Accounts connected before Proton made this change keep
> working.

**Drive** has its own Connect button, and works on free accounts too. Once
connected, **Proton Drive** appears in the cloud section of GNOME Files'
sidebar, and opens without asking for a password. A sync icon there shows
changes on their way to Proton, a warning icon a problem, and its tooltip says
which; right-click it to open Drive on the web or stop serving it. Browse, open, upload, make
folders, rename, move, copy and delete, as in any folder; a file uploaded over
another becomes a new version of it, and what is deleted goes to Drive's
trash, from where Proton's apps can restore it. **Serve to Files** stops and starts
serving Drive, and **Serve to your apps** does the same for calendar and
contacts — each on its own, both remembered across a restart;
**Drive settings** turns the sidebar entry off and on. Under the hood carbonate
runs Proton's own Drive SDK, which takes care of Drive's end-to-end encryption;
see [docs/FILES-PLAN.md](docs/FILES-PLAN.md).

The same thing from a terminal, which signs in through the browser too — it
prints the address, so it can be opened on another computer as well:

```sh
carbonate auth              # calendar and contacts
carbonate auth -drive       # Proton Drive
carbonate serve             # serve CalDAV and CardDAV on 127.0.0.1:8080
```

The first `auth` prints a randomly generated **bridge password** once. It
encrypts the stored sessions, and your apps will use it as their password.
Later ones keep it.

Then point a client at:

| | |
|---|---|
| Calendar | `http://127.0.0.1:8080/caldav/` |
| Contacts | `http://127.0.0.1:8080/carddav/` |

On GNOME, **Settings → Online Accounts → Calendar, Contacts and Files** sets up
both at once. [docs/SETUP.md](docs/SETUP.md) covers that and every other client,
including the details that are easy to get wrong.

## Commands

```sh
carbonate auth              # sign in through the browser; -drive for Proton Drive
carbonate calendars         # list calendars; --events to show them, --ics for raw iCalendar
carbonate event put         # create or replace an event from iCalendar on stdin
carbonate event delete      # delete an event by its iCalendar UID
carbonate contacts          # list contacts; --vcard for the full vCard
carbonate sessions          # list Proton sessions; -revoke-stale to clear old ones
carbonate serve             # serve CalDAV and CardDAV on 127.0.0.1:8080
carbonate serve -log        # ...and report every request and every change
```

```console
$ carbonate calendars --events
Test kalender! — 1 event(s)
  2026-09-15 (all day)  Test!

$ carbonate event put < event.ics
Created event kH1f5bFeN3p7LB0D22GANXAbVo9uyQQf...

$ carbonate event put < edited.ics      # same UID
Updated event kH1f5bFeN3p7LB0D22GANXAbVo9uyQQf...

$ carbonate event delete --uid meeting@example.com
Deleted event meeting@example.com
```

`event put` is CalDAV PUT semantics: the client owns the UID and does not need
to know whether Proton has seen it before. The write path is therefore
exercised exactly as the DAV endpoint will use it.

There is also `carbonate-gui`, a small GTK window for logging in and starting
the server without keeping a terminal open. It runs the same server from the
same package, so the two cannot drift apart.

## Status

Done:

- [x] SRP login, TOTP, two-password mode, anonymous session handshake
- [x] Encrypted session at rest, with rotated refresh tokens persisted
- [x] Sign-in through Proton's own page in the browser, window and terminal alike
- [x] Calendar: decrypt, reassemble, create, update, delete
- [x] Attendees: tokens, encrypted attendee part, RSVP status
- [x] Invitations mailed to guests over Proton's own iTIP path
- [x] Reminders, in both directions
- [x] Calendars: create, rename and recolour from a client
- [x] Contacts: decrypt, split, create, update, delete
- [x] Serve both over CalDAV and CardDAV, with `getctag` and `sync-collection`
- [x] Proton Drive in GNOME Files, through Proton's own Drive SDK: browse,
  open, upload, new folders, rename, move, copy, delete to the trash

Not done, and worth knowing before relying on carbonate:

- No tagged release and no Flathub listing. Updates work, but they track
  `main` rather than a version anyone has decided is ready.
- Cold start on a large account is slow: the first fetch decrypts everything.
- One Proton account per session file.
- Drive: GNOME Files offers **Delete Permanently** for any network location,
  but what you delete goes to Drive's trash. Files cannot restore from it or
  show earlier versions; Proton's own apps can. An app that saves by writing a temporary file and
  renaming it over the original leaves the original in the trash, not in its
  version history.
- A calendar cannot be deleted from a client. Proton refuses that to the
  bridge's session (403, code 9101: insufficient scope). Delete it in the web
  app.

Open issues live in
[the tracker](https://github.com/develonrails/carbonate/issues), each with its
reasoning.

## Scope

Calendar, contacts, and Proton Drive in GNOME Files.

**Mail** is already handled by the official [Proton Mail
Bridge](https://proton.me/mail/bridge), which is supported and does the job.

**Syncing a folder** — a local copy that works offline, with ticks on what
has been uploaded — is not what carbonate does. Drive is a network location:
always current, never stored on the computer. Proton's
[Drive CLI](https://proton.me/blog/proton-drive-cli) copies files in and out
from a terminal.

## Security and risk

- This talks to **Proton's private, internal API**. There is no stability
  guarantee and no Proton QA. It can break at any time.
- Using an unofficial client is your own call with respect to Proton's terms.
  Use your own account.
- The session file is a long-lived credential, and the cache holds **decrypted**
  events and contacts on disk. Both are written `0600` — the same trade-off any
  desktop mail client makes, but make it knowingly.
- HTTP is deliberately unencrypted: the listener binds to loopback only, and
  basic auth is there to stop other local processes reaching your calendar
  rather than to protect the wire.
- Never commit `auth.json` or `calcache-*.json`. They are in `.gitignore`.

## License

MIT — see [LICENSE](LICENSE).

carbonate ports and adapts code from hydroxide and protoxide, both MIT. Their
copyright notices are retained in the files derived from them.

## Name

Carbonate (CO₃²⁻) is diprotic: it accepts two protons. This daemon speaks two
protocols to one Proton. It also keeps the `-oxide` family tradition started by
hydroxide, where OH⁻ + H⁺ gives you water.
