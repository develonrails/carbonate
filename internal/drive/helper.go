// Package drive serves Proton Drive as a read-only WebDAV file system.
//
// The Drive SDK, which does Drive's end-to-end encryption, exists only for
// TypeScript and C#, so the work happens in a small Node program,
// drive-helper (see drive-helper/ at the top of the repository). This package
// starts it, hands it the Drive session, stores the tokens it rotates, and
// asks it for listings and file contents over a Unix socket. WebDAV itself —
// what GNOME Files speaks — is served by Go, in fs.go.
package drive

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/develonrails/carbonate/internal/proton"
	"github.com/develonrails/carbonate/internal/session"
)

// readyTimeout is how long the helper gets to reach the Drive root. It
// decrypts the account's keys first, which takes a moment on a slow machine.
const readyTimeout = 90 * time.Second

// Locate finds Node and the helper.
//
// Inside the Flatpak both live under /app. CARBONATE_NODE and
// CARBONATE_DRIVE_HELPER point elsewhere, for running from a checkout; failing
// those, node on the PATH and drive-helper.mjs beside the executable.
func Locate() (node, script string, err error) {
	node, script = os.Getenv("CARBONATE_NODE"), os.Getenv("CARBONATE_DRIVE_HELPER")

	if node == "" {
		if _, err := os.Stat("/app/node/bin/node"); err == nil {
			node = "/app/node/bin/node"
		} else if found, err := exec.LookPath("node"); err == nil {
			node = found
		}
	}

	if script == "" {
		if _, err := os.Stat("/app/lib/carbonate/drive-helper.mjs"); err == nil {
			script = "/app/lib/carbonate/drive-helper.mjs"
		} else if exe, err := os.Executable(); err == nil {
			script = filepath.Join(filepath.Dir(exe), "drive-helper.mjs")
		}
	}

	if node == "" {
		return "", "", errors.New("Node is not available, so Drive cannot be served")
	}

	if _, err := os.Stat(script); err != nil {
		return "", "", fmt.Errorf("the Drive helper is missing (%s)", script)
	}

	return node, script, nil
}

// Config is what Start needs.
type Config struct {
	Node, Script string

	// Session is the Drive session. The helper owns it while it runs.
	Session *session.Session

	// OnSession receives every rotated token, and must store it before
	// returning: Proton has already discarded the previous one.
	OnSession func(uid, refreshToken string)

	// OnSignedOut is called when Proton ends the session.
	OnSignedOut func()

	// Log receives the helper's complaints, one line each.
	Log io.Writer
}

// Helper is a running drive-helper.
type Helper struct {
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	dir    string
	client *http.Client

	done chan struct{}

	mu    sync.Mutex
	fatal string
}

// Start launches the helper and waits until it has reached the Drive root.
func Start(ctx context.Context, cfg Config) (*Helper, error) {
	if cfg.Session == nil {
		return nil, errors.New("no Drive session")
	}

	base, err := socketBase()
	if err != nil {
		return nil, err
	}

	// The socket lives in a directory only this user can enter.
	dir, err := os.MkdirTemp(base, "drive-")
	if err != nil {
		return nil, fmt.Errorf("making a place for the Drive helper's socket: %w", err)
	}

	socket := filepath.Join(dir, "h.sock")

	// A Unix socket's path has room for 107 bytes; a home directory long
	// enough would cut it short, and the helper would listen elsewhere.
	if len(socket) > 100 {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("the path for the Drive helper's socket is too long: %s", socket)
	}

	cmd := command(cfg.Node, cfg.Script, dir, socket)

	stdin, err := cmd.StdinPipe()
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}

	stderr, err := cmd.StderrPipe()
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}

	if err := cmd.Start(); err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("starting the Drive helper: %w", err)
	}

	h := &Helper{
		cmd:   cmd,
		stdin: stdin,
		dir:   dir,
		done:  make(chan struct{}),
		client: &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", socket)
			},
			// GNOME Files asks for several things at once — a listing,
			// thumbnails, a file being opened — and each would otherwise
			// wait for a connection of its own to be made.
			MaxIdleConnsPerHost: 16,
		}},
	}

	ready := make(chan struct{})
	read := make(chan struct{}, 2)

	go func() { h.events(stdout, cfg, ready); read <- struct{}{} }()
	go func() { logLines(stderr, cfg.Log); read <- struct{}{} }()

	// Both pipes are read to the end before Wait, which closes them: a last
	// line — the reason the helper gave up, a rotated token — is not lost.
	go func() {
		<-read
		<-read
		_ = cmd.Wait()
		os.RemoveAll(dir)
		close(h.done)
	}()

	// The session goes over stdin, never argv or the environment, where any
	// process of the same user could read it.
	line, _ := json.Marshal(map[string]string{
		"uid":          cfg.Session.UID,
		"refreshToken": cfg.Session.RefreshToken,
		"keyPassword":  string(cfg.Session.SaltedKeyPassword),

		// The session speaks the version it was created under, here as
		// everywhere else it is resumed. A session that recorded none — one
		// written before carbonate did — would otherwise send an empty
		// header, which Proton refuses.
		"appVersion": proton.VersionFor(cfg.Session.AppVersion),
	})

	if _, err := stdin.Write(append(line, '\n')); err != nil {
		h.Close()
		return nil, fmt.Errorf("handing the Drive helper its session: %w", err)
	}

	timer := time.NewTimer(readyTimeout)
	defer timer.Stop()

	select {
	case <-ready:
		return h, nil
	case <-h.done:
		return nil, fmt.Errorf("the Drive helper stopped: %s", h.reason())
	case <-timer.C:
		h.Close()
		return nil, errors.New("the Drive helper did not reach Proton Drive in time")
	case <-ctx.Done():
		h.Close()
		return nil, ctx.Err()
	}
}

// socketBase is where the socket's directory goes. Inside the Flatpak, the
// one place the helper's own sandbox can be given is the instance's sandbox
// directory (~/.var/app/ID/sandbox), shared by name with --sandbox-expose.
// Outside, the user's runtime directory.
func socketBase() (string, error) {
	if id := os.Getenv("FLATPAK_ID"); id != "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}

		base := filepath.Join(home, ".var", "app", id, "sandbox")
		if err := os.MkdirAll(base, 0o700); err != nil {
			return "", fmt.Errorf("making the sandbox directory: %w", err)
		}

		return base, nil
	}

	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		return dir, nil
	}

	return os.TempDir(), nil
}

// command runs the helper with as little as it needs.
//
// Inside the Flatpak it gets a sandbox of its own, through the portal: no
// D-Bus — so no keyring — none of the app's files or permissions beyond /app,
// an empty environment, and only the folder its socket is in (verified: no
// session bus socket, no ~/.config/gtk-3.0, no keyrings, no session files,
// one environment variable, the socket reachable from both sides). It keeps the
// network, which is where Proton is. The helper bundles third-party npm
// packages; this is what keeps one gone bad from reaching what carbonate can.
//
// Outside, it gets a minimal environment: no session bus address, no
// variables of carbonate's own.
func command(node, script, dir, socket string) *exec.Cmd {
	if os.Getenv("FLATPAK_ID") != "" {
		// --clear-env does not take in --sandbox mode: the helper got the
		// app's whole environment all the same. env -i, inside the new
		// sandbox, is what empties it.
		return exec.Command("flatpak-spawn",
			"--sandbox",
			"--watch-bus",
			"--sandbox-expose="+filepath.Base(dir),
			"/usr/bin/env", "-i",
			"CARBONATE_DRIVE_SOCKET="+socket,
			node, script)
	}

	cmd := exec.Command(node, script)
	cmd.Dir = dir
	cmd.Env = []string{
		"CARBONATE_DRIVE_SOCKET=" + socket,
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + os.Getenv("HOME"),
		"LANG=C.UTF-8",
	}

	return cmd
}

// maxLine is the longest line read from the helper. Its messages are short;
// this is generous, and past it the rest of a line is skipped, not the rest
// of the stream — an unread pipe would stop the helper mid-write.
const maxLine = 1 << 20

func lines(r io.Reader, each func([]byte)) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64<<10), maxLine)

	for scanner.Scan() {
		each(scanner.Bytes())
	}

	// A line too long, or a read error: keep draining so the helper is
	// never blocked writing to a pipe nobody reads.
	_, _ = io.Copy(io.Discard, r)
}

// logLines turns the helper's stderr into log lines of carbonate's own.
func logLines(r io.Reader, w io.Writer) {
	lines(r, func(line []byte) {
		if w != nil {
			fmt.Fprintf(w, "Drive: %s\n", strings.TrimPrefix(string(line), "drive-helper: "))
		}
	})
}

// events reads what the helper reports on stdout.
func (h *Helper) events(stdout io.Reader, cfg Config, ready chan struct{}) {
	signalled := false

	lines(stdout, func(line []byte) {
		var e struct {
			Event        string
			UID          string
			RefreshToken string
			Message      string
		}

		if json.Unmarshal(line, &e) != nil {
			return
		}

		switch e.Event {
		case "ready":
			if !signalled {
				signalled = true
				close(ready)
			}
		case "session":
			if cfg.OnSession != nil && e.UID != "" && e.RefreshToken != "" {
				cfg.OnSession(e.UID, e.RefreshToken)
			}
		case "signedOut":
			if cfg.OnSignedOut != nil {
				cfg.OnSignedOut()
			}
		case "fatal":
			h.mu.Lock()
			h.fatal = e.Message
			h.mu.Unlock()
		}
	})
}

func (h *Helper) reason() string {
	h.mu.Lock()
	defer h.mu.Unlock()

	if h.fatal != "" {
		return h.fatal
	}

	return "it exited without saying why"
}

// Done is closed when the helper has exited.
func (h *Helper) Done() <-chan struct{} { return h.done }

// Close stops the helper: closing stdin asks it to go, and a helper that does
// not is killed.
//
// Close returns once the helper is gone and its last words are read, so no
// rotated token arrives after it — when a disconnect has already removed the
// session it would belong to.
func (h *Helper) Close() {
	h.stdin.Close()

	select {
	case <-h.done:
		return
	case <-time.After(5 * time.Second):
	}

	_ = h.cmd.Process.Signal(syscall.SIGTERM)

	select {
	case <-h.done:
	case <-time.After(2 * time.Second):
		_ = h.cmd.Process.Kill()
		<-h.done
	}
}
