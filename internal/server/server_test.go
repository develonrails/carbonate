package server

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/net/webdav"
)

func reached() (http.Handler, *bool) {
	got := false

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = true

		w.Write([]byte("ok"))
	}), &got
}

func TestAuthenticatedAcceptsCorrectCredentials(t *testing.T) {
	inner, got := reached()

	req := httptest.NewRequest(http.MethodGet, "/caldav/", nil)
	req.SetBasicAuth("user@proton.me", "bridge-password")

	rec := httptest.NewRecorder()
	Authenticated("user@proton.me", "bridge-password", inner).ServeHTTP(rec, req)

	if !*got {
		t.Error("a correct password did not reach the handler")
	}

	if rec.Result().StatusCode != http.StatusOK {
		t.Errorf("status = %d, want 200", rec.Result().StatusCode)
	}
}

// The listener is on loopback without TLS, so this is what stops any other
// process on the machine from reading the calendar.
func TestAuthenticatedRejectsBadCredentials(t *testing.T) {
	cases := map[string]struct{ user, pass string }{
		"wrong password": {"user@proton.me", "guess"},
		"wrong user":     {"someone@else", "bridge-password"},
		"empty password": {"user@proton.me", ""},
		"both empty":     {"", ""},
	}

	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			inner, got := reached()

			req := httptest.NewRequest(http.MethodGet, "/caldav/", nil)
			req.SetBasicAuth(c.user, c.pass)

			rec := httptest.NewRecorder()
			Authenticated("user@proton.me", "bridge-password", inner).ServeHTTP(rec, req)

			if *got {
				t.Error("the handler was reached despite bad credentials")
			}

			if rec.Result().StatusCode != http.StatusUnauthorized {
				t.Errorf("status = %d, want 401", rec.Result().StatusCode)
			}
		})
	}
}

func TestAuthenticatedRejectsMissingCredentials(t *testing.T) {
	inner, got := reached()

	rec := httptest.NewRecorder()
	Authenticated("user@proton.me", "bridge-password", inner).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/caldav/", nil))

	if *got {
		t.Error("an unauthenticated request reached the handler")
	}

	res := rec.Result()

	if res.StatusCode != http.StatusUnauthorized {
		t.Errorf("status = %d, want 401", res.StatusCode)
	}

	// Without this header a client has no way to know it should ask for a
	// password, and simply reports a failure.
	if auth := res.Header.Get("WWW-Authenticate"); !strings.Contains(auth, "Basic") {
		t.Errorf("WWW-Authenticate = %q, want a Basic challenge", auth)
	}
}

func TestEqualComparesFully(t *testing.T) {
	if !Equal("same", "same") {
		t.Error("equal strings compared unequal")
	}

	for _, pair := range [][2]string{
		{"secret", "secrez"},
		{"secret", "secre"},
		{"secret", "secrets"},
		{"", "x"},
		{"x", ""},
	} {
		if Equal(pair[0], pair[1]) {
			t.Errorf("Equal(%q, %q) was true", pair[0], pair[1])
		}
	}
}

func TestIndexNamesBothCollections(t *testing.T) {
	rec := httptest.NewRecorder()
	Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	body, _ := io.ReadAll(rec.Result().Body)

	for _, want := range []string{"/caldav/", "/carddav/"} {
		if !strings.Contains(string(body), want) {
			t.Errorf("the index does not mention %s:\n%s", want, body)
		}
	}
}

// Anything not served must be a clear 404 rather than the index text, or a
// client hunting for a collection would take the reply as success.
func TestIndexIsNotACatchAll(t *testing.T) {
	rec := httptest.NewRecorder()
	Index(rec, httptest.NewRequest(http.MethodGet, "/somewhere-else", nil))

	if rec.Result().StatusCode != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Result().StatusCode)
	}
}

// A client handed only the bare address asks the root whether this is a
// WebDAV server before it will look at anything else. GNOME Online Accounts
// gives up here — it never tries the well-known paths — so a root that stays
// silent about DAV makes every correct answer below it unreachable.
func TestIndexAdvertisesDAVOnOptions(t *testing.T) {
	rec := httptest.NewRecorder()
	Index(rec, httptest.NewRequest(http.MethodOptions, "/", nil))

	result := rec.Result()

	if result.StatusCode != http.StatusNoContent {
		t.Errorf("status = %d, want 204", result.StatusCode)
	}

	dav := result.Header.Get("Dav")

	for _, want := range []string{"1", "3", "calendar-access", "addressbook"} {
		if !strings.Contains(dav, want) {
			t.Errorf("Dav = %q, missing %q", dav, want)
		}
	}
}

// The header belongs on the page too, so that a client which looks at the
// root with GET rather than OPTIONS reaches the same conclusion.
func TestIndexAdvertisesDAVOnGet(t *testing.T) {
	rec := httptest.NewRecorder()
	Index(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if dav := rec.Result().Header.Get("Dav"); dav == "" {
		t.Error("the index page carries no Dav header")
	}
}

func TestRootServesFilesAndStillAnswersOptions(t *testing.T) {
	root := Root(nil, nil)

	rec := httptest.NewRecorder()
	root.ServeHTTP(rec, httptest.NewRequest(http.MethodOptions, "/", nil))

	if dav := rec.Header().Get("Dav"); !strings.Contains(dav, "1") || !strings.Contains(dav, "calendar-access") {
		t.Errorf("OPTIONS / Dav = %q; GNOME Online Accounts needs class 1 there", dav)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest("PROPFIND", "/", nil)
	req.Header.Set("Depth", "1")
	root.ServeHTTP(rec, req)

	if rec.Code != http.StatusMultiStatus {
		t.Errorf("PROPFIND / = %d; GVfs mounts the root as a folder", rec.Code)
	}
}

func TestReadOnlyFilesRefuseWithForbidden(t *testing.T) {
	root := Root(readOnlyFS{webdav.NewMemFS()}, nil)

	for _, method := range []string{http.MethodPut, "MKCOL", http.MethodDelete, "MOVE"} {
		rec := httptest.NewRecorder()
		root.ServeHTTP(rec, httptest.NewRequest(method, "/upload.txt", strings.NewReader("x")))

		if rec.Code != http.StatusForbidden {
			t.Errorf("%s on read-only files = %d, want 403 so GNOME Files says permission denied", method, rec.Code)
		}
	}
}

type readOnlyFS struct{ webdav.FileSystem }

func (readOnlyFS) ReadOnly() bool { return true }
