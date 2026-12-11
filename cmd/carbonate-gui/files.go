//go:build gtk

package main

import (
	"errors"
	"net/url"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/core/glib"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"

	"github.com/develonrails/carbonate/internal/places"
	"github.com/develonrails/carbonate/internal/server"
)

// placeDrive puts Proton Drive in the sidebar of GNOME Files under its own
// name, or takes it out, and returns the bookmark now in place — empty once
// removed. GNOME Online Accounts would show Drive as the account's address; a
// bookmark can be called Proton Drive.
//
// The bookmark signs in as server.FilesUser, whose password opens files and
// nothing else, and that password goes where GNOME Files looks for it, so
// opening the bookmark asks for nothing. Not the bridge password: GVfs hands
// a stored password to anything that asks it to mount the address, and the
// bridge password opens the calendars too, and the stored sessions.
//
// previous is the bookmark carbonate added before, if any: it is replaced,
// so a change of address or account leaves no dead one behind.
//
// keepPassword leaves the password alone when the bookmark goes: with the
// cloud entry in the sidebar, the password is the entry's, for the mount
// behind it (sidebar.go), and only it stores and forgets it.
func placeDrive(on bool, previous, user, addr, password string, keepPassword bool) (string, error) {
	if !on {
		if previous == "" {
			return "", nil
		}

		errs := []error{places.RemoveBookmark(previous)}
		if oldUser, oldAddr, ok := parseBookmark(previous); ok && !keepPassword {
			errs = append(errs, places.ForgetPassword(oldUser, oldAddr))
		}

		// Half a removal is still something in place — the bookmark, or the
		// password behind it. Keep the record, so the next attempt knows
		// what to finish; dropping it would strand both for good.
		if err := errors.Join(errs...); err != nil {
			return previous, err
		}

		return "", nil
	}

	if user == "" || password == "" {
		return previous, errors.New("connect Drive first")
	}

	uri := places.URI(user, addr)

	if err := places.AddBookmark(uri, previous); err != nil {
		return previous, err
	}

	if previous != "" && previous != uri {
		if oldUser, oldAddr, ok := parseBookmark(previous); ok {
			_ = places.ForgetPassword(oldUser, oldAddr)
		}
	}

	if err := places.StorePassword(user, addr, password); err != nil {
		return uri, err
	}

	return uri, nil
}

// applyShowInFiles does placeDrive in the background — the keyring may ask
// to be unlocked first — and records the result once it is done. Called on
// GTK's thread, which alone touches the preferences.
//
// on is whether the person wants Drive in the sidebar. The bookmark is only
// there while Drive is also served: with Serve to Files off it would open an
// empty folder, so it is taken out, and put back when Drive is served again —
// the wish itself is kept either way.
//
// done, if given, hears whether the wish stands afterwards — which, after a
// failure, is not what was asked for.
func (u *ui) applyShowInFiles(on, announce bool, done func(shown bool)) {
	// With the cloud entry in Files' sidebar (sidebar.go), the bookmark
	// would show Drive twice; it is only the fallback for when the entry
	// cannot be offered.
	place := on && !u.prefs.FilesOff && u.sidebar == nil
	previous := u.prefs.FilesBookmark
	user, addr, password := server.FilesUser, u.prefs.listenOn(), ""
	if bridgePassword := u.bridge.currentPassword(); bridgePassword != "" && u.bridge.driveAccount() != "" {
		password = server.FilesPassword(bridgePassword)
	}

	go func() {
		uri, err := placeDrive(place, previous, user, addr, password, u.sidebar != nil)

		glib.IdleAdd(func() {
			// What the person asked for, and what is left in place, are
			// kept apart. Off stays off even when the keyring would not let
			// go of the password; the bookmark record stays, so the next
			// start finishes the removal instead of putting it back.
			u.prefs.ShowInFiles = on && (uri != "" || !place)
			u.prefs.FilesBookmark = uri
			_ = u.prefs.save()

			if done != nil {
				done(u.prefs.ShowInFiles)
			}

			u.sidebar.update()

			if err != nil {
				u.fail("Could not change "+places.Label+" in Files", err)

				return
			}

			if place && announce {
				u.say(places.Label + " is in the sidebar of Files.")
			}
		})
	}()
}

// parseBookmark recovers the account and address a bookmark was made for.
func parseBookmark(uri string) (user, addr string, ok bool) {
	parsed, err := url.Parse(uri)
	if err != nil || parsed.User == nil {
		return "", "", false
	}

	return parsed.User.Username(), parsed.Host, true
}

// driveGroup is Drive on the main page, there while Drive is connected: a
// switch to serve it to Files, like the bridge's, and the way to its own
// settings.
func (u *ui) driveGroup() *adw.PreferencesGroup {
	group := adw.NewPreferencesGroup()
	group.SetTitle("Drive")

	serve := adw.NewSwitchRow()
	u.serveSwitch = serve
	serve.SetTitle("Serve to Files")
	serve.SetSubtitle("Stopped")
	group.Add(serve)

	// The switch says what is true, as the bridge's does: on while Drive is
	// served or about to be, off once it stops — for whatever reason; the
	// Drive row above says which. syncing keeps those moves from being taken
	// as clicks.
	syncing := false
	setServe := func(on bool, status string) {
		syncing = true
		serve.SetActive(on)
		syncing = false
		serve.SetSubtitle(status)
	}

	u.renderFiles = func() {
		switch state := u.bridge.filesState(); {
		case state.serving:
			setServe(true, "Running on "+u.prefs.listenOn())
		case state.starting || state.due:
			setServe(true, "Starting…")
		default:
			setServe(false, "Stopped")
		}

		u.sidebar.update()
	}
	u.renderFiles()

	serve.ConnectAfter("notify::active", func() {
		if syncing {
			return
		}

		on := serve.Active()
		u.prefs.FilesOff = !on
		_ = u.prefs.save()

		// The bookmark follows: out while Drive is not served, back when
		// it is, if it is wanted at all.
		if u.prefs.ShowInFiles || u.prefs.FilesBookmark != "" {
			u.applyShowInFiles(u.prefs.ShowInFiles, false, nil)
		}

		serve.SetSensitive(false)
		if on {
			serve.SetSubtitle("Starting…")
		} else {
			serve.SetSubtitle("Stopping…")
		}

		go func() {
			u.bridge.serveFiles(on)

			glib.IdleAdd(func() {
				serve.SetSensitive(true)

				// Files are served through the same server as calendar and
				// contacts: switched on with it stopped, it starts — for
				// files only, leaving calendar and contacts as they were.
				if on && !u.bridge.running() && u.startBridge != nil {
					u.startBridge()
					serve.SetSubtitle("Starting…")

					return
				}

				// Switched off with nothing else needing the server, it
				// stops.
				if !on && u.stopIfUnwanted != nil {
					u.stopIfUnwanted()
				}

				u.renderFiles()
			})
		}()
	})

	row := adw.NewActionRow()
	row.SetTitle("Drive settings")
	row.SetSubtitle("How Proton Drive shows up in Files")
	row.SetActivatable(true)
	row.AddSuffix(gtk.NewImageFromIconName("go-next-symbolic"))
	row.ConnectActivated(func() { u.pages.Push(u.driveSettingsPage()) })
	group.Add(row)

	return group
}

// driveSettingsPage is built afresh on each visit, so it shows what is true
// now rather than when the main page was made.
func (u *ui) driveSettingsPage() *adw.NavigationPage {
	prefs := adw.NewPreferencesPage()

	files := adw.NewPreferencesGroup()
	files.SetTitle("In Files")
	files.SetDescription("What you delete goes to Drive's trash, from where Proton's apps can restore it.")

	show := adw.NewSwitchRow()
	show.SetTitle("Show in the sidebar")
	if u.sidebar != nil {
		show.SetSubtitle("In the cloud section, with what Drive is doing, while Drive is served")
	} else {
		show.SetSubtitle("As " + places.Label + " while Drive is served, opened without asking for a password")
	}
	show.SetActive(u.prefs.ShowInFiles)
	files.Add(show)

	// The switch follows the outcome, not the click: if the keyring or the
	// bookmarks refuse, it goes back. syncing keeps that move from being
	// taken as another click.
	syncing := false
	show.ConnectAfter("notify::active", func() {
		if syncing {
			return
		}

		show.SetSensitive(false)

		u.applyShowInFiles(show.Active(), true, func(shown bool) {
			show.SetSensitive(true)

			if shown != show.Active() {
				syncing = true
				show.SetActive(shown)
				syncing = false
			}
		})
	})

	prefs.Add(files)

	return u.page("Drive settings", scrolled(prefs))
}
