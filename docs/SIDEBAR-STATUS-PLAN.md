# Plan: Proton Drive with a status in the Files sidebar

Status: **built**, see "Where it stands". Written 7 December 2026.

## Where it stands (7 December 2026)

Built as planned, after a spike that passed: the entry showed in Files, opened
Drive, and its menu worked.

- `internal/cloudprovider`: the D-Bus side with godbus, tested against a
  private `dbus-daemon` (skipped where there is none).
- `cmd/carbonate-gui/sidebar.go`: exports the provider at start, mounts Drive
  while it is served, sets the status, mounts again when the mount goes, and
  unmounts at shutdown — waiting up to 3 s for GVfs, since the process ends
  right after.
- `drive.FS` counts changes in flight; the entry shows syncing once they have
  taken 600 ms, so a rename does not flicker.
- Show in the sidebar places the entry; the bookmark only when the entry
  cannot be offered (no session bus, name taken).
- `flatpak build-export` keeps the `[org.freedesktop.CloudProviders]` group
  (it adds an `Exec` key to it, which the collector ignores).

## Review (11 December 2026)

One reviewer on security, one on efficiency, over everything since the Drive
write path (#40–#47). Nothing new adds steady requests to Proton: GVfs does no
keep-alives on the mount, and the helper's idle pause holds. Fixed, each
checked live in Devel:

- **The files-only password outlived the entry.** With the cloud entry, no
  path forgot it: switched off, disconnected or after an address change it
  stayed in the keyring, where GVfs hands it to anything that mounts the
  address. The entry now owns it: stored before mounting, forgotten when
  Drive is not wanted, the address moves, or carbonate quits — and a leftover
  from a crash is swept at the next start. Removing the old bookmark leaves
  it alone.
- **Keyring work ran on GTK's thread**, freezing the window behind a keyring
  prompt for up to two minutes; it now runs one job at a time off it.
- **A mount loop** where GVfs gives no FUSE path (no `gvfs-fuse`): every
  update mounted again, hundreds of times a second. A mount that fails, or
  gives no path, now waits for a real change before trying again.
- **"Already mounted" was matched on English text**; GVfs translates it. Now
  by error code.
- **A mount finishing after the address or the wish changed** was left
  behind; it is taken away. Quitting waits for a mount on its way too.
- **The menu's actions ran for anyone on the session bus, also while
  hidden**; they are off while the entry is hidden, Drive Settings only opens
  from the main page, and a burst of Open on the Web opens one tab.
- **The status flapped once per file** during a copy of many — and each
  change was two signals, each rebuilding Files' sidebar. Now one timer at a
  time, syncing held 2 s after the last change, one PropertiesChanged per
  change: 15 files through GVfs gave one syncing, one up to date.
- **Malformed flag data** from Proton could block uploads for an hour; it now
  counts as off.

`--talk-name=org.gtk.vfs.*` is near-host access (other mounts, `trash://`,
`recent://`); the manifests say so plainly.

## Goal

Proton Drive as an entry in the sidebar of GNOME Files, in its cloud section,
the way the Nextcloud client shows up: with a status icon while files are
being uploaded or when something is wrong, a tooltip that says what is going
on, and a short menu on right-click. Account-level status, not per file.

This is not a sync folder. Drive stays a network location; see "What this is
not".

## What was found (verified on this machine: Fedora 45, Files 51.1, libcloudproviders 0.4.1)

**The mechanism is libcloudproviders**, which Files links against
(`ldd /usr/bin/nautilus`). A cloud client exposes itself on the session bus;
Files collects every provider it finds and shows one sidebar row per account.

**Registration through the `.desktop` file.** Since 0.3.3 the collector reads
`applications/*.desktop` in every data dir (and the older `cloud-providers/`
key files). The upstream docs call this way "compatible with containerization"
— i.e. it works from a Flatpak, whose `.desktop` file is exported:

```ini
[Desktop Entry]
...
Implements=org.freedesktop.CloudProviders;

[org.freedesktop.CloudProviders]
BusName=io.github.develonrails.Carbonate.CloudProviders
ObjectPath=/io/github/develonrails/Carbonate/CloudProviders
```

The user Flatpak exports (`~/.local/share/flatpak/exports/share`) are first in
`XDG_DATA_DIRS` here, so Files sees them.

**The D-Bus side** (from the 0.4.1 sources):

- An `org.freedesktop.DBus.ObjectManager` at `ObjectPath`; the provider
  object has `org.freedesktop.CloudProviders.Provider` (`Name s`), each
  account a child object with `org.freedesktop.CloudProviders.Account`:
  `Name s`, `Path s`, `Icon s` (a `GIcon` string, e.g. a themed icon name),
  `Status i` (0 invalid, 1 idle, 2 syncing, 3 error), `StatusDetails s`.
  Changes go out as `PropertiesChanged`.
- The right-click menu is a `GMenuModel` exported with GTK's own protocol —
  `org.gtk.Menus` and `org.gtk.Actions` — at the account's object path, on
  the connection that owns `BusName`. Files inserts the action group under
  the prefix `cloudprovider.`, so menu items name actions as
  `cloudprovider.<name>`.

**What Files 51 does with it** (`nautilus-sidebar.c`, `nautilus-sidebar-row.c`):

- A row is shown only with a name, an icon, a status other than invalid, and
  a `Path`.
- Status **idle shows no icon at all** — there is no tick. Syncing shows
  `emblem-synchronizing-symbolic`, error `dialog-warning-symbolic`. The
  tooltip is `StatusDetails`.
- Clicking opens `"file://" + Path`. **`Path` must be a local path.**

**Drive is not a local path, but its GVfs FUSE path is.** With the Drive
mounted, `/run/user/1000/gvfs/dav:host=127.0.0.1,port=8080,ssl=false,user=proton-drive`
exists, and GIO maps `file://` on it straight back to
`dav://proton-drive@127.0.0.1:8080/` (checked with `gio info`). Unmounted, the
path does not exist and the row would open an error. So **carbonate has to
keep the Drive mounted** while it is served.

**Mounting from inside the Flatpak works only with
`--talk-name=org.gtk.vfs.*`.** Without it GIO answers "volume doesn't
implement mount"; with it, `gio mount` from the sandbox mounts the Drive,
taking the files-only password from the keyring entry carbonate already
stores — no prompt.

**Per-file status is coming upstream, not yet usable.** libcloudproviders'
development branch (0.5, unreleased) adds `org.freedesktop.CloudProviders.FileInfo`
with per-file states (synced, syncing, not synced, online only, error). Once
released and used by Files, it would give per-file ticks without a Files
extension — relevant for a sync folder later, not for this plan.

## Design

**Where.** In `carbonate-gui`: it owns the window, the Serve to Files state and
the actions the menu offers. A new package, `internal/cloudprovider`, holds the
D-Bus side with no GTK in it, so it can be tested on its own.

**D-Bus, with godbus** (already a dependency through `internal/places`), on a
connection of its own owning `io.github.develonrails.Carbonate.CloudProviders`
— a Flatpak app may own names under its own ID without a permission. On that
connection: the ObjectManager, the two property interfaces, and a fixed
`org.gtk.Menus` / `org.gtk.Actions` pair (a handful of methods each).
Account object: `…/CloudProviders/drive`. The Devel build uses its own ID, so
both can run side by side.

Considered and set aside: exporting through GIO on the application's own
connection (gotk4 can export the menu, but not easily an ObjectManager with
custom properties), and linking libcloudproviders' C exporter through cgo
(another C dependency to build in the Flatpak, for ~400 lines of Go).

**The mount.** While Drive is served, carbonate mounts
`dav://proton-drive@<address>/` through GIO and watches for it going away
(the user unmounting it, GVfs restarting), mounting again when it does. It
unmounts when Drive stops being served, is disconnected, or carbonate quits.
Until the mount is there, the account is not shown (status invalid).

**Status**, from what carbonate already knows — no extra requests to Proton:

| State | Status | StatusDetails |
|---|---|---|
| Drive served, nothing in flight | idle | "Up to date" |
| uploads, moves, copies or deletes in flight | syncing | "Uploading 3 files…" |
| helper failed, signed out, Proton unreachable | error | the same words as the Drive row in the window |
| Serve to Files off, or Drive not connected | invalid (row hidden) | — |

`drive.FS` counts changes in flight and reports when the count goes from
zero and back to it; `PropertiesChanged` goes out only on a change of state,
not per file.

**Menu:** Open Proton Drive on the web · Carbonate settings… · Stop serving
Drive.

**The bookmark.** With the cloud row there, the Proton Drive bookmark would be
a second entry for the same thing. Proposed: **Show in the sidebar** places
the cloud row instead of the bookmark; the bookmark stays only as the
fallback for a file manager without libcloudproviders. (Decision for the
owner.)

**Packaging.** The `.desktop` file gains `Implements` and the group; the Devel
manifest rewrites both to its own ID. finish-args gain
`--talk-name=org.gtk.vfs.*`.

## Costs and risks

- **The permission.** `org.gtk.vfs.*` lets carbonate talk to GVfs — and so to
  every GVfs mount of the user, not only its own (SMB, SFTP, …). It is common
  for apps that mount things, but it widens what carbonate could reach. To
  check: what Flathub's linter says about it.
- **The mount is a moving part.** It can be unmounted under carbonate, and
  GVfs keeps it alive only as long as its daemon does.
- **Not verified yet:** that `flatpak build-export` keeps the extra group in
  the exported `.desktop` file — the spike checks this first.
- **No ticks.** Idle shows nothing in Files 51; the value is seeing uploads in
  progress and errors at a glance, and the menu.

## Steps

1. **Spike, half a day, Devel only:** the `.desktop` group, a godbus exporter
   with one fixed account pointing at the FUSE path, the Drive mounted by
   hand. Pass: the row appears in Files' cloud section, opens Drive, and its
   icon follows a status flipped by hand. Also checks the exported
   `.desktop` file and Flathub's linter.
2. `internal/cloudprovider`: ObjectManager, properties, menus and actions,
   tested against a private `dbus-daemon`.
3. The mount manager, with remount on loss.
4. Status from `drive.FS` and the helper's problems.
5. The menu's actions; the bookmark decision; docs.
6. Live test in Devel on the test account: row, opening, the icon during a
   20 MB upload, the warning when the helper is stopped, remount after a
   manual unmount.

Estimate: two to three days after a successful spike.

## What this is not

Not a sync folder, and not per-file ticks. Drive stays a network location,
always current and never stored on the computer. A sync folder — a local
copy that works offline, with a status per file — is a separate product with
its own plan, and could later use libcloudproviders 0.5's `FileInfo` for the
ticks.
