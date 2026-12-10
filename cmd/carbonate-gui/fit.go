//go:build gtk

package main

import (
	"github.com/diamondburned/gotk4/pkg/core/glib"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
)

const (
	// minWindowHeight keeps the window from shrinking to a strip when the
	// main page has little on it.
	minWindowHeight = 420

	// screenMargin is left free above and below the window, for the top
	// bar and some air; a page taller than the screen scrolls.
	screenMargin = 96

	// fitDelay gives GTK a frame or two to lay the page out before it is
	// measured.
	fitDelay = 120
)

// fitWindow sizes the window to the main page: as tall as its content, so
// that the first page, with only its Connect buttons, has no empty band below
// them, and the page with calendar, bridge and Drive all connected needs no
// scrolling — within the screen, beyond which the page scrolls.
//
// It is called only when the content changes for a reason — the main page
// appearing, the window being shown, a service connected or disconnected —
// so a size the person chose stays until then. A maximised or fullscreen
// window, or any other page than the main one, is left alone.
func (u *ui) fitWindow() {
	glib.TimeoutAdd(fitDelay, func() bool {
		u.fitNow()

		return false
	})
}

func (u *ui) fitNow() {
	if u.home == nil || u.homeScroll == nil || !u.window.IsVisible() || u.window.IsMaximized() || u.window.IsFullscreen() || !u.home.Mapped() {
		return
	}

	viewport := innerScrolled(u.home)
	if viewport == nil || viewport.Child() == nil {
		return
	}

	// What the page's content wants, against the room the page has: the
	// difference is what the window has too much or too little. The room is
	// the page's outer scrolled window — with little on the page, the
	// preferences page inside it is only as tall as its content, and the
	// empty band lies around it.
	shown := u.homeScroll.Height()
	_, wanted, _, _ := gtk.BaseWidget(viewport.Child()).Measure(gtk.OrientationVertical, viewport.Width())

	height := u.window.Height() + wanted - shown
	if limit := u.screenHeight() - screenMargin; limit > minWindowHeight && height > limit {
		height = limit
	}

	if height < minWindowHeight {
		height = minWindowHeight
	}

	if height != u.window.Height() {
		u.window.SetDefaultSize(u.window.Width(), height)
	}
}

// innerScrolled is the scrolled window a preferences page keeps its groups in.
func innerScrolled(page gtk.Widgetter) *gtk.ScrolledWindow {
	for child := gtk.BaseWidget(page).FirstChild(); child != nil; child = gtk.BaseWidget(child).NextSibling() {
		if scrolled, ok := child.(*gtk.ScrolledWindow); ok {
			return scrolled
		}
	}

	return nil
}

// screenHeight is the height of the monitor the window is on, or 0 when it
// cannot be told.
func (u *ui) screenHeight() int {
	surface := u.window.Surface()
	if surface == nil {
		return 0
	}

	monitor := gtk.BaseWidget(u.window).Display().MonitorAtSurface(surface)
	if monitor == nil {
		return 0
	}

	return monitor.Geometry().Height()
}
