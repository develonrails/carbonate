package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/net/webdav"

	"github.com/develonrails/carbonate/internal/caldav"
	"github.com/develonrails/carbonate/internal/calendar"
	"github.com/develonrails/carbonate/internal/carddav"
	"github.com/develonrails/carbonate/internal/drive"
	"github.com/develonrails/carbonate/internal/proton"
)

// Options are the choices Serve leaves to its caller.
//
// A struct rather than eight parameters: the command line and the GUI both
// call this, and a positional list that long is one where the two quietly
// disagree about which string was the password.
type Options struct {
	// Addr is the address to listen on. Loopback only.
	Addr string

	// Username and Password are what a DAV client must present.
	Username string
	Password string

	// Out receives the banner naming the addresses to connect to.
	Out io.Writer

	// Activity receives a line for every DAV request and for every change
	// Proton reports. It is what `carbonate serve -log` turns on; nil leaves
	// the bridge silent, and a request that failed visible only to the client
	// that received the failure.
	Activity io.Writer

	// Watch is how often to ask Proton whether anything changed, without
	// waiting for a client to ask first. Zero leaves it to the clients.
	//
	// This cannot make a client notice a change any sooner — CalDAV has no
	// way to tell one to come early. It exists so that a change arriving from
	// Proton is visible in Activity even when nothing is connected, and so
	// that the cache is warm when something finally is.
	Watch time.Duration

	// Paths is the file that keeps the addresses of calendars created
	// through carbonate. Empty keeps them only while the process lives.
	Paths string

	// Contacts is the file that keeps what changed in the contacts, for clients
	// to be told. Empty keeps it only while the process lives.
	Contacts string

	// Files is served as WebDAV from the root of the address — Proton Drive,
	// when it is connected. Nil serves an empty folder.
	Files webdav.FileSystem

	// CalendarsOn, if given, switches calendar and contacts on and off while
	// the server keeps running for files: off, their paths answer 503 and
	// Proton is not watched for changes. Nil is always on.
	CalendarsOn func() bool
}

// PathsFile returns where the addresses of calendars created through
// carbonate are kept: beside the session of the account they belong to.
func PathsFile(sessionPath string) string {
	if sessionPath == "" {
		return ""
	}

	return filepath.Join(filepath.Dir(sessionPath), "calendar-paths.json")
}

// ContactsFile returns where what changed in the contacts is kept: beside the
// session as well.
func ContactsFile(sessionPath string) string {
	if sessionPath == "" {
		return ""
	}

	return filepath.Join(filepath.Dir(sessionPath), "contact-changes.json")
}

// Serve runs the CalDAV and CardDAV server until the context is cancelled.
//
// It is shared by the command line and the GUI so that both expose exactly
// the same server rather than two that drift apart.
func Serve(ctx context.Context, conn *proton.Conn, opts Options) error {
	addr, username, password := opts.Addr, opts.Username, opts.Password
	out := opts.Out

	// Every line the bridge logs goes through here, so every line is stamped.
	activity := Stamped(opts.Activity)

	// Without a calendar session — an account that only connected Drive —
	// the calendar paths answer 404, and files are all there is.
	var calendarsHandler, addressBookHandler http.Handler

	if conn != nil {
		calendars := caldav.New(caldav.Logging(caldav.NewStore(conn, activity), activity), activity)

		if opts.Paths != "" {
			// Not worth refusing to start over: every calendar is still
			// served, and only the ones created through carbonate would move.
			if err := calendars.RememberPaths(opts.Paths); err != nil {
				fmt.Fprintf(out, "carbonate: %v\n", err)
			}
		}

		if calendar.TellsGuests() {
			calendars.Schedule(func(ctx context.Context) ([]string, error) { return calendar.Addresses(ctx, conn) })
		}

		addressBook := carddav.New(carddav.NewStore(conn, activity))

		if opts.Contacts != "" {
			report := func(err error) {
				if activity != nil {
					fmt.Fprintf(activity, "contacts: %v\n", err)
				}
			}
			if err := addressBook.RememberChanges(opts.Contacts, report); err != nil {
				fmt.Fprintf(out, "carbonate: %v\n", err)
			}
		}

		go calendars.Watch(ctx, opts.Watch, activity, opts.CalendarsOn)

		calendarsHandler = switchable(calendars.Handler(), opts.CalendarsOn)
		addressBookHandler = switchable(addressBook.Handler(), opts.CalendarsOn)
	}

	guarded := LocalOnly(addr, Authenticated(username, password, Logged(Routes(calendarsHandler, addressBookHandler, opts.Files, activity), activity)))

	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", addr, err)
	}

	server := &http.Server{
		Handler:           guarded,
		ReadHeaderTimeout: 10 * time.Second,
	}

	fmt.Fprintf(out, `
Serving on http://%[1]s — sign in as %[2]s with your bridge password.

  Calendar   http://%[1]s/caldav/
  Contacts   http://%[1]s/carddav/

On GNOME, Settings -> Online Accounts -> Calendar, Contacts and Files sets up
both at once; type the http:// yourself and leave Files empty. Per app:
GNOME Calendar takes Calendars -> Add calendar -> Add from web. GNOME Contacts
has no dialog of its own — see docs/SETUP.md.
`, listener.Addr(), username)

	announce(activity, listener.Addr().String(), opts.Watch)

	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()

	select {
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		fmt.Fprintln(out, "\nShutting down.")

		return server.Shutdown(shutdown)

	case err := <-done:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}

		return err
	}
}

// switchable answers 503 while on says no. Unavailable, not missing: a 404
// could read to a calendar app as the calendar being gone, while this is a
// pause that ends when the switch goes back on.
func switchable(h http.Handler, on func() bool) http.Handler {
	if on == nil {
		return h
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !on() {
			w.Header().Set("Retry-After", "300")
			http.Error(w, "calendar and contacts are switched off in Carbonate", http.StatusServiceUnavailable)

			return
		}

		h.ServeHTTP(w, r)
	})
}

// Routes is what the bridge serves behind its password: both protocols, the
// ways a client given less than their full address finds them, and files
// from the root. A nil calendar or address book handler — only Drive
// connected — leaves its paths answering 404; nil files is an empty folder.
func Routes(calendars, addressBook http.Handler, files webdav.FileSystem, activity io.Writer) http.Handler {
	if calendars == nil {
		calendars = http.NotFoundHandler()
	}

	if addressBook == nil {
		addressBook = http.NotFoundHandler()
	}

	mux := http.NewServeMux()
	mux.Handle("/caldav/", calendars)
	mux.Handle("/carddav/", addressBook)

	// Clients given only a hostname find their way from here.
	mux.Handle("/.well-known/caldav", calendars)
	mux.Handle("/.well-known/carddav", addressBook)
	mux.Handle("/", Root(files, activity))

	return mux
}

// announce opens the log by saying what will and will not appear in it.
//
// An empty log is ambiguous in exactly the wrong way: carbonate only talks to
// Proton when a client asks it to, so a bridge nobody has connected to yet
// looks identical to one that cannot see a thing. Saying so costs two lines
// and answers the question before it is asked.
func announce(activity io.Writer, addr string, watch time.Duration) {
	if activity == nil {
		return
	}

	fmt.Fprintf(activity, "carbonate: serving on %s\n", addr)

	if watch > 0 {
		fmt.Fprintf(activity, "carbonate: checking Proton every %s, and whenever an app asks\n", watch)

		return
	}

	fmt.Fprintln(activity, "carbonate: nothing here until an app connects — carbonate asks Proton only when a client does")
}

// authenticated guards the handler with HTTP basic auth.
//
// The listener is on loopback and unencrypted, so this is not protecting the
// wire — it stops other local processes, and anything a browser can be tricked
// into sending, from reaching your calendar.
//
// Two accounts are accepted: the bridge's own, for everything, and FilesUser
// with FilesPassword, for files only.
func Authenticated(username, password string, next http.Handler) http.Handler {
	filesPassword := FilesPassword(password)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()

		bridge := ok && Equal(user, username) && Equal(pass, password)
		files := ok && Equal(user, FilesUser) && Equal(pass, filesPassword) && !calendarPath(path.Clean("/"+r.URL.Path))

		if !bridge && !files {
			w.Header().Set("WWW-Authenticate", `Basic realm="carbonate", charset="UTF-8"`)
			http.Error(w, "unauthorised", http.StatusUnauthorized)

			return
		}

		next.ServeHTTP(w, r)
	})
}

// FilesUser is who GNOME Files signs in as, through the Proton Drive
// bookmark. Its password is FilesPassword, and it reaches files only.
const FilesUser = "proton-drive"

// FilesPassword is the password for FilesUser, derived from the bridge
// password so that there is nothing more to store.
//
// The bookmark has GNOME Files find its password in the keyring, where GVfs
// hands it to anything that asks GVfs to mount the address. The bridge
// password itself would open the calendars and the address book too, and
// decrypt the stored Proton sessions. This one opens Drive's files and
// nothing else, and the bridge password cannot be worked back out of it.
func FilesPassword(bridgePassword string) string {
	mac := hmac.New(sha256.New, []byte(bridgePassword))
	mac.Write([]byte("carbonate: Proton Drive in GNOME Files"))

	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// calendarPath is what the files-only password does not open.
func calendarPath(p string) bool {
	return p == "/caldav" || p == "/carddav" ||
		strings.HasPrefix(p, "/caldav/") || strings.HasPrefix(p, "/carddav/") ||
		strings.HasPrefix(p, "/.well-known/")
}

// equal compares in constant time, so a wrong password cannot be found one
// character at a time.
func Equal(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// davCompliance is what the root claims to be. The collections below it
// answer with their own, narrower classes; this is the union, because all of
// it is served from this one address — files too, from the root itself.
const davCompliance = "1, 3, calendar-access, addressbook"

// LocalOnly refuses requests that name another host. The bridge listens on
// loopback, but a web page can still reach it through DNS rebinding — a name
// of its own that resolves to 127.0.0.1 — and then the browser sends that
// name as the Host. Every client carbonate is for names the address itself.
func LocalOnly(addr string, next http.Handler) http.Handler {
	listenHost, _, _ := net.SplitHostPort(addr)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}

		host = strings.Trim(host, "[]")

		local := host == "localhost" || host == listenHost
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
			local = true
		}

		if !local {
			http.Error(w, "this bridge only answers to its own address", http.StatusForbidden)

			return
		}

		next.ServeHTTP(w, r)
	})
}

// unsupported are the methods files never take, read-only or not. A property
// change would open the file for writing and upload nothing over it; LOCK on
// a name that is not there creates an empty file, and a lock kept in memory
// protects nothing in a Drive that changes elsewhere. GNOME Files uses none
// of them.
func unsupported(method string) bool {
	switch method {
	case "PROPPATCH", "LOCK", "UNLOCK":
		return true
	}

	return false
}

// changes reports whether a WebDAV method would change something.
func changes(method string) bool {
	switch method {
	// LOCK and UNLOCK change nothing in Drive, but a lock is kept in memory
	// for as long as it says; on files that cannot be written there is
	// nothing for one to protect.
	case http.MethodPut, http.MethodDelete, "MKCOL", "MOVE", "COPY", "PROPPATCH", "LOCK", "UNLOCK":
		return true
	}

	return false
}

// Root serves files from the root of the address, so that GNOME Online
// Accounts, given only the server's address and Files switched on, mounts
// Proton Drive with nothing more to fill in. The CalDAV and CardDAV paths are
// matched first by the mux; only what they do not claim reaches here.
//
// The bare address keeps answering OPTIONS with the full compliance list, and
// a browser asking for it still gets the pointer to the two collections.
func Root(files webdav.FileSystem, activity io.Writer) http.Handler {
	// Without Drive, an empty folder that takes nothing: a MemFS would accept
	// uploads, keep them in memory, and lose them at the next start.
	if files == nil {
		files = &drive.Switch{}
	}

	dav := &webdav.Handler{
		FileSystem: files,
		LockSystem: webdav.NewMemLS(),
		Logger: func(r *http.Request, err error) {
			if err != nil && activity != nil {
				fmt.Fprintf(activity, "Files: %s %s: %v\n", r.Method, r.URL.Path, err)
			}
		},
	}

	readOnly, _ := files.(interface{ ReadOnly() bool })

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" && (r.Method == http.MethodOptions || r.Method == http.MethodGet || r.Method == http.MethodHead) {
			Index(w, r)

			return
		}

		// WebDAV reports a refused upload as 404 Not Found, which GNOME Files
		// shows as the file not existing. A plain 403 reads as what it is.
		if readOnly != nil && readOnly.ReadOnly() && changes(r.Method) {
			http.Error(w, "Proton Drive cannot be changed right now", http.StatusForbidden)

			return
		}

		if unsupported(r.Method) {
			http.Error(w, r.Method+" is not supported here", http.StatusForbidden)

			return
		}

		// The size the client announced goes with the upload, so that one
		// that comes up short is refused instead of stored.
		if r.Method == http.MethodPut && r.ContentLength >= 0 {
			r = r.WithContext(drive.WithSize(r.Context(), r.ContentLength))
		}

		// A body that breaks off — chunks that do not parse, say — ends
		// WebDAV's copy with an error it then ignores, and closes the file
		// as if the upload were whole. Ending the request's context instead
		// is what makes the upload abort.
		if r.Method == http.MethodPut {
			ctx, cancel := context.WithCancelCause(r.Context())
			defer cancel(nil)

			r = r.WithContext(ctx)
			r.Body = &brokenBody{ReadCloser: r.Body, cancel: cancel}
		}

		// Depth: infinity — or no Depth at all, which means the same — would
		// walk the whole of Drive in one request, and ask Proton for every
		// folder in it. RFC 4918 lets a server decline, and clients then ask
		// a level at a time.
		if r.Method == "PROPFIND" {
			if depth := r.Header.Get("Depth"); depth == "" || strings.EqualFold(depth, "infinity") {
				w.Header().Set("Content-Type", "application/xml; charset=utf-8")
				w.WriteHeader(http.StatusForbidden)
				fmt.Fprint(w, `<?xml version="1.0" encoding="utf-8"?><D:error xmlns:D="DAV:"><D:propfind-finite-depth/></D:error>`)

				return
			}
		}

		// Files come from Drive, and in a shared folder from anyone with
		// access to it. Served from the same address as the calendars, an
		// HTML file opened in a browser would run as this origin; a sandbox
		// and no sniffing keep it a file. On every response from here, not
		// only GET's: WebDAV answers POST with the file just the same.
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'")

		// Nothing WebDAV does here needs POST; a form posted across sites
		// is the one way left to make a browser fetch a file with a body.
		if r.Method == http.MethodPost {
			w.Header().Set("Allow", "OPTIONS, GET, HEAD, PROPFIND")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)

			return
		}

		if t, ok := files.(transferer); ok && (r.Method == "COPY" || r.Method == "MOVE") {
			transfer(w, r, t)

			return
		}

		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			// The type Drive knows saves net/http from reading the start of
			// the file to guess it — a download of a whole block, for a HEAD.
			if fi, err := files.Stat(r.Context(), r.URL.Path); err == nil && !fi.IsDir() {
				if typed, ok := fi.(webdav.ContentTyper); ok {
					if ctype, err := typed.ContentType(r.Context()); err == nil && ctype != "" {
						w.Header().Set("Content-Type", ctype)
					}
				}
			}
		}

		dav.ServeHTTP(w, r)
	})
}

// brokenBody ends the request's context when reading the body fails for any
// reason but its end.
type brokenBody struct {
	io.ReadCloser
	cancel context.CancelCauseFunc
}

func (b *brokenBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		b.cancel(err)
	}

	return n, err
}

// transferer moves and copies within the file system, checking first and
// trashing what is replaced only once the rest is known to be possible.
type transferer interface {
	Transfer(ctx context.Context, move bool, from, to string, overwrite bool) (replaced bool, err error)
}

// transfer answers MOVE and COPY as RFC 4918 asks — Destination on this host,
// Overwrite honoured and T when absent, 201 for something new and 204 for
// something replaced — with Drive doing the work. WebDAV's own would trash
// what Overwrite replaces before checking anything else, and copy by reading
// every file and writing it again.
func transfer(w http.ResponseWriter, r *http.Request, t transferer) {
	dest, err := url.Parse(r.Header.Get("Destination"))
	if err != nil || dest.Path == "" {
		http.Error(w, "a "+r.Method+" needs a Destination", http.StatusBadRequest)

		return
	}

	if dest.Host != "" && dest.Host != r.Host {
		http.Error(w, "moving or copying to another server is not done here", http.StatusBadGateway)

		return
	}

	overwrite := !strings.EqualFold(r.Header.Get("Overwrite"), "F")

	replaced, err := t.Transfer(r.Context(), r.Method == "MOVE", r.URL.Path, dest.Path, overwrite)
	if err != nil {
		http.Error(w, err.Error(), davStatus(err))

		return
	}

	if replaced {
		w.WriteHeader(http.StatusNoContent)

		return
	}

	w.WriteHeader(http.StatusCreated)
}

// davStatus is the status RFC 4918 gives a failed change: no parent is a
// conflict, a taken name a failed precondition, the rest forbidden or, when
// Proton failed, a bad gateway.
func davStatus(err error) int {
	switch {
	case errors.Is(err, drive.ErrNoSource):
		return http.StatusNotFound
	case errors.Is(err, drive.ErrNoParent), errors.Is(err, os.ErrNotExist):
		return http.StatusConflict
	case errors.Is(err, os.ErrExist):
		return http.StatusPreconditionFailed
	case errors.Is(err, os.ErrPermission):
		return http.StatusForbidden
	}

	return http.StatusBadGateway
}

// index points a browser, or a curious client, at the two collections.
//
// OPTIONS is answered with the compliance classes, because that is how a
// client given only the bare address decides whether this is a WebDAV server
// at all. A plain page with no Dav header reads as "not a WebDAV server", and
// the client stops there — it never reaches the well-known paths, however
// correct those are. GNOME Online Accounts asks exactly this question first,
// and until it was answered, no amount of correctness further down mattered.
func Index(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)

		return
	}

	if r.Method == http.MethodOptions {
		w.Header().Set("Dav", davCompliance)
		w.Header().Set("Allow", "OPTIONS, GET, HEAD, PROPFIND")
		w.WriteHeader(http.StatusNoContent)

		return
	}

	w.Header().Set("Dav", davCompliance)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, "carbonate\n\nCalDAV:  /caldav/\nCardDAV: /carddav/\n")
}
