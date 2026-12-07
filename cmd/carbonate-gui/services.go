//go:build gtk

package main

import (
	"context"
	"errors"
	"strings"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/core/glib"
	"github.com/diamondburned/gotk4/pkg/gio/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"

	"github.com/develonrails/carbonate/internal/proton"
)

// thirdParty is the sentence Proton's guidelines ask for wherever a
// third-party app has people sign in.
const thirdParty = "This is a third-party application not officially supported by Proton."

// serviceRow is one thing carbonate can connect to — calendar and contacts,
// or Drive — with its own Connect button and its own state. The two are
// separate sessions at Proton, so one can be connected, broken or waiting
// while the other carries on.
type serviceRow struct {
	u       *ui
	service proton.Service
	row     *adw.ActionRow
	suffix  *gtk.Box
	cancel  context.CancelFunc

	// copied is set when the sign-in link went to the clipboard. The link
	// carries the key the session comes back encrypted to; once signed in,
	// or given up, it is taken off again.
	copied bool
}

func (s *serviceRow) title() string {
	if s.service == proton.Drive {
		return "Drive"
	}

	return "Calendar & Contacts"
}

func (s *serviceRow) blurb() string {
	if s.service == proton.Drive {
		return "Your Proton Drive in Files, through GNOME Online Accounts. Read-only for now."
	}

	return "For GNOME Calendar, Contacts, Thunderbird and more. Requires a paid Proton Mail plan."
}

func (s *serviceRow) icon() string {
	if s.service == proton.Drive {
		return "folder-remote-symbolic"
	}

	return "x-office-calendar-symbolic"
}

// heroGroup introduces the app at the top of the main page: what it is, in
// one line, under its own icon.
func (u *ui) heroGroup() *adw.PreferencesGroup {
	icon := gtk.NewImageFromIconName(appID)
	icon.SetPixelSize(96)
	icon.AddCSSClass("hero-icon")
	icon.AddCSSClass("icon-dropshadow")

	title := gtk.NewLabel("Carbonate")
	title.AddCSSClass("title-1")

	tagline := gtk.NewLabel("Your Proton calendars, contacts and files, in the apps you already use.")
	tagline.AddCSSClass("hero-tagline")
	tagline.AddCSSClass("dim-label")
	tagline.SetWrap(true)
	tagline.SetJustify(gtk.JustifyCenter)

	box := gtk.NewBox(gtk.OrientationVertical, 0)
	box.SetHAlign(gtk.AlignCenter)
	box.Append(icon)
	box.Append(title)
	box.Append(tagline)

	group := adw.NewPreferencesGroup()
	group.Add(box)

	return group
}

// footnoteGroup carries the sentence Proton requires, and the reassurance
// that goes with it, small and out of the way at the bottom.
func (u *ui) footnoteGroup() *adw.PreferencesGroup {
	note := gtk.NewLabel(thirdParty + " You sign in on Proton's own website — Carbonate never sees your Proton password.")
	note.AddCSSClass("caption")
	note.AddCSSClass("dim-label")
	note.AddCSSClass("footnote")
	note.SetWrap(true)
	note.SetJustify(gtk.JustifyCenter)

	group := adw.NewPreferencesGroup()
	group.Add(note)

	return group
}

// servicesGroup is the top of the main page: what is connected, and the way
// to connect what is not.
func (u *ui) servicesGroup() *adw.PreferencesGroup {
	group := adw.NewPreferencesGroup()
	group.SetTitle("Proton")

	u.services = map[proton.Service]*serviceRow{}

	for _, service := range []proton.Service{proton.CalendarContacts, proton.Drive} {
		s := &serviceRow{u: u, service: service, row: adw.NewActionRow(), suffix: gtk.NewBox(gtk.OrientationHorizontal, 6)}

		// Titles and subtitles are plain text: "&" and error messages from
		// Proton are not markup.
		s.row.SetUseMarkup(false)
		s.row.SetTitle(s.title())

		badge := gtk.NewImageFromIconName(s.icon())
		badge.SetPixelSize(20)
		badge.AddCSSClass("service-badge")
		badge.SetVAlign(gtk.AlignCenter)
		s.row.AddPrefix(badge)
		s.suffix.SetVAlign(gtk.AlignCenter)
		s.row.AddSuffix(s.suffix)

		u.services[service] = s
		group.Add(s.row)

		s.render("")
	}

	return group
}

// connected says whether this service is working right now.
func (s *serviceRow) connected() (bool, string) {
	if s.service == proton.Drive {
		account := s.u.bridge.driveAccount()

		return account != "", account
	}

	return s.u.bridge.connected(), s.u.bridge.account()
}

func (s *serviceRow) clear() {
	for child := s.suffix.FirstChild(); child != nil; child = s.suffix.FirstChild() {
		s.suffix.Remove(child)
	}
}

// render shows the row at rest. A problem replaces the description and puts
// Connect back, which is the way out of every one of them.
func (s *serviceRow) render(problem string) {
	s.clear()

	if ok, account := s.connected(); ok && problem == "" {
		s.row.SetSubtitle("Connected as " + account)
		s.suffix.Append(s.menu())

		return
	}

	if problem != "" {
		s.row.SetSubtitle(problem)

		warning := gtk.NewImageFromIconName("dialog-warning-symbolic")
		warning.AddCSSClass("warning")
		warning.SetTooltipText(problem)
		s.suffix.Append(warning)
	} else {
		s.row.SetSubtitle(s.blurb())
	}

	connect := gtk.NewButtonWithLabel("Connect")
	connect.AddCSSClass("suggested-action")
	connect.SetVAlign(gtk.AlignCenter)
	connect.ConnectClicked(s.connect)
	s.suffix.Append(connect)
}

// waiting shows that the browser is open and carbonate is listening for the
// result. The link can be copied, to sign in on another device.
func (s *serviceRow) waiting(link string) {
	s.clear()

	s.row.SetSubtitle("Waiting for your browser…")

	spinner := adw.NewSpinner()
	s.suffix.Append(spinner)

	copyLink := gtk.NewButtonFromIconName("edit-copy-symbolic")
	copyLink.AddCSSClass("flat")
	copyLink.SetTooltipText("Copy the sign-in link, to open it on another device")
	copyLink.SetSensitive(link != "")
	copyLink.ConnectClicked(func() {
		s.u.window.Clipboard().SetText(link)
		s.copied = true
		s.u.say("Sign-in link copied. It works once, for the next ten minutes.")
	})
	s.suffix.Append(copyLink)

	cancel := gtk.NewButtonWithLabel("Cancel")
	cancel.ConnectClicked(func() {
		if s.cancel != nil {
			s.cancel()
		}
	})
	s.suffix.Append(cancel)
}

func (s *serviceRow) connect() {
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel

	s.waiting("")

	go func() {
		fresh, err := s.u.bridge.connectService(ctx, s.service, func(link string) {
			glib.IdleAdd(func() {
				s.waiting(link)
				s.u.openLink(link)
			})
		})

		glib.IdleAdd(func() {
			s.cancel = nil
			cancel()

			// Only if the clipboard is still ours: whatever the person copied
			// since is theirs, and stays.
			if s.copied {
				s.copied = false

				if clipboard := s.u.window.Clipboard(); clipboard.IsLocal() {
					clipboard.SetText("")
				}
			}

			switch {
			case err != nil && ctx.Err() != nil:
				s.render("")

				return
			case err != nil:
				s.render(friendly(err))

				return
			}

			password := s.u.bridge.currentPassword()
			if fresh {
				s.u.remember(password)
			}

			s.u.bridgePassword.SetSubtitle(password)
			s.render("")
			s.u.refreshBridge(true)

			// Connecting Drive is asking to see it: it goes in the sidebar as
			// Proton Drive straight away, and the menu takes it out again.
			if s.service == proton.Drive {
				s.u.applyShowInFiles(true, true, nil)
			}
		})
	}()
}

// menu holds what a connected service can do, which is only to stop.
func (s *serviceRow) menu() *gtk.MenuButton {
	disconnect := gtk.NewButtonWithLabel("Disconnect…")
	disconnect.AddCSSClass("flat")

	box := gtk.NewBox(gtk.OrientationVertical, 0)
	box.Append(disconnect)

	popover := gtk.NewPopover()
	popover.SetChild(box)

	button := gtk.NewMenuButton()
	button.SetIconName("view-more-symbolic")
	button.AddCSSClass("flat")
	button.SetTooltipText("More")
	button.SetPopover(popover)

	disconnect.ConnectClicked(func() {
		popover.Popdown()
		s.confirmDisconnect()
	})

	return button
}

func (s *serviceRow) confirmDisconnect() {
	body := "Proton Drive will no longer appear in Files. You can connect it again at any time."
	if s.service == proton.CalendarContacts {
		body = "Carbonate stops serving, and your calendar and contacts apps stop syncing until you connect again. The bridge password stays the same, so they need no changes then."
	}

	dialog := adw.NewAlertDialog("Disconnect "+s.title()+"?", body+"\n\nThis also signs Carbonate out of this service at Proton.")
	dialog.AddResponse("cancel", "Cancel")
	dialog.AddResponse("disconnect", "Disconnect")
	dialog.SetResponseAppearance("disconnect", adw.ResponseDestructive)
	dialog.SetDefaultResponse("cancel")
	dialog.SetCloseResponse("cancel")

	dialog.ConnectResponse(func(response string) {
		if response != "disconnect" {
			return
		}

		// A bookmark to a Drive that is gone would open an empty folder.
		if s.service == proton.Drive && s.u.prefs.ShowInFiles {
			s.u.applyShowInFiles(false, false, nil)
		}

		go func() {
			err := s.u.bridge.disconnect(context.Background(), s.service)

			glib.IdleAdd(func() {
				if err != nil {
					s.render("Could not forget this connection: " + err.Error())

					return
				}

				s.render("")

				// Disconnecting the calendar stopped the bridge; Drive, if
				// still connected, is served again on its own.
				s.u.refreshBridge(s.service == proton.CalendarContacts)
			})
		}()
	})

	dialog.Present(s.u.window)
}

// openLink hands the sign-in address to the browser, through the portal when
// sandboxed. If nothing opens, the copy button is still there.
func (u *ui) openLink(link string) {
	launcher := gtk.NewURILauncher(link)
	launcher.Launch(context.Background(), &u.window.Window, func(res gio.AsyncResulter) {
		if err := launcher.LaunchFinish(res); err != nil {
			u.say("Could not open a browser. Copy the sign-in link instead.")
		}
	})
}

// friendly says what went wrong in terms of what to do about it.
func friendly(err error) string {
	switch {
	case errors.Is(err, proton.ErrPaidPlanRequired):
		return "Proton only allows this on a paid Proton Mail plan."
	case errors.Is(err, proton.ErrConnectAgain):
		return "Your Proton keys have changed since this was connected. Connect again."
	case proton.Offline(err):
		return "Proton cannot be reached. Check your connection, then connect again."
	case errors.Is(err, proton.ErrSessionLostScope),
		strings.Contains(err.Error(), "Invalid refresh token"),
		strings.Contains(err.Error(), "resuming session"):
		return "Proton has ended this connection. Connect again."
	}

	return "Not connected: " + err.Error()
}
