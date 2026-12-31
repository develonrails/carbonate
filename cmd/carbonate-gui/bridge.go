//go:build gtk

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	"github.com/develonrails/carbonate/internal/drive"
	"github.com/develonrails/carbonate/internal/proton"
	"github.com/develonrails/carbonate/internal/server"
	"github.com/develonrails/carbonate/internal/session"
)

// bridge is the non-visual half of the app: the Proton session and the
// running server. It keeps no GTK types, so the window can be rebuilt or
// replaced without disturbing a live connection.
type bridge struct {
	mu       sync.Mutex
	path     string
	password string
	sess     *session.Session
	conn     *proton.Conn

	// driveSess is the separate Proton Drive session. See session.DrivePath.
	driveSess *session.Session

	cancel context.CancelFunc
	done   chan struct{}
	email  string

	// files is what the server serves at its root. It outlives any one
	// helper: Drive can be connected, lost and restarted while serving.
	files drive.Switch

	// helper serves Drive while the bridge runs; activity is where it logs.
	helper   *drive.Helper
	activity io.Writer

	// driveStarting, driveRun and driveCancel keep to one helper at a time;
	// see startDrive.
	driveStarting bool
	driveRun      int
	driveCancel   context.CancelFunc

	// driveStarted is closed when the start under way has finished, one way
	// or the other; stopDrive waits for it, so no new start overlaps an old
	// helper still on its way out.
	driveStarted chan struct{}

	// stopping is closed when the stop under way has finished.
	stopping chan struct{}

	// sessionWrite keeps the helper's token rotations to one write at a time.
	sessionWrite sync.Mutex

	// onDriveProblem tells the window that Drive stopped working, in words
	// for its row.
	onDriveProblem func(string)

	// calendarsOff keeps calendar and contacts from being served while the
	// server runs for files: the two switches in the window are independent,
	// and the server runs while either is on.
	calendarsOff bool

	// filesOff keeps Drive from being served while the bridge runs, for
	// someone who wants the calendars served but not their files.
	filesOff bool

	// driveFailed is set when Drive stopped working, until the next start;
	// the switch shows it off rather than waiting for a start that is not
	// coming.
	driveFailed bool

	// onDriveChange tells the window the helper started, stopped or began
	// starting, so that its switch can say so.
	onDriveChange func()

	// onDriveBusy tells the window that changes to Drive started, or that
	// all of them finished.
	onDriveBusy func(bool)
}

func newBridge() *bridge {
	path, err := session.DefaultPath()
	if err != nil {
		// Without a config directory there is nowhere to keep a session; the
		// login attempt will say so in a place the user can see.
		path = ""
	}

	return &bridge{path: path}
}

// sessionPath is where the encrypted session lives. It is the key the bridge
// password is remembered under, because the account it belongs to is inside
// the file and cannot be read without that very password.
func (b *bridge) sessionPath() string {
	return b.path
}

// hasSession reports whether anything is stored to unlock.
func (b *bridge) hasSession() bool {
	return b.has(proton.CalendarContacts) || b.has(proton.Drive)
}

// connected reports whether the calendar session is live.
func (b *bridge) connected() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.conn != nil
}

// setCalendars switches calendar and contacts on or off. It does not start or
// stop the server; the window does that, by wantsServer.
func (b *bridge) setCalendars(on bool) {
	b.mu.Lock()
	b.calendarsOff = !on
	b.mu.Unlock()
}

// calendarsOn is the server's switch for calendar and contacts, asked on every
// request to them.
func (b *bridge) calendarsOn() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return !b.calendarsOff
}

// servingCalendars reports whether calendar and contacts are being served now.
func (b *bridge) servingCalendars() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.cancel != nil && b.conn != nil && !b.calendarsOff
}

// wantsServer reports whether anything switched on needs the server: calendar
// and contacts, connected and on, or Drive, connected and on.
func (b *bridge) wantsServer() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return (b.conn != nil && !b.calendarsOff) || (b.driveSess != nil && !b.filesOff)
}

// servable reports whether there is anything to serve: calendars and
// contacts, Drive, or both.
func (b *bridge) servable() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.conn != nil || b.driveSess != nil
}

// clientAccount is the username a client signs in with: the calendar
// account, or with only Drive connected, the Drive one.
func (b *bridge) clientAccount() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.email != "" {
		return b.email
	}

	if b.driveSess != nil {
		return b.driveSess.Username
	}

	return ""
}

// connectService signs in to one Proton service through the browser and
// stores the session. onURL receives the sign-in address as soon as there is
// one, to be opened; the call then waits for the person to finish there.
//
// The first connection also makes the bridge password, which every later one
// shares: a calendar app is given one password, whichever services are on.
// fresh reports that it was just made, so the window can show and remember it.
//
// A bridge password stays once made, also when everything is disconnected
// and the window is closed: the apps given it keep working the moment a
// service is connected again. Only starting over makes a new one.
func (b *bridge) connectService(ctx context.Context, service proton.Service, onURL func(string)) (fresh bool, err error) {
	if b.path == "" {
		return false, errors.New("no configuration directory to store the session in")
	}

	fork, err := proton.BeginFork(ctx, service)
	if err != nil {
		return false, err
	}

	onURL(fork.URL)

	sess, err := fork.Wait(ctx)
	if err != nil {
		return false, err
	}

	password, fresh, err := b.passwordForConnect()
	if err != nil {
		return false, err
	}

	path := b.pathFor(service)

	// A session this replaces would otherwise stay in the account's list of
	// signed-in devices until Proton expires it.
	if old, err := session.Load(path, password); err == nil {
		_ = proton.SignOut(ctx, old)
	}

	if err := session.Save(path, password, sess); err != nil {
		return false, err
	}

	b.mu.Lock()
	b.password = password

	if service == proton.Drive {
		b.driveSess = sess
	} else {
		b.sess = sess
	}
	b.mu.Unlock()

	if service == proton.Drive {
		// A helper still running holds the old session — or none, signed
		// out by Proton. The new one needs a helper of its own.
		b.stopDrive()
		go b.startDrive()

		return fresh, nil
	}

	return fresh, b.connect(ctx)
}

// passwordForConnect is the bridge password a new connection is stored
// under: the one in use, else the one the keyring still holds — the window
// started with nothing connected, so the keyring was never asked — else a
// new one, reported as fresh.
func (b *bridge) passwordForConnect() (password string, fresh bool, err error) {
	b.mu.Lock()
	password = b.password
	b.mu.Unlock()

	if password != "" {
		return password, false, nil
	}

	if remembered, found, err := session.Recall(b.path); err == nil && found && remembered != "" {
		return remembered, false, nil
	}

	password, err = session.NewBridgePassword()

	return password, err == nil, err
}

// pathFor is where a service's session is kept.
func (b *bridge) pathFor(service proton.Service) string {
	if service == proton.Drive {
		return session.DrivePath(b.path)
	}

	return b.path
}

// has reports whether a service has a stored session, working or not.
func (b *bridge) has(service proton.Service) bool {
	if b.path == "" {
		return false
	}

	_, err := os.Stat(b.pathFor(service))

	return err == nil
}

// open decrypts whichever sessions are stored. It reaches nothing over the
// network, so its only failure that matters is a wrong bridge password.
func (b *bridge) open(bridgePassword string) error {
	var mail, drive *session.Session

	for _, service := range []proton.Service{proton.CalendarContacts, proton.Drive} {
		if !b.has(service) {
			continue
		}

		sess, err := session.Load(b.pathFor(service), bridgePassword)
		if err != nil {
			return err
		}

		if service == proton.Drive {
			drive = sess
		} else {
			mail = sess
		}
	}

	b.mu.Lock()
	b.sess, b.driveSess, b.password = mail, drive, bridgePassword
	b.mu.Unlock()

	return nil
}

// checkDrive confirms the Drive session still works. Nothing uses it yet
// beyond showing whether it is connected; resuming it refreshes the token,
// which is stored as it rotates.
func (b *bridge) checkDrive(ctx context.Context) error {
	b.mu.Lock()
	sess, password, running := b.driveSess, b.password, b.helper != nil
	b.mu.Unlock()

	// Two processes refreshing one session strand each other: while the
	// helper runs, it is the one that keeps the session alive.
	if sess == nil || running {
		return nil
	}

	conn, err := proton.Resume(ctx, session.NewFile(session.DrivePath(b.path), password, sess))
	if err != nil {
		return err
	}

	conn.Close()

	return nil
}

// disconnect signs a service out at Proton and forgets it here. The bridge
// password stays, in memory and in the keyring, even with nothing left: it
// opens nothing until a service is connected again, and then every app that
// was given it works again without being told anything new. A fresh one
// meant re-entering it everywhere for what was meant as a pause.
func (b *bridge) disconnect(ctx context.Context, service proton.Service) error {
	if service == proton.CalendarContacts {
		b.stop()
	} else {
		// The helper holds the newest token; stop it before signing out with
		// what it last stored.
		b.stopDrive()
	}

	b.mu.Lock()
	sess := b.sess
	if service == proton.Drive {
		sess = b.driveSess
		b.driveSess = nil
	} else {
		if b.conn != nil {
			b.conn.Close()
		}

		b.sess, b.conn, b.email = nil, nil, ""
	}
	b.mu.Unlock()

	// Signing out is a courtesy to the account's session list. A session
	// Proton already ended cannot be signed out, and is no reason to keep
	// it here.
	if sess != nil {
		_ = proton.SignOut(ctx, sess)
	}

	if err := os.Remove(b.pathFor(service)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	return nil
}

// forgetAll drops every stored session without asking Proton, for the person
// who has lost the bridge password and so cannot open them to sign out.
func (b *bridge) forgetAll() {
	b.stop()

	for _, service := range []proton.Service{proton.CalendarContacts, proton.Drive} {
		_ = os.Remove(b.pathFor(service))
	}

	_ = session.Forget(b.path)

	b.mu.Lock()
	b.sess, b.driveSess, b.conn, b.email, b.password = nil, nil, nil, "", ""
	b.mu.Unlock()
}

// driveAccount is the address the Drive session belongs to.
func (b *bridge) driveAccount() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.driveSess == nil {
		return ""
	}

	return b.driveSess.Username
}

// currentPassword is the bridge password, once there is one.
func (b *bridge) currentPassword() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.password
}

// connect resumes the Proton session, storing rotated tokens as it goes.
func (b *bridge) connect(ctx context.Context) error {
	b.mu.Lock()
	sess, password := b.sess, b.password
	b.mu.Unlock()

	if sess == nil {
		return nil
	}

	conn, err := proton.Resume(ctx, session.NewFile(b.path, password, sess))
	if err != nil {
		return err
	}

	user, err := conn.Client.GetUser(ctx)
	if err != nil {
		conn.Close()

		return fmt.Errorf("fetching account: %w", err)
	}

	b.mu.Lock()
	b.conn, b.email = conn, user.Email
	b.mu.Unlock()

	return nil
}

func (b *bridge) account() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.email
}

func (b *bridge) running() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.cancel != nil
}

// start serves CalDAV and CardDAV until stop is called.
//
// activity receives the server's log, which the window shows: someone running
// the window has no terminal to read it in. watch is how often to ask Proton
// whether anything changed, so that the log says something even when no client
// is connected.
func (b *bridge) start(address string, activity io.Writer, watch time.Duration) error {
	b.mu.Lock()

	if b.conn == nil && b.driveSess == nil {
		b.mu.Unlock()

		return errors.New("not connected to Proton yet")
	}

	if b.cancel != nil {
		b.mu.Unlock()

		return errors.New("already serving")
	}

	conn, email, password := b.conn, b.email, b.password

	// With only Drive connected, its account is the one clients sign in as.
	if email == "" && b.driveSess != nil {
		email = b.driveSess.Username
	}
	paths, changes := server.PathsFile(b.path), server.ContactsFile(b.path)
	b.activity = activity

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	b.cancel, b.done = cancel, done
	b.mu.Unlock()

	// Give Serve a moment to bind, so a busy port is reported here rather
	// than appearing to start and then vanishing.
	failed := make(chan error, 1)

	go func() {
		defer close(done)

		failed <- server.Serve(ctx, conn, server.Options{
			Addr:     address,
			Username: email,
			Password: password,
			Out:      io.Discard,
			Activity: activity,
			Watch:    watch,
			Paths:    paths,
			Contacts: changes,
			Files:    &b.files,

			CalendarsOn: b.calendarsOn,
		})
	}()

	select {
	case err := <-failed:
		b.mu.Lock()
		b.cancel, b.done = nil, nil
		b.mu.Unlock()

		cancel()

		if err == nil {
			return errors.New("the server stopped immediately")
		}

		return err

	case <-afterBind():
		go b.startDrive()

		return nil
	}
}

// startDrive starts the Drive helper, if Drive is connected and the bridge
// is serving. While it runs, the helper owns the Drive session: every token
// Proton rotates comes back here and is stored before anything else happens.
//
// Only one helper may hold a session: two would refresh the same token and
// sign each other out. driveRun counts starts and stops, so a start that
// finishes after a stop — or after another start — knows it lost, and goes.
func (b *bridge) startDrive() {
	b.mu.Lock()
	sess, serving, activity := b.driveSess, b.cancel != nil, b.activity

	if sess == nil || !serving || b.filesOff || b.helper != nil || b.driveStarting {
		b.mu.Unlock()

		return
	}

	b.driveStarting = true
	b.driveFailed = false
	b.driveRun++
	run := b.driveRun

	ctx, cancel := context.WithCancel(context.Background())
	b.driveCancel = cancel

	started := make(chan struct{})
	b.driveStarted = started
	b.mu.Unlock()

	b.driveChanged()

	defer close(started)

	defer func() {
		b.mu.Lock()
		if b.driveRun == run {
			b.driveStarting = false
			b.driveCancel = nil
		}
		b.mu.Unlock()
		cancel()

		b.driveChanged()
	}()

	node, script, err := drive.Locate()
	if err != nil {
		b.driveProblem(err.Error())

		return
	}

	path := session.DrivePath(b.path)
	signedOut := false

	h, err := drive.Start(ctx, drive.Config{
		Node:    node,
		Script:  script,
		Session: sess,
		OnSession: func(uid, refreshToken string) {
			b.mu.Lock()
			password, current := b.password, b.driveSess == sess
			b.mu.Unlock()

			// After a disconnect the session file is gone, and must stay
			// gone: a late rotation is not a reason to write it back.
			if !current {
				return
			}

			b.sessionWrite.Lock()
			defer b.sessionWrite.Unlock()

			if err := session.NewFile(path, password, sess).Update(uid, refreshToken); err != nil {
				fmt.Fprintf(activity, "Drive: could not store the refreshed session: %v\n", err)
			}
		},
		OnSignedOut: func() {
			b.mu.Lock()
			signedOut = true
			b.mu.Unlock()

			b.driveProblem("Proton has ended this connection. Connect again.")
		},
		Log: activity,
	})
	if err != nil {
		if ctx.Err() == nil {
			b.driveProblem(err.Error())
		}

		return
	}

	b.mu.Lock()
	if b.driveRun != run || b.cancel == nil || b.driveSess != sess {
		// Stopped, disconnected or started again while this one started.
		b.mu.Unlock()
		h.Close()

		return
	}

	b.helper = h
	fs := drive.NewFS(h)
	fs.SetOnBusy(b.driveBusy)
	b.files.Set(fs)
	b.mu.Unlock()

	fmt.Fprintln(activity, "Drive: serving your files")

	go func() {
		<-h.Done()

		b.mu.Lock()
		unexpected := b.helper == h
		if unexpected {
			b.helper = nil
			b.files.Set(nil)
		}
		quiet := signedOut
		b.mu.Unlock()

		if unexpected {
			b.driveChanged()
		}

		// Signed out by Proton, the helper leaves on purpose, and its row
		// already says why.
		if unexpected && !quiet {
			b.driveProblem("Drive stopped unexpectedly. Turn Serve to Files off and on to try again.")
		}
	}()
}

// stopDrive stops the helper, or one still starting. The session it leaves
// behind is the one it last reported, already stored.
func (b *bridge) stopDrive() {
	b.mu.Lock()
	h, cancel, started := b.helper, b.driveCancel, b.driveStarted
	b.helper, b.driveCancel = nil, nil
	b.driveStarting = false
	b.driveRun++
	b.files.Set(nil)
	b.mu.Unlock()

	if cancel != nil {
		cancel()
	}

	// A start under way closes its helper when it sees it lost; wait for
	// that, so whatever starts next is the only one on the session.
	if started != nil {
		select {
		case <-started:
		case <-time.After(15 * time.Second):
		}
	}

	if h != nil {
		h.Close()
	}

	b.driveChanged()
}

// serveFiles says whether Drive is served while the bridge runs, and starts
// or stops the helper to match. It can take as long as stopDrive does, so it
// is not called on GTK's thread.
func (b *bridge) serveFiles(on bool) {
	b.mu.Lock()
	b.filesOff = !on
	activity, wasServing := b.activity, b.helper != nil
	b.mu.Unlock()

	if on {
		b.startDrive()

		return
	}

	b.stopDrive()

	if wasServing && activity != nil {
		fmt.Fprintln(activity, "Drive: no longer serving your files")
	}
}

// filesState is what the Drive switch shows.
type filesState struct {
	// serving: the helper is up. starting: it is on its way.
	serving, starting bool

	// due: nothing runs yet, but a start is coming — the bridge is up, Drive
	// is connected and wanted, and nothing has failed.
	due bool
}

func (b *bridge) filesState() filesState {
	b.mu.Lock()
	defer b.mu.Unlock()

	return filesState{
		serving:  b.helper != nil,
		starting: b.driveStarting,
		due:      b.helper == nil && !b.driveStarting && b.cancel != nil && b.driveSess != nil && !b.filesOff && !b.driveFailed,
	}
}

// setOnDriveChange says who hears that the helper started or stopped. Called
// from GTK's thread, like setOnDriveProblem.
func (b *bridge) setOnDriveChange(f func()) {
	b.mu.Lock()
	b.onDriveChange = f
	b.mu.Unlock()
}

// setOnDriveBusy says who hears that changes started or all finished.
func (b *bridge) setOnDriveBusy(f func(bool)) {
	b.mu.Lock()
	b.onDriveBusy = f
	b.mu.Unlock()
}

func (b *bridge) driveBusy(busy bool) {
	b.mu.Lock()
	notify := b.onDriveBusy
	b.mu.Unlock()

	if notify != nil {
		notify(busy)
	}
}

// driveChanged is called without the lock held, from whichever goroutine
// started or stopped the helper.
func (b *bridge) driveChanged() {
	b.mu.Lock()
	notify := b.onDriveChange
	b.mu.Unlock()

	if notify != nil {
		notify()
	}
}

// setOnDriveProblem says where Drive's troubles should be shown. Called from
// GTK's thread while the bridge's own goroutines may be reading it.
func (b *bridge) setOnDriveProblem(f func(string)) {
	b.mu.Lock()
	b.onDriveProblem = f
	b.mu.Unlock()
}

// driveProblem is called from the goroutine that hit the trouble — a start,
// a sign-out, the helper's watcher — while start() may be writing both of
// these under the lock, so they are read under it too. Neither is called with
// it held: the window's end of onDriveProblem hands over to GTK's thread.
func (b *bridge) driveProblem(message string) {
	b.mu.Lock()
	activity, notify := b.activity, b.onDriveProblem
	b.driveFailed = true
	b.mu.Unlock()

	if activity != nil {
		fmt.Fprintf(activity, "Drive: %s\n", message)
	}

	if notify != nil {
		notify(message)
	}
}

// A stop while another is under way waits for that one, so that Quit, say,
// does not exit while the helper is still handing over its last token.
func (b *bridge) stop() {
	b.mu.Lock()
	if stopping := b.stopping; stopping != nil {
		b.mu.Unlock()
		<-stopping

		return
	}

	stopping := make(chan struct{})
	b.stopping = stopping
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		b.stopping = nil
		b.mu.Unlock()
		close(stopping)
	}()

	b.stopDrive()

	b.mu.Lock()
	cancel, done := b.cancel, b.done
	b.cancel, b.done = nil, nil
	b.mu.Unlock()

	if cancel == nil {
		return
	}

	cancel()

	if done != nil {
		<-done
	}
}
