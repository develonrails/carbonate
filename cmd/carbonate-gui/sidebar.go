//go:build gtk

package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/diamondburned/gotk4/pkg/core/glib"
	"github.com/diamondburned/gotk4/pkg/gio/v2"
	glibv2 "github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
	"github.com/godbus/dbus/v5"

	"github.com/develonrails/carbonate/internal/cloudprovider"
	"github.com/develonrails/carbonate/internal/places"
	"github.com/develonrails/carbonate/internal/server"
)

// sidebar is Proton Drive in the cloud section of GNOME Files' sidebar: an
// entry with a status icon, a tooltip and a menu, through libcloudproviders.
// See docs/SIDEBAR-STATUS-PLAN.md.
//
// Files opens the entry as a local folder, and Drive is a WebDAV location; the
// folder is GVfs's FUSE path for it, which GIO maps back to the WebDAV
// location. That path only exists while Drive is mounted, so carbonate keeps
// it mounted while the entry is shown.
//
// Everything here runs on GTK's thread, except the actions, which come in on
// the bus's and hand over.
type sidebar struct {
	u   *ui
	exp *cloudprovider.Exporter

	// monitor is kept, or its signal would go with it.
	monitor *gio.VolumeMonitor

	// uri is what is mounted, or being mounted; path its FUSE path once it
	// is.
	uri      string
	path     string
	mounting bool

	// unmounting counts unmounts carbonate asked for and GVfs has not yet
	// confirmed: the mount going is then not taken for something to put
	// back, and quitting waits for them.
	unmounting int

	// problem is the last thing Drive said went wrong, until it serves again.
	problem string

	// swept is set once a mount left over from before this start has been
	// looked for.
	swept bool

	// busy is whether changes to Drive are under way, and has been for long
	// enough to be worth an icon.
	busy, showBusy bool
}

// busyAfter is how long changes have to take before the entry says so: a
// rename is over before an icon could be seen, and would only flicker.
const busyAfter = 600 * time.Millisecond

// cloudProviderBus is the bus name and object path the .desktop file names
// under [org.freedesktop.CloudProviders]. A Flatpak may own names under its
// own ID without asking; the Devel build has an ID of its own.
func cloudProviderBus() (string, dbus.ObjectPath) {
	return appID + ".CloudProviders", dbus.ObjectPath("/" + strings.ReplaceAll(appID, ".", "/") + "/CloudProviders")
}

// startSidebar exports the provider. Without a session bus there is nowhere to
// show it, which is no reason not to run.
func (u *ui) startSidebar() {
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		fmt.Fprintf(u.activity, "Files sidebar: no session bus: %v\n", err)

		return
	}

	name, root := cloudProviderBus()
	s := &sidebar{u: u}

	exp, err := cloudprovider.Export(conn, name, root, "Carbonate", []cloudprovider.Action{
		{Name: "open-web", Label: "Open Proton Drive on the Web", Run: func() {
			glib.IdleAdd(func() {
				gtk.NewURILauncher("https://drive.proton.me").Launch(context.Background(), &u.window.Window, nil)
			})
		}},
		{Name: "settings", Label: "Drive Settings", Run: func() {
			glib.IdleAdd(func() {
				u.show()
				u.pages.Push(u.driveSettingsPage())
			})
		}},
		{Name: "stop", Label: "Stop Serving Drive", Run: func() {
			glib.IdleAdd(func() {
				if u.serveSwitch != nil {
					u.serveSwitch.SetActive(false)
				}
			})
		}},
	})
	if err != nil {
		conn.Close()
		fmt.Fprintf(u.activity, "Files sidebar: %v\n", err)

		return
	}

	s.exp = exp
	u.sidebar = s

	u.bridge.setOnDriveBusy(func(busy bool) {
		glib.IdleAdd(func() { s.setBusy(busy) })
	})

	// Someone unmounting Drive — from Other Locations, say — would leave the
	// entry opening a folder that is not there: it is mounted again.
	monitor := gio.VolumeMonitorGet()
	monitor.ConnectMountRemoved(func(mount gio.Mounter) {
		root := mount.Root()
		if root == nil || s.unmounting > 0 || s.uri == "" || root.URI() != s.uri {
			return
		}

		s.path = ""
		s.update()
	})
	s.monitor = monitor

	// Quitting — or closing the window, when nothing keeps carbonate in the
	// background — must not leave a mount behind pointing at a server that
	// is gone.
	u.app.ConnectShutdown(s.close)

	s.update()
}

// setBusy shows changes under way once they have taken a moment, and their
// end at once.
func (s *sidebar) setBusy(busy bool) {
	s.busy = busy

	if !busy {
		s.showBusy = false
		s.update()

		return
	}

	glib.TimeoutAdd(uint(busyAfter.Milliseconds()), func() bool {
		if s.busy && !s.showBusy {
			s.showBusy = true
			s.update()
		}

		return false
	})
}

// wanted is whether Drive should be in the sidebar now: asked for, connected,
// switched on, and the bridge up to serve it.
func (s *sidebar) wanted() bool {
	u := s.u

	return u.prefs.ShowInFiles && !u.prefs.FilesOff && u.bridge.driveAccount() != "" && u.bridge.running()
}

// update brings the entry, and the mount behind it, in line with Drive.
func (s *sidebar) update() {
	if s == nil || s.exp == nil {
		return
	}

	if !s.wanted() {
		s.exp.Set(cloudprovider.Account{Status: cloudprovider.Invalid})

		// A mount left by a carbonate that did not get to quit — killed,
		// or a crash — is not this one's to keep either: once, at the
		// first look, it goes too.
		if !s.swept {
			s.swept = true
			if s.path == "" {
				s.uri = places.URI(server.FilesUser, s.u.prefs.listenOn())
				s.path = gio.NewFileForURI(s.uri).Path()
			}
		}

		s.unmount()

		return
	}

	s.swept = true

	uri := places.URI(server.FilesUser, s.u.prefs.listenOn())
	if uri != s.uri {
		// Another address: what was mounted for the old one goes.
		s.unmount()
		s.uri = uri
	}

	if s.path == "" {
		s.mount()

		return
	}

	account := cloudprovider.Account{Name: places.Label, Icon: appID, Path: s.path}
	state := s.u.bridge.filesState()

	// Serving again is the problem over.
	if state.serving {
		s.problem = ""
	}

	switch {
	case s.problem != "":
		account.Status, account.Details = cloudprovider.Error, s.problem
	case state.serving && s.showBusy:
		account.Status, account.Details = cloudprovider.Syncing, "Saving changes to Proton Drive…"
	case state.serving:
		account.Status, account.Details = cloudprovider.Idle, "Up to date"
	default:
		account.Status, account.Details = cloudprovider.Syncing, "Connecting to Proton Drive…"
	}

	s.exp.Set(account)
}

// mount mounts Drive through GVfs, with the files-only password carbonate
// stores where GVfs looks for it, and shows the entry once it is there.
func (s *sidebar) mount() {
	if s.mounting {
		return
	}

	if bridgePassword := s.u.bridge.currentPassword(); bridgePassword != "" {
		_ = places.StorePassword(server.FilesUser, s.u.prefs.listenOn(), server.FilesPassword(bridgePassword))
	}

	s.mounting = true
	uri := s.uri
	file := gio.NewFileForURI(uri)

	file.MountEnclosingVolume(context.Background(), gio.MountMountNone, nil, func(res gio.AsyncResulter) {
		s.mounting = false

		err := file.MountEnclosingVolumeFinish(res)
		if err != nil && !strings.Contains(err.Error(), "already mounted") {
			fmt.Fprintf(s.u.activity, "Files sidebar: mounting Drive: %v\n", err)
			s.exp.Set(cloudprovider.Account{Status: cloudprovider.Invalid})

			return
		}

		if uri != s.uri {
			return
		}

		s.path = file.Path()
		s.update()
	})
}

// unmount lets go of what carbonate mounted. done, if given, runs once it is
// gone, or could not be taken away.
func (s *sidebar) unmount(done ...func()) {
	finish := func() {
		for _, f := range done {
			f()
		}
	}

	if s.uri == "" || s.path == "" {
		s.path = ""
		finish()

		return
	}

	file := gio.NewFileForURI(s.uri)
	s.path = ""

	mount, err := file.FindEnclosingMount(context.Background())
	if err != nil {
		finish()

		return
	}

	s.unmounting++
	mount.UnmountWithOperation(context.Background(), gio.MountUnmountNone, nil, func(res gio.AsyncResulter) {
		_ = mount.UnmountWithOperationFinish(res)
		s.unmounting--
		finish()
	})
}

// close takes the entry off the bus and the mount away, waiting — briefly —
// for GVfs to confirm, since the process ends right after. That includes an
// unmount already under way: stopping the bridge on the way out starts one,
// and leaving before GVfs has done it leaves the mount behind.
func (s *sidebar) close() {
	s.exp.Set(cloudprovider.Account{Status: cloudprovider.Invalid})
	s.unmount()

	ctx := glibv2.MainContextDefault()
	for deadline := time.Now().Add(3 * time.Second); s.unmounting > 0 && time.Now().Before(deadline); {
		if !ctx.Iteration(false) {
			time.Sleep(10 * time.Millisecond)
		}
	}

	_ = s.exp.Close()
}

// driveProblem shows what went wrong with Drive on the entry too.
func (s *sidebar) driveProblem(message string) {
	if s == nil {
		return
	}

	s.problem = message
	s.update()
}
