// Command carbonate bridges Proton Calendar and Proton Contacts to local
// CalDAV and CardDAV endpoints, so standards-compliant clients can talk to
// Proton.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"

	"github.com/develonrails/carbonate/internal/proton"
	"github.com/develonrails/carbonate/internal/server"
	"github.com/develonrails/carbonate/internal/session"
)

// version is overridden at build time via -ldflags.
var version = "dev"

// errUsage signals that the top-level usage text should be printed.
var errUsage = errors.New("usage")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		if errors.Is(err, errUsage) {
			usage(os.Stderr)
			os.Exit(2)
		}

		fmt.Fprintf(os.Stderr, "carbonate: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}

	switch args[0] {
	case "auth":
		return cmdAuth(ctx, args[1:], out)
	case "serve":
		return cmdServe(ctx, args[1:], out)
	case "calendars":
		return cmdCalendars(ctx, args[1:], out)
	case "event":
		return cmdEvent(ctx, args[1:], out)
	case "contacts":
		return cmdContacts(ctx, args[1:], out)
	case "sessions":
		return cmdSessions(ctx, args[1:], out)
	case "version":
		fmt.Fprintln(out, version)
		return nil
	case "help", "-h", "--help":
		usage(out)
		return nil
	default:
		return fmt.Errorf("unknown command %q", args[0])
	}
}

func usage(w io.Writer) {
	fmt.Fprint(w, `carbonate bridges Proton Calendar, Contacts and Drive to local CalDAV, CardDAV
and WebDAV.

Usage:
  carbonate auth              sign in to Proton in the browser: calendar and contacts
  carbonate auth -drive       the same for Proton Drive
  carbonate serve             serve CalDAV and CardDAV on localhost
  carbonate calendars         list calendars, and optionally their events
  carbonate event put         create or replace an event from iCalendar on stdin
  carbonate event delete      delete an event by its iCalendar UID
  carbonate contacts          list contacts, optionally as vCards
  carbonate sessions          list Proton sessions; -revoke-stale to clear old ones
  carbonate version           print the version

Signing in happens in the browser, on Proton's own page, with whatever second
factor or verification the account asks for. The address can be opened on
another computer too. Once connected, the bridge password is kept; pass
-new-bridge-password to start over.

Environment:
  CARBONATE_BRIDGE_PASSWORD   bridge password, to run unattended
  CARBONATE_APP_VERSION       client version new sessions are created under
  CARBONATE_NO_INVITATIONS    do not mail guests when an event invites them

Run "carbonate <command> -h" for command-specific flags.
`)
}

// cmdAuth performs the interactive Proton login and writes an encrypted
// session to disk, so that "serve" can run unattended afterwards.
func cmdAuth(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("auth", flag.ContinueOnError)
	fs.SetOutput(out)
	path := fs.String("session", "", "path to the session file (default: user config dir)")
	drive := fs.Bool("drive", false, "connect Proton Drive instead of calendar and contacts")
	newBridgePassword := fs.Bool("new-bridge-password", false, "start over with a new bridge password; other stored connections are forgotten")
	keepBridgePassword := fs.Bool("keep-bridge-password", false, "keep the existing bridge password (the default once connected)")

	if err := fs.Parse(reorderArgs(args, authFlagsWithValues)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}

		return err
	}

	// A username used to be required; the browser now says who signs in.
	// One given is still checked against who did.
	if fs.NArg() > 1 {
		return errors.New("auth takes no arguments; you sign in in the browser")
	}
	expected := fs.Arg(0)

	sessionPath, err := resolvePath(*path)
	if err != nil {
		return err
	}

	service, target := proton.CalendarContacts, sessionPath
	if *drive {
		service, target = proton.Drive, session.DrivePath(sessionPath)
	}

	// Calendar and Drive are stored under one bridge password, the one every
	// configured client uses. Once anything is stored it is kept, as the
	// window does, unless starting over is asked for.
	connected := exists(sessionPath) || exists(session.DrivePath(sessionPath))
	keep := (connected || *keepBridgePassword) && !*newBridgePassword

	// Starting over, the old password is still wanted once: to sign the old
	// sessions out at Proton rather than leave them in the account's list.
	// Without it they are left for Proton to expire.
	var oldPassword string
	if *newBridgePassword && connected {
		oldPassword = currentBridgePassword(sessionPath)
	}

	bridgePassword, reused, err := bridgePasswordForAuth(keep)
	if err != nil {
		return err
	}

	if reused {
		if err := checkBridgePassword(sessionPath, bridgePassword); err != nil {
			return err
		}
	}

	// Signing in rewrites a session, so no other process may be holding it.
	guard, err := lockSession(sessionPath)
	if err != nil {
		return err
	}
	defer guard.Release()

	fork, err := proton.BeginFork(ctx, service)
	if err != nil {
		return err
	}

	fmt.Fprintf(out, `This is a third-party application not officially supported by Proton.
You sign in on Proton's own website; carbonate never sees your Proton password.

Open this to sign in — on this computer or another — within ten minutes:

  %s

Waiting for you to sign in… (Ctrl-C to give up)
`, fork.URL)

	openBrowser(fork.URL)

	sess, err := fork.Wait(ctx)
	if errors.Is(err, proton.ErrPaidPlanRequired) {
		return errors.New("Proton only allows calendar and contacts apps like this one on a paid Proton Mail plan; Drive works on any plan: carbonate auth -drive")
	}

	if err != nil {
		return err
	}

	if expected != "" && !strings.EqualFold(expected, sess.Username) {
		fmt.Fprintf(out, "\nNote: you signed in as %s, not %s.\n", sess.Username, expected)
	}

	// Retire the session being replaced. Proton allows only so many, and an
	// abandoned one eventually costs a later session its scope.
	retire := bridgePassword
	if *newBridgePassword {
		retire = oldPassword
	}

	retireOldSession(ctx, target, retire, out)

	// Saved before anything else goes, so that a failure here loses nothing.
	if err := session.Save(target, bridgePassword, sess); err != nil {
		return err
	}

	if *newBridgePassword {
		// The other connection is stored under the old password, which opens
		// nothing any more: signed out, if that password was given, and
		// forgotten. So is the password the window remembered.
		for _, other := range []string{sessionPath, session.DrivePath(sessionPath)} {
			if other == target {
				continue
			}

			retireOldSession(ctx, other, oldPassword, out)
			_ = os.Remove(other)
		}

		_ = session.Forget(sessionPath)
	}

	what := "Calendar and contacts"
	if *drive {
		what = "Drive"
	}

	if reused {
		fmt.Fprintf(out, "\n%s connected as %s. Session written to %s\n\nYour existing bridge password still works; clients need no change.\n",
			what, sess.Username, target)

		return nil
	}

	fmt.Fprintf(out, `
%s connected as %s.

Session written to %s

Bridge password: %s

This is shown once. It encrypts the stored sessions, and your apps will use
it as their password. Store it in your password manager now.
`, what, sess.Username, target, bridgePassword)

	if *drive {
		fmt.Fprintf(out, `
Next, open the Carbonate window: it serves Drive, and puts it in the sidebar
of GNOME Files as Proton Drive. Files can also reach it at

  dav://%s/

signed in with your full Proton email address and the bridge password.
`, defaultAddr)

		return nil
	}

	fmt.Fprintf(out, `
Next, start serving: "carbonate serve", or the switch in the Carbonate window.
Your apps sign in with your full Proton email address and the bridge
password, at

  Calendar   http://%s/caldav/
  Contacts   http://%s/carddav/

unless serve is given a different -addr.
`, defaultAddr, defaultAddr)

	return nil
}

// currentBridgePassword asks for the password everything is stored under
// now, for signing it out when starting over. CARBONATE_BRIDGE_PASSWORD
// answers for it; at a terminal, an empty answer skips it. One that opens
// nothing is no use, and is dropped.
func currentBridgePassword(sessionPath string) string {
	password := os.Getenv("CARBONATE_BRIDGE_PASSWORD")
	if password == "" {
		buf, err := terminalPrompter{}.Password("Current bridge password, to sign out the old connections (Enter to skip): ")
		if err != nil {
			return ""
		}

		password = string(buf)
	}

	if password == "" || checkBridgePassword(sessionPath, password) != nil {
		return ""
	}

	return password
}

func exists(path string) bool {
	_, err := os.Stat(path)

	return err == nil
}

// checkBridgePassword makes sure a kept bridge password opens what is
// stored, before anything is signed in with it.
func checkBridgePassword(sessionPath, bridgePassword string) error {
	for _, p := range []string{sessionPath, session.DrivePath(sessionPath)} {
		if !exists(p) {
			continue
		}

		if _, err := session.Load(p, bridgePassword); err != nil {
			return fmt.Errorf("that bridge password does not open %s (%w); give the right one, or start over with -new-bridge-password", p, err)
		}
	}

	return nil
}

// openBrowser tries to open the sign-in page. Inside the Flatpak, xdg-open
// goes through the portal. Without a desktop it fails quietly: the address
// is printed above, for opening anywhere.
func openBrowser(url string) {
	cmd := exec.Command("xdg-open", url)
	cmd.Stdout, cmd.Stderr = nil, nil

	if err := cmd.Start(); err == nil {
		go func() { _ = cmd.Wait() }()
	}
}

// retireOldSession signs out the session a new sign-in replaces, when it can
// be read. Failing to is not worth stopping a successful sign-in over.
func retireOldSession(ctx context.Context, path, bridgePassword string, out io.Writer) {
	old, err := session.Load(path, bridgePassword)
	if err != nil {
		// No session, or one under another password: nothing to open.
		return
	}

	if err := proton.SignOut(ctx, old); err != nil {
		fmt.Fprintf(out, "Note: the previous Proton session could not be signed out (%v).\n", err)
	}
}

func bridgePasswordForAuth(keep bool) (string, bool, error) {
	if !keep {
		password, err := session.NewBridgePassword()

		return password, false, err
	}

	if password := os.Getenv("CARBONATE_BRIDGE_PASSWORD"); password != "" {
		return password, true, nil
	}

	buf, err := terminalPrompter{}.Password("Existing bridge password: ")
	if err != nil {
		return "", false, err
	}

	if len(buf) == 0 {
		return "", false, errors.New("no bridge password given")
	}

	return string(buf), true, nil
}

// defaultAddr is where serve listens unless told otherwise, and so where auth
// tells a person their apps will find it.
const defaultAddr = "127.0.0.1:8080"

// cmdServe starts the CalDAV and CardDAV endpoints and the Proton event-loop
// poller that keeps the local cache in sync.
func cmdServe(ctx context.Context, args []string, out io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(out)
	addr := fs.String("addr", defaultAddr, "address to listen on (localhost only)")
	path := fs.String("session", "", "path to the session file (default: user config dir)")
	verbose := fs.Bool("log", false, "report every DAV request, and every change Proton sends")
	watch := fs.Duration("watch", 0, "how often to ask Proton whether anything changed, without waiting for a client (0 to leave it to them)")

	if err := fs.Parse(reorderArgs(args, serveFlagsWithValues)); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}

		return err
	}

	sessionPath, err := resolvePath(*path)
	if err != nil {
		return err
	}

	bridgePassword, err := bridgePassword()
	if err != nil {
		return err
	}

	conn, err := resume(ctx, sessionPath, bridgePassword)
	if err != nil {
		return err
	}
	defer conn.Close()

	user, err := conn.Client.GetUser(ctx)
	if err != nil {
		return fmt.Errorf("fetching user: %w", err)
	}

	fmt.Fprintf(out, "Connected as %s.\n", user.Email)

	// The log goes where the banner went, so that watching the bridge needs
	// no second terminal.
	var activity io.Writer
	if *verbose {
		activity = out
	}

	return server.Serve(ctx, conn, server.Options{
		Addr:     *addr,
		Username: user.Email,
		Password: bridgePassword,
		Out:      out,
		Activity: activity,
		Watch:    *watch,
		Paths:    server.PathsFile(sessionPath),
		Contacts: server.ContactsFile(sessionPath),
	})
}

func resolvePath(override string) (string, error) {
	if override != "" {
		return override, nil
	}

	return session.DefaultPath()
}

// connect loads the stored session and resumes it, prompting for the bridge
// password unless CARBONATE_BRIDGE_PASSWORD is set.
func connect(ctx context.Context, pathOverride string) (*proton.Conn, error) {
	sessionPath, err := resolvePath(pathOverride)
	if err != nil {
		return nil, err
	}

	password, err := bridgePassword()
	if err != nil {
		return nil, err
	}

	return resume(ctx, sessionPath, password)
}

// bridgePassword reads the bridge password from the environment, falling back
// to a terminal prompt.
func bridgePassword() (string, error) {
	if p := os.Getenv("CARBONATE_BRIDGE_PASSWORD"); p != "" {
		return p, nil
	}

	buf, err := terminalPrompter{}.Password("Bridge password: ")
	if err != nil {
		return "", err
	}

	return string(buf), nil
}

func resume(ctx context.Context, sessionPath, password string) (*proton.Conn, error) {
	guard, err := lockSession(sessionPath)
	if err != nil {
		return nil, err
	}

	store, err := session.OpenFile(sessionPath, password)
	if err != nil {
		guard.Release()

		return nil, err
	}

	conn, err := proton.Resume(ctx, store)
	if err != nil {
		guard.Release()

		return nil, err
	}

	conn.OnClose(func() { guard.Release() })

	return conn, nil
}

// lockSession claims the session for this process, explaining the refusal in
// terms of what the user can see rather than of file locks.
func lockSession(path string) (*session.Guard, error) {
	guard, err := session.Lock(path)
	if errors.Is(err, session.ErrLocked) {
		return nil, errors.New("carbonate is already running and using this session; stop it first, or point this command at another session with -session")
	}

	return guard, err
}
