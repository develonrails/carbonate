package drive

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/develonrails/carbonate/internal/session"
)

// The test binary plays drive-helper when asked to: Start runs Config.Node
// with Config.Script as its argument, so pointing Node at the test binary and
// Script at a flag brings it back here, speaking the helper's protocol. The
// real helper needs Node and Proton; this needs neither.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "-fake-helper" {
		fakeHelper()

		return
	}

	os.Exit(m.Run())
}

func fakeHelper() {
	in := bufio.NewScanner(os.Stdin)
	if !in.Scan() {
		os.Exit(1)
	}

	var s struct{ UID, RefreshToken, KeyPassword, AppVersion string }
	if json.Unmarshal(in.Bytes(), &s) != nil || s.KeyPassword != "salted" {
		fmt.Println(`{"event":"fatal","message":"bad session on stdin"}`)
		os.Exit(1)
	}

	if os.Getenv("FAKE_HELPER_FAIL") != "" {
		fmt.Println(`{"event":"fatal","message":"Proton refused the session"}`)
		os.Exit(1)
	}

	// Proton rotated the token on the first request.
	fmt.Printf(`{"event":"session","uid":"%s","refreshToken":"rotated"}`+"\n", s.UID)

	socket := os.Getenv("CARBONATE_DRIVE_SOCKET")
	l, err := net.Listen("unix", socket)
	if err != nil {
		os.Exit(1)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/stat", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("path") != "/notes.txt" {
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprint(w, `{"error":"not found"}`)

			return
		}

		fmt.Fprint(w, `{"name":"notes.txt","type":"file","size":11,"mtime":"2026-12-03T12:00:00Z","mime":"text/plain"}`)
	})
	mux.HandleFunc("/list", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"entries":[{"name":"notes.txt","type":"file","size":11,"mtime":"2026-12-03T12:00:00Z"}]}`)
	})
	mux.HandleFunc("/read", func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		fmt.Fprint(w, "hello world"[offset:])
	})

	go func() { _ = http.Serve(l, mux) }()

	fmt.Println(`{"event":"ready"}`)

	// Leave when carbonate closes stdin, as the real helper does.
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Remove(socket)
}

func startFake(t *testing.T, env ...string) (*Helper, *sync.Map, error) {
	t.Helper()

	for _, e := range env {
		k, v, _ := strings.Cut(e, "=")
		t.Setenv(k, v)
	}

	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	stored := &sync.Map{}
	exe, _ := os.Executable()

	h, err := Start(context.Background(), Config{
		Node:      exe,
		Script:    "-fake-helper",
		Session:   &session.Session{UID: "uid-1", RefreshToken: "first", SaltedKeyPassword: []byte("salted"), AppVersion: "external-drive-carbonate@0.1.0"},
		OnSession: func(uid, refresh string) { stored.Store(uid, refresh) },
	})

	return h, stored, err
}

func TestHelperStartsAndStoresTheRotatedToken(t *testing.T) {
	h, stored, err := startFake(t)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()

	// The rotation is reported before ready, so it is stored by now.
	if got, _ := stored.Load("uid-1"); got != "rotated" {
		t.Errorf("stored refresh token = %v, want the rotated one", got)
	}

	e, err := h.Stat(context.Background(), "/notes.txt")
	if err != nil || e.Name != "notes.txt" || e.Size != 11 || e.Mime != "text/plain" {
		t.Fatalf("Stat = %+v, %v", e, err)
	}

	if _, err := h.Stat(context.Background(), "/missing"); !os.IsNotExist(err) {
		t.Errorf("Stat of a missing path: %v, want not-exist", err)
	}

	entries, err := h.List(context.Background(), "/")
	if err != nil || len(entries) != 1 {
		t.Fatalf("List = %v, %v", entries, err)
	}

	r, err := h.Read(context.Background(), "/notes.txt", 6)
	if err != nil {
		t.Fatal(err)
	}

	body, _ := io.ReadAll(r)
	r.Close()

	if string(body) != "world" {
		t.Errorf("Read from 6 = %q", body)
	}
}

func TestHelperStopsWhenClosed(t *testing.T) {
	h, _, err := startFake(t)
	if err != nil {
		t.Fatal(err)
	}

	h.Close()

	select {
	case <-h.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the helper outlived Close")
	}
}

func TestHelperFailureSaysWhy(t *testing.T) {
	_, _, err := startFake(t, "FAKE_HELPER_FAIL=1")
	if err == nil || !strings.Contains(err.Error(), "Proton refused the session") {
		t.Fatalf("err = %v, want the helper's own reason", err)
	}
}
