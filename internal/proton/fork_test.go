package proton

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// sealForkPayload does what the browser does, so that the decryption can be
// checked against it.
func sealForkPayload(t *testing.T, key []byte, plain string) string {
	t.Helper()

	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		t.Fatal(err)
	}

	return base64.StdEncoding.EncodeToString(gcm.Seal(nonce, nonce, []byte(plain), []byte("fork")))
}

func newKey(t *testing.T) []byte {
	t.Helper()

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}

	return key
}

func TestOpenForkPayload(t *testing.T) {
	key := newKey(t)

	got, err := openForkPayload(key, sealForkPayload(t, key, `{"type":"default","keyPassword":"salted-secret"}`))
	if err != nil {
		t.Fatal(err)
	}

	if string(got) != "salted-secret" {
		t.Errorf("key password = %q", got)
	}
}

func TestOpenForkPayloadRefusesWhatItCannotTrust(t *testing.T) {
	key := newKey(t)
	good := sealForkPayload(t, key, `{"keyPassword":"x"}`)

	raw, _ := base64.StdEncoding.DecodeString(good)
	raw[len(raw)-1] ^= 1
	tampered := base64.StdEncoding.EncodeToString(raw)

	for name, c := range map[string]struct {
		key     []byte
		payload string
	}{
		"other key": {newKey(t), good},
		"tampered":  {key, tampered},
		"too short": {key, base64.StdEncoding.EncodeToString([]byte("short"))},
		"not b64":   {key, "%%%"},
		"no key pw": {key, sealForkPayload(t, key, `{"type":"default"}`)},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := openForkPayload(c.key, c.payload); err == nil {
				t.Error("accepted")
			}
		})
	}
}

// fakeForks answers the fork endpoints: a selector, then "not yet" for a
// number of polls, then whatever final is.
func fakeForks(t *testing.T, notYet int, final func(w http.ResponseWriter)) (*httptest.Server, *atomic.Int32) {
	t.Helper()

	var polls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-pm-appversion") == "" {
			t.Errorf("%s without an app version", r.URL.Path)
		}

		switch {
		case r.URL.Path == "/auth/v4/sessions/forks":
			fmt.Fprint(w, `{"Code":1000,"Selector":"sel-1","UserCode":"ABCD2345"}`)
		case r.URL.Path == "/auth/v4/sessions/forks/sel-1":
			if int(polls.Add(1)) <= notYet {
				w.WriteHeader(http.StatusUnprocessableEntity)
				fmt.Fprint(w, `{"Code":2001,"Error":"Invalid selector"}`)

				return
			}

			final(w)
		default:
			t.Errorf("unexpected request %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))

	t.Cleanup(srv.Close)
	t.Setenv("CARBONATE_API_URL", srv.URL)
	t.Setenv("CARBONATE_ACCOUNT_URL", "https://account.example")

	old := forkPollInterval
	forkPollInterval = time.Millisecond
	t.Cleanup(func() { forkPollInterval = old })

	return srv, &polls
}

func TestBeginForkURL(t *testing.T) {
	fakeForks(t, 0, nil)

	for service, want := range map[Service]string{
		CalendarContacts: "app=mail",
		Drive:            "app=drive",
	} {
		f, err := BeginFork(context.Background(), service)
		if err != nil {
			t.Fatal(err)
		}

		if !strings.HasPrefix(f.URL, "https://account.example/desktop/login?"+want+"&pv=3#payload=") {
			t.Errorf("URL = %s", f.URL)
		}

		payload, err := url.QueryUnescape(f.URL[strings.Index(f.URL, "#payload=")+len("#payload="):])
		if err != nil {
			t.Fatal(err)
		}

		parts := strings.Split(payload, ":")
		if len(parts) != 4 || parts[0] != "0" || parts[1] != "ABCD2345" || parts[3] != service.clientID() {
			t.Errorf("payload = %q", payload)
		}

		// The client ID has to contain the app, or the account page refuses.
		if !strings.Contains(service.clientID(), service.app()) {
			t.Errorf("client ID %q does not contain app %q", service.clientID(), service.app())
		}

		if key, err := base64.StdEncoding.DecodeString(parts[2]); err != nil || len(key) != 32 {
			t.Errorf("key in the URL is not 32 bytes of base64")
		}
	}
}

func TestForkWaitsThenReportsPaidPlan(t *testing.T) {
	_, polls := fakeForks(t, 3, func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		fmt.Fprint(w, `{"Code":9200,"Error":"Unlock access by upgrading to any paid Proton Mail plan"}`)
	})

	f, err := BeginFork(context.Background(), CalendarContacts)
	if err != nil {
		t.Fatal(err)
	}

	_, err = f.Wait(context.Background())
	if !errors.Is(err, ErrPaidPlanRequired) {
		t.Fatalf("err = %v, want ErrPaidPlanRequired", err)
	}

	if got := polls.Load(); got != 4 {
		t.Errorf("polled %d times, want 3 not-yet and 1 answer", got)
	}
}

func TestForkWaitStopsWhenCancelled(t *testing.T) {
	fakeForks(t, 1<<30, nil)

	f, err := BeginFork(context.Background(), Drive)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	if _, err := f.Wait(ctx); err == nil {
		t.Fatal("Wait returned a session nobody signed in for")
	}
}

func TestVersionForSession(t *testing.T) {
	t.Setenv("CARBONATE_APP_VERSION", "")

	if got := VersionFor(""); got != defaultAppVersion {
		t.Errorf("old session: %q, want %q", got, defaultAppVersion)
	}

	if got := VersionFor(DriveAppVersion); got != DriveAppVersion {
		t.Errorf("Drive session: %q", got)
	}

	// Proton ties a session to the version it was created under, so the
	// override must not reach one that already exists: it would be refused.
	t.Setenv("CARBONATE_APP_VERSION", "debug@1.0.0")

	if got := VersionFor(DriveAppVersion); got != DriveAppVersion {
		t.Errorf("override reached a stored session: %q", got)
	}

	// A session from before carbonate recorded a version has nothing else to
	// go on, so the override still speaks for those.
	if got := VersionFor(""); got != "debug@1.0.0" {
		t.Errorf("old session with an override: %q", got)
	}
}

// TestOverrideAppliesWhenASessionIsCreated pins the other half: the override
// is for the calendar session being made, which keeps it, so every later use
// agrees with the first. A Drive session keeps its third-party name.
func TestOverrideAppliesWhenASessionIsCreated(t *testing.T) {
	t.Setenv("CARBONATE_APP_VERSION", "")

	if got := Drive.appVersion(); got != DriveAppVersion {
		t.Errorf("Drive: %q, want %q", got, DriveAppVersion)
	}

	if got := CalendarContacts.appVersion(); got != defaultAppVersion {
		t.Errorf("calendar: %q, want %q", got, defaultAppVersion)
	}

	t.Setenv("CARBONATE_APP_VERSION", "debug@1.0.0")

	created := CalendarContacts.appVersion()
	if created != "debug@1.0.0" {
		t.Errorf("calendar created as %q, want the override", created)
	}

	if got := VersionFor(created); got != created {
		t.Errorf("calendar resumed as %q, want %q", got, created)
	}

	// An override meant for the calendar must not have Drive pose as
	// another client.
	if got := Drive.appVersion(); got != DriveAppVersion {
		t.Errorf("Drive created as %q under the calendar override, want %q", got, DriveAppVersion)
	}

	t.Setenv("CARBONATE_DRIVE_APP_VERSION", "linux-mail@1.0.0")
	if got := Drive.appVersion(); got != DriveAppVersion {
		t.Errorf("Drive took %q, which is not a third-party Drive name", got)
	}

	t.Setenv("CARBONATE_DRIVE_APP_VERSION", "external-drive-carbonate@0.2.0-beta")
	if got := Drive.appVersion(); got != "external-drive-carbonate@0.2.0-beta" {
		t.Errorf("Drive: %q", got)
	}
}
