//go:build gtk

package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/zalando/go-keyring"

	"github.com/develonrails/carbonate/internal/proton"
	"github.com/develonrails/carbonate/internal/session"
)

// TestMain keeps the tests away from the real keyring and the real Proton:
// signing out goes to an address where nothing listens.
func TestMain(m *testing.M) {
	keyring.MockInit()
	os.Setenv("CARBONATE_API_URL", "http://127.0.0.1:1")

	os.Exit(m.Run())
}

// connected is a bridge with both services stored under password, and that
// password remembered, as the window leaves it after connecting.
func connected(t *testing.T, password string) *bridge {
	t.Helper()

	b := &bridge{path: filepath.Join(t.TempDir(), "auth.json")}
	cal := &session.Session{UID: "c", RefreshToken: "r", Username: "someone@proton.me"}
	drv := &session.Session{UID: "d", RefreshToken: "r", Username: "someone@proton.me"}

	if err := session.Save(b.path, password, cal); err != nil {
		t.Fatal(err)
	}

	if err := session.Save(session.DrivePath(b.path), password, drv); err != nil {
		t.Fatal(err)
	}

	if err := session.Remember(b.path, password); err != nil {
		t.Fatal(err)
	}

	b.password, b.sess, b.driveSess = password, cal, drv

	return b
}

// Disconnecting everything is a pause: the apps given the bridge password
// work again once a service is connected again, without being told a new one.
func TestDisconnectingEverythingKeepsTheBridgePassword(t *testing.T) {
	b := connected(t, "the-apps-have-this")
	ctx := context.Background()

	for _, service := range []proton.Service{proton.Drive, proton.CalendarContacts} {
		if err := b.disconnect(ctx, service); err != nil {
			t.Fatal(err)
		}
	}

	if b.has(proton.CalendarContacts) || b.has(proton.Drive) {
		t.Fatal("a session is still stored after disconnecting both")
	}

	password, fresh, err := b.passwordForConnect()
	if err != nil || fresh || password != "the-apps-have-this" {
		t.Errorf("connecting again in the same run: %q fresh=%v err=%v", password, fresh, err)
	}

	if remembered, found, _ := session.Recall(b.path); !found || remembered != "the-apps-have-this" {
		t.Errorf("the keyring lost the password: %q found=%v", remembered, found)
	}
}

// After a restart with nothing connected the window never asks the keyring
// to unlock anything; connecting again still finds the password there.
func TestConnectingAfterARestartUsesTheRememberedPassword(t *testing.T) {
	b := connected(t, "the-apps-have-this")
	ctx := context.Background()

	for _, service := range []proton.Service{proton.Drive, proton.CalendarContacts} {
		if err := b.disconnect(ctx, service); err != nil {
			t.Fatal(err)
		}
	}

	restarted := &bridge{path: b.path}

	password, fresh, err := restarted.passwordForConnect()
	if err != nil || fresh || password != "the-apps-have-this" {
		t.Errorf("connecting after a restart: %q fresh=%v err=%v", password, fresh, err)
	}
}

// Starting over is the way to a new password, and the only one in the window.
func TestStartingOverMakesANewPassword(t *testing.T) {
	b := connected(t, "the-old-one")

	b.forgetAll()

	password, fresh, err := b.passwordForConnect()
	if err != nil || !fresh || password == "" || password == "the-old-one" {
		t.Errorf("after starting over: %q fresh=%v err=%v", password, fresh, err)
	}
}

// The very first connection makes one.
func TestTheFirstConnectionMakesAPassword(t *testing.T) {
	b := &bridge{path: filepath.Join(t.TempDir(), "auth.json")}

	password, fresh, err := b.passwordForConnect()
	if err != nil || !fresh || password == "" {
		t.Errorf("first connection: %q fresh=%v err=%v", password, fresh, err)
	}
}

// The two switches are independent: the server is wanted while either is on
// and has something connected behind it.
func TestTheServerIsWantedWhileEitherSwitchIsOn(t *testing.T) {
	b := connected(t, "pw")
	b.conn = &proton.Conn{}

	cases := []struct {
		calendars, files bool
		want             bool
	}{
		{true, true, true},
		{true, false, true},
		{false, true, true},
		{false, false, false},
	}

	for _, c := range cases {
		b.setCalendars(c.calendars)
		b.filesOff = !c.files

		if got := b.wantsServer(); got != c.want {
			t.Errorf("calendars %v, files %v: wanted = %v", c.calendars, c.files, got)
		}
	}

	// Drive not connected: its switch alone wants nothing.
	b.driveSess = nil
	b.setCalendars(false)
	b.filesOff = false

	if b.wantsServer() {
		t.Error("files switched on with no Drive connected wanted the server")
	}
}

func TestCalendarsAreServedOnlyWhileRunningAndOn(t *testing.T) {
	b := connected(t, "pw")
	b.conn = &proton.Conn{}

	if b.servingCalendars() {
		t.Error("served before the server runs")
	}

	b.cancel = func() {}

	if !b.servingCalendars() {
		t.Error("not served while running and on")
	}

	b.setCalendars(false)

	if b.servingCalendars() || b.calendarsOn() {
		t.Error("still served after switching off")
	}
}
