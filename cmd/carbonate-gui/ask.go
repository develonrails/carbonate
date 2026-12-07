//go:build gtk

package main

import (
	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/core/glib"
)

// fail reports what went wrong, in full.
//
// Not a toast: a toast has one line, and an error is most useful in exactly
// the part a line cuts off. A dialog also stays until it has been read.
func (u *ui) fail(heading string, err error) {
	message := err.Error()

	glib.IdleAdd(func() {
		dialog := adw.NewAlertDialog(heading, message)
		dialog.AddResponse("close", "Close")
		dialog.SetDefaultResponse("close")
		dialog.SetCloseResponse("close")
		dialog.Present(u.window)
	})
}
