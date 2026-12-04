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
	"time"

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

	// The socket lives in a directory only this user can enter. The runtime
	// directory is per-user already, and inside the Flatpak per-app.
	dir, err := os.MkdirTemp(os.Getenv("XDG_RUNTIME_DIR"), "carbonate-drive-")
	if err != nil {
		return nil, fmt.Errorf("making a place for the Drive helper's socket: %w", err)
	}

	socket := filepath.Join(dir, "helper.sock")

	cmd := exec.Command(cfg.Node, cfg.Script)
	cmd.Env = append(os.Environ(), "CARBONATE_DRIVE_SOCKET="+socket)
	cmd.Stderr = prefixed(cfg.Log)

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
	go h.events(stdout, cfg, ready)

	go func() {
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
		"appVersion":   cfg.Session.AppVersion,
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

// events reads what the helper reports on stdout.
func (h *Helper) events(stdout io.Reader, cfg Config, ready chan struct{}) {
	scanner := bufio.NewScanner(stdout)
	signalled := false

	for scanner.Scan() {
		var e struct {
			Event        string
			UID          string
			RefreshToken string
			Message      string
		}

		if json.Unmarshal(scanner.Bytes(), &e) != nil {
			continue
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
	}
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
func (h *Helper) Close() {
	h.stdin.Close()

	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		_ = h.cmd.Process.Kill()
		<-h.done
	}
}

// prefixed turns the helper's stderr into log lines of carbonate's own.
func prefixed(w io.Writer) io.Writer {
	if w == nil {
		return io.Discard
	}

	r, pw := io.Pipe()

	go func() {
		scanner := bufio.NewScanner(r)
		for scanner.Scan() {
			line := strings.TrimPrefix(scanner.Text(), "drive-helper: ")
			fmt.Fprintf(w, "Drive: %s\n", line)
		}
	}()

	return pw
}
