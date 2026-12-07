package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/develonrails/carbonate/internal/session"
)

func TestRunVersion(t *testing.T) {
	var out bytes.Buffer

	if err := run(context.Background(), []string{"version"}, &out); err != nil {
		t.Fatalf("run: %v", err)
	}

	if got := strings.TrimSpace(out.String()); got != version {
		t.Errorf("version output = %q, want %q", got, version)
	}
}

func TestRunHelp(t *testing.T) {
	for _, arg := range []string{"help", "-h", "--help"} {
		t.Run(arg, func(t *testing.T) {
			var out bytes.Buffer

			if err := run(context.Background(), []string{arg}, &out); err != nil {
				t.Fatalf("run: %v", err)
			}

			for _, want := range []string{"carbonate auth", "carbonate serve", "CARBONATE_BRIDGE_PASSWORD"} {
				if !strings.Contains(out.String(), want) {
					t.Errorf("help output is missing %q", want)
				}
			}
		})
	}
}

func TestRunNoArgs(t *testing.T) {
	err := run(context.Background(), nil, &bytes.Buffer{})

	if !errors.Is(err, errUsage) {
		t.Errorf("run with no arguments: got %v, want errUsage", err)
	}
}

func TestRunUnknownCommand(t *testing.T) {
	err := run(context.Background(), []string{"frobnicate"}, &bytes.Buffer{})

	if err == nil {
		t.Fatal("unknown command succeeded")
	}

	if !strings.Contains(err.Error(), "frobnicate") {
		t.Errorf("error %q does not name the offending command", err)
	}
}

// "-h" on a subcommand is a request for help, not an error.
func TestSubcommandHelpIsNotAnError(t *testing.T) {
	for _, cmd := range []string{"auth", "serve"} {
		t.Run(cmd, func(t *testing.T) {
			var out bytes.Buffer

			if err := run(context.Background(), []string{cmd, "-h"}, &out); err != nil {
				t.Fatalf("run %s -h: %v", cmd, err)
			}

			if !strings.Contains(out.String(), "-session") {
				t.Errorf("%s -h did not document -session: %q", cmd, out.String())
			}
		})
	}
}

func TestAuthTakesNoMoreThanAnOptionalAddress(t *testing.T) {
	err := run(context.Background(), []string{"auth", "a@proton.me", "b@proton.me"}, &bytes.Buffer{})

	if err == nil || !strings.Contains(err.Error(), "browser") {
		t.Fatalf("err = %v, want one saying signing in happens in the browser", err)
	}
}

// A kept bridge password that does not open what is stored is refused before
// anything is signed in with it.
func TestAuthRefusesAWrongKeptBridgePassword(t *testing.T) {
	dir := t.TempDir()
	sessionPath := filepath.Join(dir, "auth.json")

	if err := session.Save(sessionPath, "the-right-one", &session.Session{UID: "u", RefreshToken: "r"}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CARBONATE_BRIDGE_PASSWORD", "a-wrong-one")

	err := run(context.Background(), []string{"auth", "-session", sessionPath}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "does not open") {
		t.Fatalf("err = %v, want the wrong bridge password refused", err)
	}
}

// Logging in again used to mint a new bridge password, which every client
// already configured with the old one would then reject.
func TestBridgePasswordForAuthCanKeepTheExistingOne(t *testing.T) {
	t.Setenv("CARBONATE_BRIDGE_PASSWORD", "already-in-use")

	got, reused, err := bridgePasswordForAuth(true)
	if err != nil {
		t.Fatalf("bridgePasswordForAuth: %v", err)
	}

	if !reused {
		t.Error("the existing password was not reported as reused")
	}

	if got != "already-in-use" {
		t.Errorf("password = %q, want the existing one", got)
	}
}

func TestBridgePasswordForAuthGeneratesByDefault(t *testing.T) {
	t.Setenv("CARBONATE_BRIDGE_PASSWORD", "already-in-use")

	got, reused, err := bridgePasswordForAuth(false)
	if err != nil {
		t.Fatalf("bridgePasswordForAuth: %v", err)
	}

	if reused {
		t.Error("a fresh login reported reusing a password")
	}

	if got == "already-in-use" {
		t.Error("the environment password was used without being asked for")
	}

	if len(got) < 16 {
		t.Errorf("generated password %q is too short to be a credential", got)
	}
}

// TestMain keeps every test here away from Proton and from the user's own
// configuration: commands that sign in would otherwise start a real sign-in
// and wait for a browser, and resolve the real session path.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "carbonate-cli-test-")
	if err != nil {
		panic(err)
	}

	os.Setenv("XDG_CONFIG_HOME", dir)
	os.Setenv("CARBONATE_API_URL", "http://127.0.0.1:1")
	os.Setenv("CARBONATE_ACCOUNT_URL", "http://127.0.0.1:1")

	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// Starting over asks for the old password only to sign the old sessions out;
// one that opens nothing is dropped, not used.
func TestCurrentBridgePasswordDropsOneThatOpensNothing(t *testing.T) {
	dir := t.TempDir()
	sessionPath := filepath.Join(dir, "auth.json")

	if err := session.Save(sessionPath, "the-right-one", &session.Session{UID: "u", RefreshToken: "r"}); err != nil {
		t.Fatal(err)
	}

	t.Setenv("CARBONATE_BRIDGE_PASSWORD", "a-wrong-one")
	if got := currentBridgePassword(sessionPath); got != "" {
		t.Errorf("a wrong password was kept: %q", got)
	}

	t.Setenv("CARBONATE_BRIDGE_PASSWORD", "the-right-one")
	if got := currentBridgePassword(sessionPath); got != "the-right-one" {
		t.Errorf("the right password was dropped: %q", got)
	}
}
