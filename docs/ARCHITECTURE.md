# Architecture

## Dependencies

| Concern | Library | Status |
|---|---|---|
| Proton API client, event loop | `github.com/ProtonMail/go-proton-api` | in use (master pseudo-version) |
| SRP authentication | `github.com/ProtonMail/go-srp` | via go-proton-api |
| OpenPGP | `github.com/ProtonMail/gopenpgp/v2` | via go-proton-api |
| CalDAV/CardDAV server | `github.com/emersion/go-webdav` | not yet added |
| iCalendar / vCard parsing | `github.com/emersion/go-ical`, `go-vcard` | not yet added |

### Pinning go-proton-api

**Do not run `go get github.com/ProtonMail/go-proton-api@latest`.** The newest
tag is v0.4.0, from 2022, but development continued on `master` without tagging.
Go's version ordering treats the current `v0.0.0-2026...` pseudo-version as
*older* than v0.4.0, so `@latest` silently downgrades you by four years. Use
`@master`.

v0.4.0 cannot log in at all any more — see the anonymous session below.

go-proton-api also depends on **Proton's fork of resty** via a `replace`
directive. Go ignores `replace` in dependencies, so our `go.mod` repeats it;
without it the build fails on missing multipart-stream APIs.

### What go-proton-api actually gives us

Worth knowing before planning the write path:

- **Calendar is read-only.** `GetCalendars`, `GetCalendarKeys`,
  `GetCalendarPassphrase`, `GetCalendarEvents` and friends exist, but there is
  no create, update or delete. The CalDAV write path will need endpoints we
  call ourselves.
- **Its structs have drifted from the live API.** `Calendar.Name` is the
  clearest case: the field no longer exists at the top level, so `GetCalendars`
  returns every calendar unnamed. `Conn.Get` exists for exactly this — raw
  authenticated requests decoded into our own structs. Expect to need it more
  as the API moves on.
- **Contacts have full CRUD** — `CreateContacts`, `UpdateContact`,
  `DeleteContacts`. CardDAV can be complete on this library alone.
- **Drive is partly there** (`ListVolumes`, `ListShares`, `GetLink`,
  `ListChildren`, `GetBlock`) — read-only. carbonate's Drive support goes
  through Proton's own SDK instead; see FILES-PLAN.md.
- **A fake Proton server ships in `go-proton-api/server`.** It backs our auth
  integration tests: real SRP, real key unlocking, no network and no account.
  It does *not* implement the calendar endpoints, so calendar work will need
  its own test doubles.

`go-webdav` exposes CalDAV and CardDAV as backend interfaces — we implement
`GetCalendarObject`, `PutCalendarObject` and friends, and it handles the
PROPFIND/REPORT XML. protoxide vendors go-webdav with an additive patch to emit
the CalendarServer `getctag` property, which lets clients detect changes without
rescanning; we want that patch too.

## Serving CalDAV and CardDAV

go-webdav derives a resource's kind from **path depth**, not from anything the
backend says, so the URL layout is not a free choice:

Both handlers also strip a configured `Prefix` before measuring, which is what
lets CalDAV and CardDAV share one listener:

| Depth | CalDAV | CardDAV |
|---|---|---|
| — | prefix `/caldav` | prefix `/carddav` |
| 1 | `/caldav/principal/` | `/carddav/principal/` |
| 2 | `/caldav/principal/calendars/` | `/carddav/principal/contacts/` |
| 3 | `/caldav/principal/calendars/{token}/` | `/carddav/principal/contacts/default/` |
| 4 | `…/{uid}.ics` | `…/{uid}.vcf` |

Putting the principal at `/` looks tidier and quietly breaks discovery: the
root is its own resource type and serves only `current-user-principal`.

The root above both prefixes is not a DAV collection, but it still has to
answer `OPTIONS` with a `DAV` header. That is the first question a client with
only a hostname asks, and a plain page without the header reads as "not a
WebDAV server" — GNOME Online Accounts gives up there and never reaches the
well-known paths, however correct they are. RFC 4918 section 10.1 asks for the
header anyway.

Proton has a single, unnamed collection of contacts, so the CardDAV address
book is a fixed one that carbonate neither creates nor deletes.

Two mappings are needed between Proton and URLs:

- **Calendar IDs** are base64 with `=` padding, which does not belong in a path,
  so a path segment is the first half of their SHA-256.
- **Resource names** are the client's to choose, and need not be the event UID.
  carbonate advertises UID-based names, but remembers what a client called
  something it PUT, or a later GET or DELETE at that path cannot find the event.

Reads are cached until Proton says the calendar has changed. The calendar
event loop's latest ID serves as both the CalDAV ctag and the cache's version:
one cheap request per poll decides whether to decrypt anything at all, so a
client polling every few seconds costs almost nothing while a change made
elsewhere appears on the next poll rather than after a timer.

The cache is also dropped on our own writes, because Proton records a change in
its event loop a moment after accepting it — straight after a write the token
still reads as it did before.

Contacts have no event loop, so their ctag is a hash of the contact listing:
every id with its modify time. That listing is metadata, so it costs one
request and no decryption — which matters, because a client asks for it on
every poll. It catches all three kinds of change: an id appears, an id's time
moves, an id goes away.

The core event loop's latest id would be cheaper still, and wrong: it moves
whenever any mail arrives, and each of those would send the client off to
refetch and decrypt an address book that had not changed.

The DAV backends take a `Store` interface rather than a Proton connection.
The methods are the operations DAV performs, not a window onto the API, which
keeps the fake in the tests small enough to be obviously right — and means the
backends can be tested without an account.

These corrections live in `internal/davcompat` and are applied to **both**
protocols. They were written for CalDAV first and not applied to CardDAV,
which is why the address book stayed read-only and never synced long after the
calendar worked: Evolution read the single merged privilege element, saw
`read`, and stopped.

### Making a client see a writable collection

GNOME Calendar connected on the first try but showed the calendar as
read-only. Two deviations in go-webdav 0.7.0 cause it, and `internal/davcompat`
corrects both on the way out rather than forking the library:

- **`<privilege><read/><write/></privilege>`.** RFC 3744 defines
  `DAV:privilege` as holding a *single* privilege, so this is one malformed
  element rather than two. A client reading only the first child sees `read`
  and stops there. Each privilege now gets its own element.
- **`Allow` omits `PUT`.** go-webdav answers OPTIONS on a collection with
  `OPTIONS, PROPFIND, REPORT, DELETE, MKCOL`, which reads as a collection that
  cannot be written to. `PUT`, `GET` and `HEAD` are added.

- **No `getctag`.** The CalendarServer property that lets a client skip a sync
  entirely is absent, so davcompat supplies it: the name is removed from the
  PROPFIND before go-webdav sees it — asking for a property it does not know
  earns a 404 propstat that would then have to be unpicked — and the answer is
  added to the response afterwards.

  **A supplied property must join the response's existing successful
  `propstat`, not arrive in one of its own.** A `propstat` per property is
  legal, and a client that reads the whole response is none the wiser, but
  Evolution Data Server — and so GNOME Calendar — stops at the first one it is
  shown (`e_webdav_session_getctag_cb` and `ecb_caldav_get_collection_props_cb`
  both return `FALSE`, which ends the traversal). A ctag it never reads is a
  calendar it refetches in full on every poll; a `supported-report-set` it
  never reads is `sync-collection` it never asks for.
- **The home set has no privileges.** go-webdav gives them for the address book
  and calls the property unknown on the home set above it. Apple's Contacts
  looks only there, and greys out Import without an answer. It is now told that
  what is in the home set can be read and changed, and nothing about adding
  address books to it.
- **An empty CardDAV filter matches nothing.** RFC 6352 makes the filter
  optional and an absent one matches everything, but go-webdav reads a filter
  with no conditions as matching nothing. A client that sends no filter would
  be shown an empty address book, so `QueryAddressObjects` returns everything
  in that case rather than calling the matcher.

- **`supported-report-set` answers 404**, and **`sync-collection` is not
  handled at all**. davcompat supplies the first and answers the second, so
  nothing is advertised that is not served.

### sync-collection

With a ctag a client knows *that* something changed; with sync-collection it
learns *what*, and fetches only that.

Proton's calendar event loop provides the deltas:
`GET /calendar/v1/{id}/modelevents/{cursor}` returns the events that moved,
a new cursor, `More` for paging and `Refresh` for "give up and read
everything".

Three things are not obvious:

- **The loop's `latest` ID is the sync token.** Not the cursor that comes back
  from reading the loop *at* `latest`, which is what carbonate used to hand
  out, on the reasoning that `latest` is not a consumed position and would make
  the next delta repeat the change that produced it.

  Measured against a live account, both halves of that are wrong. Two events
  created after a full sync are both reported when the walk starts from
  `latest`, and only the later one when it starts from the derived cursor: that
  cursor sits past changes which had not happened when it was issued. Since the
  client stores whatever token it is given, the skipped event never arrives at
  all — a calendar that syncs once and then goes quiet. The repeat does not
  happen either; asking the loop for changes since its own `latest`, with
  nothing changed, answers with no events and leaves the cursor where it was.
- **The action codes are ignored.** Proton says what happened to each event,
  but carbonate looks the ID up in the current state instead: still there
  means changed, gone means removed. That needs no assumption about what the
  codes mean and cannot disagree with what a read would show.
- **A removed event is named by Proton ID alone**, while the client knows it
  by a path built from the iCalendar UID — which has gone with the event. The
  mapping is therefore recorded on every read. If a deletion arrives for
  something this process never saw, the client is told to read everything
  rather than left holding an event that no longer exists.

**Contacts have no such loop,** so carbonate keeps a journal of its own. When
they are read for a client, they are compared with what they were the time
before, by path and ETag. Each comparison that finds something raises a count, and every
contact carries the count at which it last changed or went away. The sync token
is that count, together with an ID that tells the journal from another one, and
the ctag, for clients that compare tokens to see whether anything happened.

The journal is kept beside the session, in `contact-changes.json`. That is not
only to save a client work. Contacts on macOS 26 does not notice a deletion by
itself: where it compares the address book with its own, it takes the path of
the address book for that of every contact in it, and finds nothing to remove.
It has to be told, and a token that is lost with a restart would lose the
deletions with it.

It also has to be told that it can ask, and from where. It lists the home set
with `Depth: 1`, so `supported-report-set` is answered for the address book in
there as well. And it never asks without a token, which others do to begin: it
takes its first one from the `sync-token` property of the address book, and
lists the contacts that one time.

That property is answered without fetching the contacts. It is asked for along
with the home set, where a client expects an answer at once: with a few hundred
contacts, fetching them takes longer than Contacts waits. It gives up, which
ends the fetching too, and the next attempt goes the same way. The count in the
token may therefore be an earlier one, and the client is told of some changes it
has already seen.

### The ctag

`GET /calendar/v1/{id}/modelevents/latest` returns the calendar event loop's
latest ID, which changes whenever anything in the calendar does. That is the
right source for a ctag: one cheap request. Deriving one from the events
instead would mean listing them, the very work the ctag exists to avoid.

It **lags a second or two** behind a write, because Proton records the change
in the event loop asynchronously. A client that writes and immediately polls
sees the old token — harmless, since it already has its own change, but it does
mean a second client learns of it a moment later.

## Packages

- `internal/proton` — Proton's private API: auth, key unlocking, event loop.
- `internal/session` — credential storage and refresh. Encrypted at rest with a
  locally generated bridge password. **Transparent token refresh lives here.**
- `internal/cache` — decrypted events and contacts on disk, keyed by a URL-safe
  path token so DAV requests resolve to Proton IDs in O(1). Files are 0600.
- `internal/calendar` — reading, decrypting, splitting and writing events.
- `internal/contacts` — the same for contacts, which need far less work: Proton
  stores them as vCards already and go-proton-api merges the cards on read.
- `internal/caldav` — go-webdav backend mapping CalDAV onto `internal/calendar`.
- `internal/carddav` — the same for CardDAV over `internal/contacts`.
- `internal/davcompat` — the corrections both protocols need to go-webdav's
  responses, in one place rather than two. They lived in `internal/caldav`
  first, and the copy CardDAV never got is why the address book stayed
  read-only and never synced long after the calendar worked.
- `internal/server` — one listener serving both, with basic auth and the
  activity log. Shared by the command line and the window so the two cannot
  drift apart.

## Proton's data model

### Contacts

Already vCards. Each contact is a set of cards, one per protection level:

| Type | Meaning |
|---|---|
| 0 | cleartext |
| 1 | encrypted, unsigned *(legacy — protoxide fixed a bug where these were served as raw ciphertext)* |
| 2 | signed, not encrypted |
| 3 | encrypted and signed |

Read: decrypt each card with the address key, merge properties into one vCard.
Write: split properties back across the buckets, sign, encrypt.

**Which field goes in which card is not ours to choose.** The signed card
holds `version`, `prodid`, `fn`, `uid`, `email` — and `key`, `x-pm-mimetype`,
`x-pm-encrypt`, `x-pm-encrypt-untrusted`, `x-pm-sign`, `x-pm-scheme`,
`x-pm-tls`, the pinned keys and per-address encryption settings. Proton reads
those from the signed card and from nowhere else:
`getPublicKeysVcardHelper.ts` says so outright — *"all the info we need is in
the signed part"* — and returns no pinned keys at all if the card does not
have them.

So moving one into the encrypted card is not a slower route to the same
place. The value survives, because reading merges every card, but Proton
stops acting on it: the pinned key goes unused and forced encryption to an
external address turns itself off. Nothing reports this. carbonate used to do
it on every write of a contact it had just read back perfectly, which is the
worst shape a bug can have — correct from this side, silently degraded on the
other.

`categories` is the one field that must travel in the clear. Contact group
membership is the server's to maintain, so it cannot be encrypted: a
cleartext card is added when, and only when, the contact names categories,
and the create carries `Labels: 1` to tell the server to act on them. Without
either, a contact written with groups joins none.

### Calendar events

Each calendar has its own key, whose passphrase is encrypted to an address key.
An event is iCalendar split across parts, each with a signed and an encrypted
section:

- `SharedEvents` — the fields every attendee sees (DTSTART, DTEND, RRULE, …)
- `CalendarEvents` — organiser-only fields
- `AttendeesEvents` — attendee list
- `PersonalEvents` — per-user state such as alarms

Read: decrypt each part, reassemble into one VEVENT.
Write: decide which property belongs in which part, generate session keys, sign.
**Getting this split wrong corrupts data that the Proton web app then shows
incorrectly.** This is the highest-risk area in the project.

An event arrives in several encrypted pieces, each its own complete VCALENDAR.
A one-line all-day event from a real account looks like this:

| Part | Type | Contents |
|---|---|---|
| `SharedEvents[0]` | signed, cleartext | `UID`, `DTSTAMP`, `DTSTART;VALUE=DATE`, `SEQUENCE` |
| `SharedEvents[1]` | encrypted + signed | `SUMMARY` |
| `CalendarEvents[0]` | signed, cleartext | `STATUS` |

Reassembly merges the VEVENT bodies and drops the duplicated wrappers — `UID`
and `DTSTAMP` repeat in every part and must appear once, while `ATTENDEE` and
`EXDATE` legitimately repeat and must not be deduplicated.


## Sync

Proton exposes an event-loop endpoint returning deltas since a known event ID.
Poll roughly every 30s, patch only changed items into the cache, and bump the
DAV `ctag` / `sync-token` so clients fetch just the delta.

## What Proton actually does

Each of these cost a day or more to find, and none of them is written down
anywhere Proton publishes.

- **Key salts need a scope a refreshed session loses.** The bridge kept
  stopping with `403 ... Access token does not have sufficient scope` on
  `/core/v4/keys/salts`, while every other request on the same session
  continued to work — `/core/v4/users` answered normally a moment earlier.
  Proton evidently treats the salts as sensitive and withdraws the right to
  read them from a session that has only been refreshed, never
  re-authenticated.

  So the salts are not read on resume at all: the salted passphrase is derived
  once at login and kept with the session. The fallback remains for a session
  stored before this, and for the day a key is rotated and the old passphrase
  stops opening anything.

  The first two explanations tried — too many sessions, then a session too old
  — were both wrong. What settled it was noticing which call in the sequence
  had failed: the error came from the salts, and the call before it had
  succeeded.
- **The mailbox password is not always the login password.** In two-password
  mode they are separate, and reusing the login password fails much later — at
  the local key unlock, with an error that says nothing about a second
  password existing. `mailboxPasswordFor` decides this from `Auth.PasswordMode`
  rather than assuming. The fake test server hardcodes one-password mode, so
  the branch is covered by unit tests rather than end to end.

- **Logging in needs an anonymous session first.** Proton now answers
  `/auth/v4/info` with `401 Invalid access token` unless the request already
  belongs to a session — even though logging in is by definition
  unauthenticated. `POST /auth/v4/sessions` returns one; its UID and access
  token go on every manager-level request. go-proton-api does not do this
  itself, so `internal/proton/unauth.go` does. This is why v0.4.0 is unusable
  against production, and it is invisible until you try a real account: the
  fake test server predates the change.
- **`Keys.Unlock` used to report success on a wrong password**, skipping keys
  it could not open and returning a nil error. Current master returns "not able
  to unlock any key" instead. `unlock` handles both, and still checks
  `CountDecryptionEntities()`.
- **Refresh tokens rotate.** Proton discards the old token the moment it issues
  a new one, so `Resume` stores it before doing anything else that can fail,
  and again on every later refresh. Dropping a rotated token locks the user out
  until they log in again.

  `Resume` takes a `TokenStore` rather than a callback, and that is the whole
  point: a callback that does nothing compiles, runs, and leaves the stored
  session holding a dead token — a failure that surfaces much later as an
  account that appears broken. Three such callbacks were written during this
  project, one of them in code that shipped, before the shape was changed to
  one that cannot forget.
- **The app version: the product is checked, the number is not.** Tried
  against the live API, `linux-mail@0.0.1` and `linux-mail@99.99.99` are both
  accepted, so there is no minimum to keep up with. What is checked is the
  `<platform>-<product>` part: `carbonate@1.0.0` is refused with 2064
  ("platform and product must be separated"), `linux-calendar@5.0.0` with 5002,
  and `linux-bridge@3.0.0` with 8004, "operation not allowed".

  So carbonate cannot identify as what it is. `mail` is the one that works.
  Since late 2026 Proton also refuses it to free accounts: a new login, by
  password or through the browser, gets 422 with code 9200, "Unlock access by
  upgrading to any paid Proton Mail plan". Sessions created before that keep
  working.
- **The fake server serves TLS by default** with a self-signed certificate that
  go-proton-api refuses. Tests use `server.WithTLS(false)`.
- **Calendar names are not encrypted.** Almost everything in Proton Calendar
  is, so this surprises. The name lives in plaintext on the *member* record —
  `Calendars[].Members[].Name` — not on the calendar, because a shared calendar
  lets each participant name it for themselves. Pick the member whose email is
  one of yours.
- **Contacts have a bulk endpoint the library does not expose.**
  `/contacts/v4/contacts/export` returns the cards for a page of contacts; the
  listing carries the metadata but no cards, and go-proton-api's other call
  fetches one contact at a time. Reading an address book is two requests, not
  one per contact.

  Proton takes seconds for each page of the export, though, so an address book
  of a few hundred contacts takes half a minute or more. Once it has been read,
  only the contacts whose modify time moved are fetched, one by one, unless they
  are so many that the export takes fewer requests.

  **Saving a contact must not read the address book.** A client addresses a
  contact by the UID on its card, and Proton by an ID of its own, so carbonate
  remembers which is which and asks only for the index. An import saves the
  contacts one by one, several at a time, and got down to three a minute when
  each of them read all the others.
- **`GetAllCalendarEvents` cannot be used.** It pages at go-proton-api's
  library-wide `maxPageSize` of 150, which the calendar endpoint rejects with
  "Invalid page size parameter" (code 2021). `internal/calendar` pages by hand
  at 100.
- **A full-day event starts at midnight UTC.** Rendering that in the local zone
  shows a spurious time, and the wrong date west of Greenwich. Check `FullDay`
  before formatting.
- **`CARBONATE_DEBUG=1`** dumps full requests and responses. It is how the two
  findings above were diagnosed, and it prints access tokens, so keep it off
  by default. It also restores go-proton-api's own HTTP logging, which is
  otherwise silenced: resty narrates every failed request to stderr as it
  happens, and carbonate reports the same failures in its own words, so
  leaving both on turns one problem into three lines. The error still travels
  up either way — only the commentary goes. What silence does cost is resty's
  warning about a request that was retried and then succeeded, which nothing
  else reports because nothing went wrong.

- **Contacts are encrypted to the user key, not the address key.** Proton's own
  web app encrypts and signs a new contact with the account's user key and
  reads it back with that alone. carbonate used the primary address key, which
  fails outright rather than partially: "incorrect key", and the listing stops
  at the first such card, so one contact written elsewhere hid every other
  contact behind a 500.

  The reverse was worse and invisible from here. Everything carbonate wrote was
  something Proton could not open — its web app shows "The decryption of the
  encrypted content failed" and offers to discard the data — while carbonate
  read its own writes back perfectly, so every test from this side passed. It
  took looking at the account in Proton's client to see it.

  Reads therefore use a keyring holding both kinds and let OpenPGP pick by key
  id; writes use the user key. A contact that still cannot be decrypted is
  named in the log and skipped, because an error would leave the client with no
  address book at all.
- **go-webdav answers every PUT with 201 Created**, and marks the gap with a
  TODO of its own. A client is entitled to read that as a new resource having
  appeared. The backend is the only thing that knows which happened, so it says
  so through the request context and davcompat turns the reply into 204.

## Signing in through the browser

The window signs in the way Proton's own desktop apps and Drive CLI do, and
never handles the Proton password (`internal/proton/fork.go`):

1. `GET /auth/v4/sessions/forks`, unauthenticated, returns a `Selector` and a
   `UserCode`.
2. carbonate makes a 32-byte key and opens
   `https://account.proton.me/desktop/login?app=<app>&pv=3#payload=0:<UserCode>:<base64 key>:<client ID>`.
   The key is in the fragment, so it never reaches a server.
3. It polls `GET /auth/v4/sessions/forks/<Selector>`: 422 with code 2001 until
   the person has signed in, then UID, tokens, and a payload — AES-256-GCM,
   nonce first, tag last, `"fork"` as associated data — holding the *salted*
   key password.

The app and the client ID must match (the account page checks that the client
ID contains the app), and together they decide what the session may do. Tried
on 3 December 2026:

| App version | Client ID, app | Free account | Paid account |
|---|---|---|---|
| `linux-mail@1.0.0` | `linux-mail`, `mail` | refused, 9200 | calendar, contacts, mail — **no Drive** |
| `external-drive-carbonate@…` | `external-drive`, `drive` | Drive and contacts — **no calendar** (403, 9100 on members) | same |
| `external-calendar-…`, `external-mail-…` | — | 5002, no such client | — |

No third-party session gets calendar and Drive together, so carbonate keeps
two: `auth.json` for calendar and contacts, `drive.json` beside it for Drive.
Each records the app version it was created under (`Session.AppVersion`) and
refreshes under that same one; a session from before the field has none and
is read as `linux-mail`. A session from the browser carries no mailbox
password, so if its salted key password stops opening the keys — after a key
rotation — the only way back is to connect again.

## The write path

carbonate creates events by calling Proton's sync endpoint directly, since
go-proton-api has none. The property-split table below is read from
protoxide, which does not use go-proton-api at all — it carries its own hand-written `protonmail` client
inherited from hydroxide, so the missing endpoints were simply written. What
follows is read from [protoxide](https://github.com/mathewcsims/protoxide)
(MIT). carbonate reimplements the split against gopenpgp rather than copying
code, but the table itself is protoxide's work.

**Verified:** create, update and delete all round-trip against a live account
and show up correctly in the Proton web app. On update to another time, a
client sending `SEQUENCE:0` had it rewritten to `SEQUENCE:1`; without that
Proton refuses the edit.

Key packets are **reused on update**, not regenerated: re-keying an event on
every edit would churn the copy each attendee holds. A new key packet is only
sent when there is none to reuse.

One detail the read side makes obvious: **the signature covers the plaintext,
not the ciphertext.** Sign first, then encrypt, and send the ciphertext beside
a signature over what went into it.

### One endpoint for everything

`PUT /calendar/v1/{calendarID}/events/sync` takes a batch of entries and
handles create, update and delete through different entry shapes. There is no
separate POST or DELETE. Responses are per-entry, so a batch can partially
fail and the per-entry code is where the real reason lives.

**The two response shapes differ.** A create or update answers with one entry
in `Responses` carrying the stored event. A delete answers
`{"Code":1001,"Responses":[]}` — nothing per entry at all. Code **1001** is not
an error: it is what a batch endpoint reports at the top level, meaning the
real verdicts follow per entry. Treating it as a failure makes a successful
delete look broken, which is exactly what happened here.

Create versus update is decided by first fetching the event: API code **2061**
("not a valid ID") means it does not exist yet.

`GET /calendar/v1/{id}/bootstrap` returns keys, members and passphrase in a
single call — cheaper than the three separate requests carbonate currently
makes.

### Which property goes in which part

This is the table I expected to have to derive by experiment:

| Part | Card | Properties |
|---|---|---|
| Shared | signed | `uid` `dtstamp` `dtstart` `dtend` `recurrence-id` `rrule` `exdate` `organizer` `sequence` `x-pm-conference-id` |
| Shared | encrypted + signed | `uid` `dtstamp` `created` `description` `summary` `location` `x-pm-conference-url` |
| Calendar | signed | `uid` `dtstamp` `exdate` `status` `transp` |
| Calendar | encrypted + signed | `uid` `dtstamp` `comment` |
| Attendees | encrypted + signed | `uid` `dtstamp` `attendee` |

**The shared part is sent whole even when it is empty.** Proton's web client
renders both shared cards unconditionally and drops only the calendar and
attendee cards when they hold nothing — `toResult` against
`toResultOptimized` in `veventHelper.ts`. That difference is not cosmetic.
A bare invitation has nothing to put in the shared encrypted card, and
dropping it took the shared key packet with it; the guest list is encrypted
under exactly that key, so the event went to Proton with an attendee card
that nothing — the web app, another client, or carbonate on its own next
read — could ever open again.

### Recurring events and their exceptions

Proton stores an exception — one occurrence moved or edited — as a **separate
event with the same UID**, told apart by `RecurrenceID`. A client sends both in
one object (RFC 4791 §4.1), so both directions need converting.

The mistake that made this look impossible for a while: matching a write by UID
alone found the series, turned the exception into an update of it, and sent
`RECURRENCE-ID` on an event that also has an `RRULE`. Proton refuses that with
code 2011, "These properties are not supported" — a message about properties
for a problem about identity. Writes match on UID *and* recurrence.

On the way out, the components are grouped back into one resource. Serving them
separately would put two resources at one address, since the path is built from
the UID. The ETag covers every component, so editing one occurrence changes the
tag of the whole resource, and deleting the resource takes the exceptions with
it — an exception left behind is an occurrence of a series that no longer
exists.

`uid` and `dtstamp` repeat in every card — which is exactly what the live event
showed on the read side, and why reassembly has to collapse them.

Two rules that are not obvious from the table:

- **Unrecognised properties go into the shared encrypted card.** Encrypting
  what you do not understand is the safe default.
- **A card holding only `uid` and `dtstamp` is dropped entirely** rather than
  sent as an empty encrypted blob. This is why our live test event came back
  with no `AttendeesEvents` and a null `CalendarKeyPacket`.

### Times

Proton takes a time in UTC or in one of the time zones it knows, and answers
code 2001 to anything else. Two kinds are common in imported calendars, and are
rewritten first:

- **UTC under another name**, such as `TZID=Etc/UTC` ("Invalid timezone"),
  becomes plain UTC.
- **No time zone at all** ("Date-time must be localized") becomes the time zone
  of the account, from `GET /calendar/v1/user-settings`. Proton's web client
  does the same when it imports a file that names none.

A client that imports a calendar stops at the first event refused, so one of
these used to hold up all the others.

### Reminders

VALARM does not go into an ICS part at all. Alarms travel as a separate
`Notifications` field on the event, beside the encrypted cards, as
`{Type, Trigger}` — where `Type` is 0 for email and 1 for the device, and
`Trigger` is an offset from the event's start, such as `-PT15M`. Proton knows
only those two kinds, so an AUDIO alarm becomes a device notification.

**An offset is the only thing `Trigger` can hold.** RFC 5545 also allows an
alarm set for a fixed moment, and a client that sends one used to have it
stored verbatim — a reminder Proton's own apps cannot read. It is converted
against `DTSTART` first, to whole minutes, the way the web app converts it
(`absoluteToRelativeTrigger`). Whole weeks are written as days: Proton's
conversion emits a week and a day component together, which RFC 5545 does not
allow in one duration, and the offset is the same either way. An alarm whose
moment cannot be placed — an unparseable value, a `DTSTART` in a time zone
this machine does not have — is dropped, because a reminder at the wrong time
is worse than one the user can see is missing.

Two more are dropped, because Proton refuses the whole event over them: the
second of two alarms that are the same ("Duplicate alarm data", code 2001), and
one decades away ("Invalid alarm trigger", code 2003). The latter is what is
left of Apple's way of saying "no alert", an alarm in 1976, once another server
has rewritten it as an offset.

`Notifications` is **always sent, never omitted**. Leaving it out of an update
keeps whatever was there before, so removing the last reminder would appear to
work and change nothing.

Reading them back needs a field go-proton-api does not decode, so
`internal/calendar` fetches events itself and embeds go-proton-api's struct
rather than replacing it: the embedded fields still handle the parts and the
crypto, and `encoding/json` fills both from one response.

### Attendees

protoxide leaves this unimplemented, so the shape below is read from Proton's
own web client (`packages/shared/lib/calendar/formatData.ts` and
`attendees.ts`).

An attendee appears in two places at once:

- **`AttendeesEventContent`** — the `ATTENDEE` properties, encrypted under the
  *shared* session key so that everyone invited can read them, and signed.
- **`Attendees`** — a clear list of `{Token, Status}`. Proton tracks replies
  without ever learning who was invited.

The token is `SHA1(uid + canonicalEmail)`, hex-encoded, and is written back
into the event as an `X-PM-TOKEN` parameter. SHA-1 is Proton's choice of
identifier, not a security decision.

Both ends derive it from the same inputs, so the canonical form has to match
exactly, and lowercasing is not it. On Proton's own domains — `proton.me`,
`pm.me`, `protonmail.com`, `protonmail.ch` — a `+alias` goes, and so does
every dot, underscore and hyphen in the local part. On Google's, the alias
and the dots go. Everywhere else it is a plain lowercase. This is
`canonicalizeEmailByGuess` from the web client, guessing included: only
Proton's servers know which custom domains are theirs, and the web app asks
them. carbonate cannot, so a custom Proton domain is folded the default way
— which is what the web app does when it cannot ask either.

**A token already on the attendee is kept, never recomputed.** It is the only
name Proton has for that guest, the one it files their replies under, and the
address it was made from is not always recoverable from the address a client
writes down. The web client keeps an existing one for the same reason
(`getAttendeeHasToken`).

On the way back, the reply statuses are written onto the attendees before the
event is served. Proton records a reply in the clear `Attendees` list and
nowhere near the encrypted card, whose `PARTSTAT` stays at whatever the guest
was invited with. Reading the clear list only to count it meant a client was
shown an invitation nobody had answered — and sent that stale answer back on
the next edit, which Proton then filed as the guest's reply. Every answer to
a recurring meeting would be undone by the next change to it.

Status maps onto the same integers as iCalendar's PARTSTAT:

| `PARTSTAT` | Proton |
|---|---|
| `NEEDS-ACTION` | 0 |
| `TENTATIVE` | 1 |
| `DECLINED` | 2 |
| `ACCEPTED` | 3 |

Two more fields travel beside them, and unlike the pair above they are keyed
by address rather than by token — Proton has to know *who*, not merely that
somebody changed:

- **`AddedProtonAttendees`** — `{Email, AddressKeyPacket}`, the shared session
  key wrapped to a guest's own address key. Being on the list is not enough to
  read the event: the parts a guest is meant to see are encrypted under that
  session key, and this is the only thing that hands them a copy. Sent only for
  guests newly added, since re-wrapping the key for someone who already holds
  it buys nothing. Whether a guest is new is read from the tokens Proton keeps
  in the clear, so it costs no decryption to know.
- **`RemovedAttendeeAddresses`** — the addresses dropped since the stored
  version. This one *does* cost a decryption: the clear list holds only tokens,
  which are hashes, so the stored guest list has to be read back to find out
  who is leaving. Failing that is not worth refusing a write over, so it
  degrades to telling nobody.

A guest outside Proton gets no key packet — there is no key of theirs to wrap
one to. An address Proton will not answer for is reported on stderr and
skipped, leaving the guest recorded but unable to open the event. Nor does the
organiser get one: clients routinely list them among the attendees, and they
already open the event through the calendar key.

The one case where every guest is re-keyed is an event that had no stored
shared key packet to reuse, so the write minted a fresh one. The packets guests
already hold then open nothing, and handing them only to the newly invited
would quietly lock out everyone who was already there.

### Telling the guests

An invitation at Proton is mail. The event in the calendar is invisible to
anyone who does not already know it is there, so without this a guest is
recorded, handed a key, and never told.

No SMTP is involved, and the Bridge's SMTP listener is not the relevant
precedent — that is an *inbound* interface, how a mail client hands mail to the
Bridge. Proton's own clients send through the Mail API, and so does carbonate:
`CreateDraft`, then `UploadAttachment` for the iTIP part, then `SendDraft`.

The iTIP message is a `METHOD:REQUEST` VCALENDAR carried as a `text/calendar`
attachment, not as a MIME part in the body. That is forced rather than chosen:
go-proton-api's MIME package path supports only PGP/MIME and clear recipients,
so a multipart body cannot reach a Proton guest at all. Attachments can.

Each guest's copy is protected according to who they are, and the two go in
separate packages:

| Guest | Scheme | Why |
|---|---|---|
| On Proton | `InternalScheme`, encrypted to their address key | We have their key, from the same lookup that shares the event's session key. |
| Anyone else | `ClearScheme` | No key of theirs, and no way to agree one. |

They are separate packages because a clear recipient publishes the body's
session key, and there is no reason to hand that to Proton for guests who did
not need it.

`X-PM-TOKEN` is stripped on the way out. It is how Proton tracks a reply
without learning who was invited, and naming our storage in a guest's mail
client serves nobody.

**Only what a guest can see is announced.** A CalDAV client re-PUTs an
unchanged event as a matter of course, and mailing everyone each time would be
a nuisance. So the event is compared with the one Proton holds, as Proton's web
client does:

| The write | Who is mailed |
|---|---|
| A guest added | That guest gets a REQUEST |
| A guest dropped | That guest gets a CANCEL |
| Another time, rule, title, place or description, or an occurrence skipped | Every guest who stays gets a REQUEST |
| The event deleted | Every guest gets a CANCEL |
| A reminder, a colour, or nothing at all | Nobody |

Another time or rule also sets the answers back to unanswered, because they
were about the old one. Anything else keeps the answers Proton has rather than
the ones the client sends, which may be older.

Nobody is mailed about a meeting that is over, nor when it is deleted from one
calendar and still in another: that is how a client moves it.

Sending happens after the write lands, and a failure is reported rather than
returned: the event is saved by then, and telling a client its PUT failed would
have it retry and write again.

`CARBONATE_NO_INVITATIONS=1` turns the mail off. It is a side effect a CalDAV
client never asked for, reaching people who are not the user.

A cancellation is written in UTC and without the rule. A client defines the
time zones an event names when it saves one, and Proton does not keep them.

### Three ways Proton rejects a write

Most of these are comments in protoxide's source, meaning someone lost an
afternoon to them:

1. **`SEQUENCE` must increase when the start, the end or the rule changes**, or
   Proton refuses the edit with code **2000**. Clients do not reliably bump it,
   so the bridge has to force `old + 1`. It must *not* increase for anything
   else: a guest's answer names the `SEQUENCE` they were sent, and Proton
   ignores one that is older than the event's. An exception may not have a
   lower one than its series either, with code **2001**. The stored value is
   readable without the calendar key, since Proton keeps `SEQUENCE` in the
   signed — and therefore cleartext — shared card.
2. **`SEQUENCE` must be emitted bare** — `SEQUENCE:0`. Encoding it as
   `SEQUENCE;VALUE=TEXT:0`, which go-ical's `SetText` does, earns a 500.
3. **Sign with the member's own address key.** Defaulting to the first key in
   the keyring fails on accounts with several addresses, with code **2001**,
   "Provide data signed using the address key".
4. **Attendees require an organiser.** An event with `ATTENDEE` and no
   `ORGANIZER` is refused with "Shared event has attendees but does not have an
   organizer". Clients do not always send one, so carbonate fills in the
   calendar member's own address — we are writing to our own calendar, so we
   are the organiser.

## Still hard

Login, silent token refresh and mailing invitations were the three this project
set out to solve, and all three are done. What remains:

1. **Recurrence exceptions and attendees.** The usual calendar edge cases, made
   worse by the encrypted split above. Handled, but the area where a new bug is
   most likely.
2. **Cold start.** The first full fetch and decrypt takes minutes for thousands
   of events. The cache makes it a one-off, not a non-issue.
3. **Signature verification.** protoxide leaves two upstream cryptographic
   checks disabled, so some old or imported events are served with an
   unverified signature. Understand why before copying that decision.

   There is a second half to this. carbonate verifies against our own address
   keyring, so anything written by another member of a shared calendar is
   flagged unverified for want of a key rather than for any fault — on a
   shared calendar that is most of it. Proton verifies against the public
   keys of the card's `Author`, which it looks up. Doing the same would turn
   the flag from "not ours" into something that means what it says.

4. **We sign as text where Proton signs binary.** `signPart` in the web
   client signs `binaryData`; gopenpgp's `NewPlainMessageFromString` makes a
   text-mode signature. Proton accepts ours, but through
   `getNeedsLegacyVerification` — a path it labels legacy and keeps for old
   clients. It works today and is not ours to rely on forever.

5. **Cancelled occurrences.** Proton has a `CancelledOccurrenceContent` part
   for an occurrence of a series that has been called off. carbonate neither
   writes nor reads it.
