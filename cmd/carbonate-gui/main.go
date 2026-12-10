//go:build gtk

// Command carbonate-gui is a small window for setting up and running the
// bridge, for people who would rather not keep a terminal open.
//
// It runs exactly the same server as `carbonate serve`, from the same
// internal package, so the two cannot drift apart.
//
// The window is built on libadwaita rather than plain GTK, which is what
// makes it navigable: AdwNavigationView gives every page a back button, an
// Escape key and a swipe, so no screen is one a person can get stuck on.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/core/glib"
	"github.com/diamondburned/gotk4/pkg/gio/v2"
	glibv2 "github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"

	"github.com/develonrails/carbonate/internal/proton"
	"github.com/develonrails/carbonate/internal/session"
)

// appID is a variable so that a development build can run beside the real one
// under its own ID: -ldflags "-X main.appID=io.github.develonrails.Carbonate.Devel".
// Inside a Flatpak it must match the app ID, or the sandbox refuses the bus name.
var appID = "io.github.develonrails.Carbonate"

func main() {
	background, args := takeBackgroundFlag(os.Args)

	app := adw.NewApplication(appID, gio.ApplicationFlagsNone)

	// Activating again — from the launcher, or by starting a second copy —
	// must raise the window that is already there. Building a second would
	// mean two bridges fighting over one session.
	var window *ui

	app.ConnectActivate(func() {
		if window == nil {
			loadStyle()

			window = newUI(app, background)

			// Started at login: serve, and stay off the screen. GApplication
			// would otherwise quit an application with no window, so it is
			// held open explicitly.
			//
			// Only this first activation is the login start. Any later one
			// is a person asking for the window — from the launcher, or the
			// system's list of background apps — and must get it. Checking
			// hidden on every activation left a bridge started at login
			// with no way to open its window at all.
			if window.hidden {
				window.held = true
				app.Hold()

				return
			}
		}

		window.show()
	})

	if code := app.Run(args); code > 0 {
		os.Exit(code)
	}
}

// backgroundFlag asks for a start with no window, and is what the autostart
// entry carries.
const backgroundFlag = "--background"

// takeBackgroundFlag removes the flag before GApplication sees it, since it
// parses what is left and refuses what it does not know.
func takeBackgroundFlag(argv []string) (bool, []string) {
	background := false
	rest := make([]string, 0, len(argv))

	for _, arg := range argv {
		if arg == backgroundFlag {
			background = true

			continue
		}

		rest = append(rest, arg)
	}

	return background, rest
}

// watchChoices are how often carbonate may ask Proton whether anything has
// changed, without waiting for a client to ask.
//
// This cannot make a calendar app notice a change any sooner — CalDAV has no
// way to tell one to come early, and the interval it polls on is its own. It
// decides how quickly a change shows up *in the log*, which is what turns
// "nothing is arriving from Proton" into something you can watch happen.
var watchChoices = []struct {
	label string
	every time.Duration
}{
	{"Only when an app asks", 0},
	{"Every 30 seconds", 30 * time.Second},
	{"Every minute", time.Minute},
	{"Every 5 minutes", 5 * time.Minute},
	{"Every 15 minutes", 15 * time.Minute},
	{"Every 30 minutes", 30 * time.Minute},
	{"Every hour", time.Hour},
}

// defaultWatch is often enough to watch a change arrive while you wait for it,
// and rare enough to leave running. Named rather than an index into the list
// above, which would move the next time a choice is added.
const defaultWatch = time.Minute

func watchDefault() uint {
	for i, c := range watchChoices {
		if c.every == defaultWatch {
			return uint(i)
		}
	}

	return 0
}

// ui holds the widgets that change as the bridge moves between states.
type ui struct {
	app    *adw.Application
	window *adw.ApplicationWindow
	toasts *adw.ToastOverlay
	pages  *adw.NavigationView

	bridge   *bridge
	activity *activity
	prefs    prefs

	// Built once and pushed again on each visit. A NavigationPage owns its
	// child, so building a second one around the same log would leave the
	// log with two parents — which GTK refuses, silently and emptily.
	activityNav *adw.NavigationPage

	// Rebuilt when the bridge starts, so the serve page can show what a
	// client needs without being reconstructed.
	// hidden is set when carbonate was started at login, and cleared the
	// moment anything needs a person.
	hidden bool

	// held is set while the application holds itself open for a start at
	// login. Once the window is on screen it keeps the application alive
	// on its own, so the hold is given back.
	held bool

	// services are the rows to connect calendar and contacts, and Drive.
	services map[proton.Service]*serviceRow

	// bridgeGroups only mean anything while calendar and contacts are
	// connected, and are hidden otherwise. startBridge starts serving.
	bridgeGroups []*adw.PreferencesGroup
	startBridge  func()

	// powerRow is Serve to your apps, shown while calendar and contacts are
	// connected. stopIfUnwanted stops the server once neither switch needs
	// it.
	powerRow       *adw.SwitchRow
	stopIfUnwanted func()

	// driveSettings is the main page's Drive group — its switch, and the way
	// to its own page — shown while Drive is connected. renderFiles brings
	// the switch up to date.
	driveSettings *adw.PreferencesGroup
	renderFiles   func()

	// home is the main page's content, which the window is fitted to, and
	// homeScroll the room it has.
	home       *adw.PreferencesPage
	homeScroll *gtk.ScrolledWindow

	// serveSwitch is Serve to Files, for the sidebar's menu to turn off;
	// sidebar is Drive in Files' cloud section (sidebar.go).
	serveSwitch *adw.SwitchRow
	sidebar     *sidebar

	bridgePassword *adw.ActionRow
	usernameRow    *adw.ActionRow
	calendarRow    *adw.ActionRow
	contactsRow    *adw.ActionRow
	watch          *adw.ComboRow
}

func newUI(app *adw.Application, background bool) *ui {
	u := &ui{app: app, bridge: newBridge(), activity: newActivity(), prefs: loadPrefs(), hidden: background}

	u.window = adw.NewApplicationWindow(&app.Application)
	u.window.SetTitle("Carbonate")
	// A first guess: once the main page is up, the window is fitted to it
	// (fit.go), and again whenever a service is connected or disconnected.
	u.window.SetDefaultSize(600, 700)

	// The icon is found by name, from the theme, under the application ID.
	// Wayland matches it to the .desktop file; X11 needs to be told.
	u.window.SetIconName(appID)

	u.installActions()

	// Nothing runs yet, so these are set before anything can read them.
	u.bridge.filesOff = u.prefs.FilesOff
	u.bridge.calendarsOff = u.prefs.CalendarsOff

	u.bridge.setOnDriveChange(func() {
		glib.IdleAdd(func() {
			if u.renderFiles != nil {
				u.renderFiles()
			}
		})
	})

	// Drive can stop on its own — Proton ending the session, the helper
	// failing — and its row is where that has to show.
	u.bridge.setOnDriveProblem(func(message string) {
		glib.IdleAdd(func() {
			if row := u.services[proton.Drive]; row != nil {
				row.render(message)
			}

			u.sidebar.driveProblem(message)
		})
	})

	u.startSidebar()

	// Closing the window is not always quitting. Someone who asked for the
	// bridge to keep serving means the button to mean "put it away", and a
	// hidden window keeps the application alive on its own.
	u.window.ConnectCloseRequest(func() bool {
		if !u.prefs.RunInBackground || !u.bridge.running() {
			return false
		}

		u.window.SetVisible(false)

		return true
	})

	u.pages = adw.NewNavigationView()

	u.toasts = adw.NewToastOverlay()
	u.toasts.SetChild(u.pages)

	u.window.SetContent(u.toasts)

	// A stored session only needs unlocking; a fresh one needs a Proton login.
	if u.bridge.hasSession() {
		// The keyring usually has the password, so the first thing shown is
		// that it is being opened — not a password field that is gone again a
		// second later. The field is for when the keyring cannot help.
		u.pages.Push(u.openingPage())
		u.unlockFromKeyring()
	} else {
		u.pages.Push(u.homePage(false))

		// Nothing to start from, so there is nothing to be quiet about.
		u.reveal()
	}

	return u
}

// reveal puts the window on screen, and stops it being kept off.
//
// Starting at login is only worth doing silently while it works. An
// application holding itself open with no window and nothing serving is one
// nobody can find, so every path that cannot serve ends here.
func (u *ui) reveal() {
	if !u.hidden {
		return
	}

	u.show()
}

// offlineGrace is how long a start at login waits for Proton to become
// reachable before asking a person instead. Long enough for a network that is
// still coming up; short enough not to leave a window nobody can open — while
// it is hidden, the launcher only holds the application.
const offlineGrace = 2 * time.Minute

// offlineRetryMax caps the wait between attempts, which doubles from a second.
const offlineRetryMax = 15 * time.Second

// unlockFromKeyring opens the session with the remembered password and starts
// serving, without anybody being asked anything.
//
// This is what makes starting at login mean something. A bridge that comes up
// and waits on a password has not started: the calendar apps that were the
// reason for starting it find nothing listening, and nobody is at the screen
// to notice.
//
// Every failure here is quiet and falls back to the unlock page that is
// already showing. A machine with no keyring, a locked one, or a password
// that no longer fits are all reasons to ask rather than to complain.
//
// Proton being unreachable is not one of them. At login the network is often
// still coming up, and a bridge that gives up then shows a person a password
// prompt for a password that was right all along. So that one failure is
// waited out, for a while, before anyone is asked anything.
func (u *ui) unlockFromKeyring() {
	password, found, err := session.Recall(u.bridge.sessionPath())
	if err != nil || !found {
		u.askForPassword()

		return
	}

	go func() {
		// Opening is local: a wrong or stale password is the only failure,
		// and asking for the right one is the answer to it.
		if err := u.bridge.open(password); err != nil {
			glib.IdleAdd(u.askForPassword)

			return
		}

		ctx, cancel := context.WithTimeout(context.Background(), offlineGrace)
		defer cancel()

		// From here only connecting is retried, while the network comes up.
		err := u.bridge.connect(ctx)
		for delay := time.Second; proton.Offline(err); delay = min(2*delay, offlineRetryMax) {
			if !wait(ctx, delay) {
				break
			}

			err = u.bridge.connect(ctx)
		}

		u.afterUnlock(ctx, err, true)
	}()
}

// askForPassword replaces the opening page with the unlock page, and shows
// the window: a start at login that needs a password needs a person.
func (u *ui) askForPassword() {
	u.showServing(u.unlockPage())
	u.reveal()
}

// openingPage is shown while the stored sessions are opened with the
// password from the keyring.
func (u *ui) openingPage() *adw.NavigationPage {
	spinner := adw.NewSpinner()
	spinner.SetSizeRequest(32, 32)
	spinner.SetHAlign(gtk.AlignCenter)

	status := adw.NewStatusPage()
	status.SetTitle("Opening…")
	status.SetDescription("Connecting to Proton")
	status.SetChild(spinner)

	return u.page("Carbonate", status)
}

// afterUnlock shows the main page once the stored sessions are open, with
// whatever did not come back marked on its own row. A problem with either is
// something a person has to see, so the window comes out of hiding for it.
func (u *ui) afterUnlock(ctx context.Context, connectErr error, andStart bool) {
	// About to serve, the helper checks the Drive session itself as it
	// starts; checking it here as well would refresh it twice. Only a window
	// that is not about to serve checks it now, to say whether it works.
	var driveErr error
	if !andStart {
		driveErr = u.bridge.checkDrive(ctx)
	}

	glib.IdleAdd(func() {
		u.showServing(u.homePage(andStart && u.bridge.servable()))

		if connectErr != nil {
			u.services[proton.CalendarContacts].render(friendly(connectErr))
			u.reveal()
		}

		if driveErr != nil {
			u.services[proton.Drive].render(friendly(driveErr))
			u.reveal()
		}
	})
}

// remember keeps the bridge password for next time, and says so when it
// cannot — silently forgetting would mean the next login is a surprise.
func (u *ui) remember(bridgePassword string) {
	if err := session.Remember(u.bridge.sessionPath(), bridgePassword); err != nil {
		u.fail("Could not save the bridge password for next time", err)
	}
}

// showServing puts the serve page up in place of whatever led to it.
//
// Unlocking and signing in are gates, not destinations: once through, there
// is nothing to go back to. Pushing left a back button that returned to a
// screen asking for a password already given, while the bridge carried on
// serving behind it — and no way forward again without unlocking twice.
func (u *ui) showServing(page *adw.NavigationPage) {
	u.pages.Replace([]*adw.NavigationPage{page})
}

// show puts the window on screen, whether or not carbonate started hidden.
func (u *ui) show() {
	u.hidden = false

	if u.held {
		u.held = false
		u.app.Release()
	}

	u.window.Present()
	u.fitWindow()
}

// say reports progress, from any goroutine.
//
// A toast is also one line, cut short where it runs out, so this is for what
// fits on one. Anything that may not — an error, above all — goes to fail.
func (u *ui) say(format string, args ...any) {
	message := fmt.Sprintf(format, args...)

	glib.IdleAdd(func() {
		toast := adw.NewToast(message)

		// A toast reads its title as markup unless told otherwise, and an
		// address or an error carrying an & would not show up at all.
		toast.SetUseMarkup(false)

		u.toasts.AddToast(toast)
	})
}

// page wraps content in a navigable page with a header bar and the menu.
func (u *ui) page(title string, content gtk.Widgetter) *adw.NavigationPage {
	header := adw.NewHeaderBar()
	header.PackEnd(u.menuButton())

	view := adw.NewToolbarView()
	view.AddTopBar(header)
	view.SetContent(content)

	return adw.NewNavigationPage(view, title)
}

// menuButton is the primary menu every GNOME app has in the same corner.
func (u *ui) menuButton() *gtk.MenuButton {
	menu := gio.NewMenu()
	menu.Append("Preferences", "app.preferences")
	menu.Append("Quit", "app.quit")

	button := gtk.NewMenuButton()
	button.SetIconName("open-menu-symbolic")
	button.SetTooltipText("Main menu")
	button.SetMenuModel(menu)

	return button
}

// installActions wires the menu to something, and gives the shortcuts people
// already have in their fingers somewhere to go.
func (u *ui) installActions() {
	preferences := gio.NewSimpleAction("preferences", nil)
	preferences.ConnectActivate(func(*glibv2.Variant) { u.showPreferences() })
	u.app.AddAction(preferences)

	quit := gio.NewSimpleAction("quit", nil)
	quit.ConnectActivate(func(*glibv2.Variant) {
		// Stop serving before going, rather than leaving the session locked
		// by a process that is on its way out — off GTK's thread, so the
		// window does not freeze on the way; the application stays alive
		// until the quit comes back round.
		go func() {
			u.bridge.stop()

			glib.IdleAdd(func() { u.app.Quit() })
		}()
	})
	u.app.AddAction(quit)

	u.app.SetAccelsForAction("app.quit", []string{"<Primary>q"})
	u.app.SetAccelsForAction("app.preferences", []string{"<Primary>comma"})
}

// showPreferences offers the two choices that outlive a session: whether
// carbonate starts with the computer, and whether closing the window stops it.
func (u *ui) showPreferences() {
	dialog := adw.NewPreferencesDialog()
	dialog.SetTitle("Preferences")

	prefsPage := adw.NewPreferencesPage()

	group := adw.NewPreferencesGroup()
	group.SetTitle("Running")

	// The switch shows what was last asked for, not what is currently set:
	// the portal cannot be asked. The system owns that answer and shows it in
	// its own settings, which the subtitle points at rather than pretending
	// we know better.
	login := adw.NewSwitchRow()
	login.SetTitle("Start at login")
	login.SetSubtitle("Your system asks before allowing this, and can withdraw it later in its background app settings")

	background := adw.NewSwitchRow()
	background.SetTitle("Keep running when the window is closed")
	background.SetSubtitle("Your calendar apps keep working. Quit from this menu to stop it.")
	background.SetActive(u.prefs.RunInBackground)

	group.Add(login)
	group.Add(background)
	prefsPage.Add(group)
	dialog.Add(prefsPage)

	login.ConnectAfter("notify::active", func() {
		want := login.Active()

		login.SetSensitive(false)

		requestAutostart(context.Background(), want, func(granted bool, err error) {
			glib.IdleAdd(func() {
				login.SetSensitive(true)

				switch {
				case err != nil:
					u.fail("Could not ask to start at login", err)
				case !granted:
					u.say("Your system did not allow starting at login.")
				case want:
					u.say("Carbonate will start at login.")
				default:
					u.say("Carbonate will no longer start at login.")
				}

				// The switch follows the answer, not the click, so a refusal
				// leaves it showing what is actually true.
				if got := granted && want; got != login.Active() {
					login.SetActive(got)
				}
			})
		})
	})

	background.ConnectAfter("notify::active", func() {
		u.prefs.RunInBackground = background.Active()

		if err := u.prefs.save(); err != nil {
			u.fail("That setting will not survive a restart", err)
		}
	})

	dialog.Present(u.window)
}

// scrolled lets a page be smaller than its contents rather than forcing the
// window to grow past the screen.
func scrolled(child gtk.Widgetter) *gtk.ScrolledWindow {
	s := gtk.NewScrolledWindow()
	s.SetChild(child)
	s.SetPolicy(gtk.PolicyNever, gtk.PolicyAutomatic)
	s.SetVExpand(true)

	return s
}

func primary(label string) *gtk.Button {
	b := gtk.NewButtonWithLabel(label)
	b.AddCSSClass("suggested-action")
	b.AddCSSClass("pill")
	b.SetHAlign(gtk.AlignCenter)
	b.SetMarginTop(12)

	return b
}

// unlockPage opens a session that already exists.
func (u *ui) unlockPage() *adw.NavigationPage {
	prefs := adw.NewPreferencesPage()

	group := adw.NewPreferencesGroup()
	group.SetTitle("Unlock")
	group.SetDescription("The bridge password is the one Carbonate gave you when you first connected — not your Proton password.")

	password := adw.NewPasswordEntryRow()
	password.SetTitle("Bridge password")
	group.Add(password)

	unlock := primary("Unlock")

	buttons := adw.NewPreferencesGroup()
	buttons.Add(unlock)

	// The way out, for the person who has lost the password this page is
	// asking for. Filed under the other account it is also for, it reads as
	// something for somebody else, and they stay stuck.
	other := adw.NewPreferencesGroup()
	other.SetTitle("Lost it, or connecting someone else?")

	forget := adw.NewActionRow()
	forget.SetTitle("Start over")
	forget.SetSubtitle("Connect to Proton again and get a new bridge password. Your calendar apps will need the new one.")
	forget.SetActivatable(true)
	forget.AddSuffix(gtk.NewImageFromIconName("go-next-symbolic"))
	other.Add(forget)

	prefs.Add(group)
	prefs.Add(buttons)
	prefs.Add(other)

	open := func() {
		entered := password.Text()
		if entered == "" {
			u.say("Enter the bridge password Carbonate gave you.")

			return
		}

		unlock.SetSensitive(false)
		u.say("Unlocking…")

		go func() {
			defer glib.IdleAdd(func() { unlock.SetSensitive(true) })

			if err := u.bridge.open(entered); err != nil {
				u.fail("Could not unlock", err)

				return
			}

			u.remember(entered)

			ctx := context.Background()
			u.afterUnlock(ctx, u.bridge.connect(ctx), false)
		}()
	}

	unlock.ConnectClicked(open)
	password.ConnectEntryActivated(open)

	// Signing in as someone else throws away a session that cannot be got
	// back without the Proton password, and mints a bridge password that
	// every configured client will then reject. Saying so first is the whole
	// point of asking.
	forget.ConnectActivated(func() {
		dialog := adw.NewAlertDialog("Start over?",
			"This forgets the Proton connections stored on this computer.\n\n"+
				"You will connect again in your browser, and Carbonate will give you a new bridge password — "+
				"every calendar and contacts app you have set up will stop working until you enter the new one.")

		dialog.AddResponse("cancel", "Cancel")
		dialog.AddResponse("forget", "Start over")
		dialog.SetResponseAppearance("forget", adw.ResponseDestructive)
		dialog.SetDefaultResponse("cancel")
		dialog.SetCloseResponse("cancel")

		dialog.ConnectResponse(func(response string) {
			if response == "forget" {
				// Without the bridge password the sessions cannot be opened,
				// so they cannot be signed out either: they are dropped here
				// and Proton expires them in time.
				if u.prefs.ShowInFiles {
					u.applyShowInFiles(false, false, nil)
				}

				// forgetAll stops the bridge, which waits on the helper.
				go func() {
					u.bridge.forgetAll()

					glib.IdleAdd(func() { u.showServing(u.homePage(false)) })
				}()
			}
		})

		dialog.Present(u.window)
	})

	return u.page("Carbonate", scrolled(prefs))
}

// homePage is the main page, kept to what a person looks at day to day: the
// Proton services and their Connect buttons, and — once calendar and contacts
// are connected — the bridge as one switch. What it takes to set up a client
// is a page further on, out of the way once that is done.
func (u *ui) homePage(andStart bool) *adw.NavigationPage {
	prefs := adw.NewPreferencesPage()
	u.home = prefs
	prefs.Add(u.heroGroup())
	prefs.Add(u.servicesGroup())

	// Named after the connection above it, as Drive's group is: since the
	// two switches are independent, this one is calendar and contacts', not
	// the whole bridge's.
	// A group's title is markup, and a bare & makes it none at all: escaped.
	bridgeGroup := adw.NewPreferencesGroup()
	bridgeGroup.SetTitle("Calendar &amp; Contacts")

	power := adw.NewSwitchRow()
	power.SetTitle("Serve to your apps")
	power.SetSubtitle("Stopped")
	bridgeGroup.Add(power)
	u.powerRow = power

	settingsRow := adw.NewActionRow()
	settingsRow.SetUseMarkup(false)
	settingsRow.SetTitle("Calendar & Contacts settings")
	settingsRow.SetSubtitle("Address, password, and how to set up your apps")
	settingsRow.SetActivatable(true)
	settingsRow.AddSuffix(gtk.NewImageFromIconName("go-next-symbolic"))
	bridgeGroup.Add(settingsRow)

	prefs.Add(bridgeGroup)

	u.driveSettings = u.driveGroup()
	prefs.Add(u.driveSettings)

	prefs.Add(u.footnoteGroup())

	u.bridgeGroups = []*adw.PreferencesGroup{bridgeGroup}

	settings, address := u.bridgeSettingsPage()
	settingsRow.ConnectActivated(func() { u.pages.Push(settings) })

	// The switch says what is true, not what was asked: it is moved back if
	// starting fails. syncing keeps those moves from being taken as clicks.
	//
	// It is calendar and contacts' switch. The server under it also serves
	// files, and runs while either switch is on; this one only says whether
	// calendar and contacts are among what it serves.
	syncing := false
	setPower := func(on bool, status string) {
		syncing = true
		power.SetActive(on)
		syncing = false
		power.SetSubtitle(status)
	}

	showPower := func() {
		if u.bridge.servingCalendars() {
			setPower(true, "Running on "+u.prefs.listenOn())
		} else {
			setPower(false, "Stopped")
		}
	}

	start := func() {
		addr := address.Text()
		every := watchChoices[u.watch.Selected()].every

		if addr != u.prefs.Address {
			u.prefs.Address = addr
			_ = u.prefs.save()
		}

		power.SetSensitive(false)
		if u.bridge.calendarsOn() && u.bridge.connected() {
			power.SetSubtitle("Starting…")
		}

		go func() {
			err := u.bridge.start(addr, u.activity, every)

			glib.IdleAdd(func() {
				power.SetSensitive(true)

				// Drive's switch may be waiting on this start.
				u.renderFiles()

				if err != nil {
					setPower(false, "Could not start")
					u.fail("Could not start", err)

					return
				}

				showPower()

				// The address, the account or the bridge password may have
				// changed since the bookmark was made; it follows them.
				switch {
				case u.prefs.ShowInFiles && u.bridge.driveAccount() != "":
					u.applyShowInFiles(true, false, nil)
				case !u.prefs.ShowInFiles && u.prefs.FilesBookmark != "":
					// Switched off, but not all of it went last time.
					u.applyShowInFiles(false, false, nil)
				}
				address.SetSensitive(false)
				u.watch.SetSensitive(false)
			})
		}()
	}

	// stop can take a while: the helper is given time to leave on its own —
	// a start under way up to 15 s, then the helper itself — and none of that
	// may happen on GTK's thread, which would leave the window frozen for as
	// long as it lasts.
	stop := func() {
		power.SetSensitive(false)
		power.SetSubtitle("Stopping…")

		go func() {
			u.bridge.stop()

			// Whatever happened meanwhile — the window stays responsive while
			// this runs, and a disconnect or a connect can start serving
			// again — the switch says what is true now.
			glib.IdleAdd(func() {
				power.SetSensitive(true)
				showPower()

				if !u.bridge.running() {
					address.SetSensitive(true)
					u.watch.SetSensitive(true)
				}
			})
		}()
	}

	power.ConnectAfter("notify::active", func() {
		if syncing {
			return
		}

		on := power.Active()
		u.bridge.setCalendars(on)
		u.prefs.CalendarsOff = !on
		_ = u.prefs.save()

		switch {
		case on && !u.bridge.running():
			start()
		case !on && !u.bridge.wantsServer():
			// Nothing else needs the server: it goes.
			stop()
		default:
			// The server stays for files; calendar and contacts are let
			// in, or turned away, from now on.
			showPower()
		}
	})

	showPower()

	// startBridge starts the server for whatever is switched on — calendar
	// and contacts, files, or both — and leaves the switches as they are.
	u.startBridge = func() {
		if !u.bridge.running() && u.bridge.wantsServer() {
			if u.bridge.calendarsOn() && u.bridge.connected() {
				setPower(true, "Starting…")
			}

			start()
		}
	}

	u.stopIfUnwanted = func() {
		if u.bridge.running() && !u.bridge.wantsServer() {
			stop()
		}
	}

	u.refreshBridge(andStart)

	u.homeScroll = scrolled(prefs)
	page := u.page("Carbonate", u.homeScroll)
	page.ConnectShown(u.fitWindow)

	return page
}

// bridgeSettingsPage holds everything needed once, to set up a client: the
// address, the credentials, and how often Proton is checked. It returns the
// address entry too, which the switch on the main page reads when starting.
func (u *ui) bridgeSettingsPage() (*adw.NavigationPage, *adw.EntryRow) {
	prefs := adw.NewPreferencesPage()

	listen := adw.NewPreferencesGroup()
	listen.SetTitle("Address")
	listen.SetDescription("Change it while the bridge is stopped.")

	address := adw.NewEntryRow()
	address.SetTitle("Listen on")
	address.SetText(u.prefs.listenOn())
	listen.Add(address)

	// Two passwords is the thing newcomers get wrong, so the one line there is
	// room for says which one this is.
	details := adw.NewPreferencesGroup()
	details.SetTitle("Set up your calendar app")
	// What GNOME Online Accounts gets wrong for people, in the one line there
	// is room for: the username is the whole address, and a bare server
	// address becomes https://, which then reads as a missing WebDAV endpoint.
	details.SetDescription("Use your full Proton address and the bridge password. In GNOME Online Accounts, type the http:// yourself.")

	u.usernameRow = copyableRow(u, "Username", u.bridge.clientAccount())
	u.bridgePassword = copyableRow(u, "Bridge password", u.bridge.currentPassword())
	u.calendarRow = copyableRow(u, "Calendar address", "http://"+u.prefs.listenOn()+"/caldav/")
	u.contactsRow = copyableRow(u, "Contacts address", "http://"+u.prefs.listenOn()+"/carddav/")

	details.Add(u.usernameRow)
	details.Add(u.bridgePassword)
	details.Add(u.calendarRow)
	details.Add(u.contactsRow)

	// The addresses follow from where the bridge will listen, so they are
	// known before it starts, and follow the field as it is edited.
	address.ConnectChanged(func() {
		u.calendarRow.SetSubtitle("http://" + address.Text() + "/caldav/")
		u.contactsRow.SetSubtitle("http://" + address.Text() + "/carddav/")
	})

	// How often carbonate looks at Proton by itself. See watchChoices.
	checking := adw.NewPreferencesGroup()
	checking.SetTitle("Checking Proton")
	// It cannot make a calendar app sync sooner — CalDAV has no way to
	// hurry one — only make a change from Proton show up in Activity.
	checking.SetDescription("How often Carbonate looks for changes. Your apps sync on their own schedule.")

	labels := make([]string, len(watchChoices))
	for i, c := range watchChoices {
		labels[i] = c.label
	}

	u.watch = adw.NewComboRow()
	u.watch.SetTitle("Check Proton")
	u.watch.SetModel(gtk.NewStringList(labels))
	u.watch.SetSelected(watchDefault())
	checking.Add(u.watch)

	activityRow := adw.NewActionRow()
	activityRow.SetTitle("Activity")
	activityRow.SetSubtitle("What the bridge and Proton are doing")
	activityRow.SetActivatable(true)
	activityRow.AddSuffix(gtk.NewImageFromIconName("go-next-symbolic"))
	activityRow.ConnectActivated(func() { u.pages.Push(u.activityPage()) })
	checking.Add(activityRow)

	prefs.Add(listen)
	prefs.Add(details)
	prefs.Add(checking)

	return u.page("Calendar & Contacts settings", scrolled(prefs)), address
}

// refreshBridge shows the bridge while there is something to serve, and
// starts it when asked: after connecting, after a start at login, after an
// unlock from the keyring — the only reasons those are worth having.
func (u *ui) refreshBridge(andStart bool) {
	servable := u.bridge.servable()

	if u.driveSettings != nil {
		u.driveSettings.SetVisible(u.bridge.driveAccount() != "")
	}

	for _, g := range u.bridgeGroups {
		g.SetVisible(servable)
	}

	// With only Drive connected, there are no calendar and contacts to
	// switch; Drive has its own switch.
	if u.powerRow != nil {
		u.powerRow.SetVisible(u.bridge.connected())
	}

	if u.usernameRow != nil {
		u.usernameRow.SetSubtitle(u.bridge.clientAccount())
	}

	if servable && andStart && u.startBridge != nil {
		u.startBridge()
	}

	// Groups came or went: the window follows.
	u.fitWindow()
}

// copyableRow shows a value with a button that copies it, since every one of
// these is something the user has to get into another application.
func copyableRow(u *ui, title, value string) *adw.ActionRow {
	row := adw.NewActionRow()
	row.SetTitle(title)
	row.SetSubtitle(value)
	row.AddCSSClass("property")
	row.SetSubtitleSelectable(true)

	button := gtk.NewButtonFromIconName("edit-copy-symbolic")
	button.SetVAlign(gtk.AlignCenter)
	button.AddCSSClass("flat")
	button.SetTooltipText("Copy")

	button.ConnectClicked(func() {
		u.window.Clipboard().SetText(row.Subtitle())
		u.say("%s copied.", title)
	})

	row.AddSuffix(button)

	return row
}

// activityPage is the log, on a page of its own.
//
// `carbonate serve -log` prints this to a terminal. Someone running the window
// has none, and "my calendar will not sync" is exactly the report that cannot
// be answered without it.
func (u *ui) activityPage() *adw.NavigationPage {
	if u.activityNav != nil {
		return u.activityNav
	}

	header := adw.NewHeaderBar()

	copyButton := gtk.NewButtonFromIconName("edit-copy-symbolic")
	copyButton.SetTooltipText("Copy the log, to paste into a bug report")
	copyButton.ConnectClicked(func() {
		u.window.Clipboard().SetText(u.activity.text())
		u.say("Log copied.")
	})

	header.PackEnd(copyButton)

	view := adw.NewToolbarView()
	view.AddTopBar(header)
	view.SetContent(u.activity.widget())

	u.activityNav = adw.NewNavigationPage(view, "Activity")

	return u.activityNav
}
