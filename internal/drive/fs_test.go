package drive

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/webdav"
)

// fakeDrive is a Source over a map: folders list their children, files have
// contents. It counts reads, because how often Proton is asked is the point.
type fakeDrive struct {
	mu      sync.Mutex
	entries map[string]Entry
	content map[string]string
	reads   []int64
	stats   int
}

func newFakeDrive() *fakeDrive {
	when := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	d := &fakeDrive{entries: map[string]Entry{}, content: map[string]string{}}

	d.entries["/"] = Entry{Name: "", Type: "folder", Mtime: when}
	d.folder("/Photos", when)
	d.folder("/caldav", when) // shadowed by carbonate's own endpoint
	d.file("/notes.txt", "hello from proton drive", "text/plain", when)
	d.file("/Photos/cat.png", strings.Repeat("x", 100_000), "image/png", when)

	return d
}

func (d *fakeDrive) folder(p string, when time.Time) {
	d.entries[p] = Entry{Name: p[strings.LastIndex(p, "/")+1:], Type: "folder", Mtime: when}
}

func (d *fakeDrive) file(p, content, mime string, when time.Time) {
	d.entries[p] = Entry{Name: p[strings.LastIndex(p, "/")+1:], Type: "file", Size: int64(len(content)), Mtime: when, Mime: mime}
	d.content[p] = content
}

func (d *fakeDrive) Stat(_ context.Context, p string) (Entry, error) {
	d.mu.Lock()
	d.stats++
	d.mu.Unlock()

	e, ok := d.entries[p]
	if !ok {
		return Entry{}, os.ErrNotExist
	}

	return e, nil
}

func (d *fakeDrive) List(_ context.Context, p string) ([]Entry, error) {
	var out []Entry

	for path, e := range d.entries {
		dir := path[:strings.LastIndex(path, "/")]
		if dir == "" {
			dir = "/"
		}

		if path != "/" && dir == p {
			out = append(out, e)
		}
	}

	return out, nil
}

func (d *fakeDrive) Read(_ context.Context, p string, offset int64) (io.ReadCloser, error) {
	d.mu.Lock()
	d.reads = append(d.reads, offset)
	d.mu.Unlock()

	return io.NopCloser(strings.NewReader(d.content[p][offset:])), nil
}

func serveDrive(t *testing.T, fs webdav.FileSystem) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(&webdav.Handler{FileSystem: fs, LockSystem: webdav.NewMemLS()})
	t.Cleanup(srv.Close)

	return srv
}

func do(t *testing.T, method, url string, header map[string]string) (*http.Response, string) {
	t.Helper()

	req, _ := http.NewRequest(method, url, nil)
	for k, v := range header {
		req.Header.Set(k, v)
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	body, _ := io.ReadAll(res.Body)

	return res, string(body)
}

func TestListsTheRootWithoutCarbonatesOwnNames(t *testing.T) {
	srv := serveDrive(t, NewFS(newFakeDrive()))

	res, body := do(t, "PROPFIND", srv.URL+"/", map[string]string{"Depth": "1"})
	if res.StatusCode != http.StatusMultiStatus {
		t.Fatalf("PROPFIND / = %d", res.StatusCode)
	}

	for _, want := range []string{"/Photos/", "/notes.txt", "text/plain"} {
		if !strings.Contains(body, want) {
			t.Errorf("listing lacks %q", want)
		}
	}

	if strings.Contains(body, "/caldav") {
		t.Error("a Drive folder named caldav is listed, where carbonate's endpoint answers instead")
	}
}

func TestListingDoesNotDownloadAnything(t *testing.T) {
	d := newFakeDrive()
	srv := serveDrive(t, NewFS(d))

	do(t, "PROPFIND", srv.URL+"/Photos/", map[string]string{"Depth": "1"})

	if len(d.reads) != 0 {
		t.Errorf("listing a folder read file contents %d times; the type comes from Drive", len(d.reads))
	}
}

func TestDownloadsAFile(t *testing.T) {
	srv := serveDrive(t, NewFS(newFakeDrive()))

	res, body := do(t, http.MethodGet, srv.URL+"/notes.txt", nil)
	if res.StatusCode != http.StatusOK || body != "hello from proton drive" {
		t.Fatalf("GET = %d %q", res.StatusCode, body)
	}
}

func TestRangeIsOneReadFromTheRightPlace(t *testing.T) {
	d := newFakeDrive()
	srv := serveDrive(t, NewFS(d))

	res, body := do(t, http.MethodGet, srv.URL+"/Photos/cat.png", map[string]string{"Range": "bytes=50000-50009"})
	if res.StatusCode != http.StatusPartialContent || body != strings.Repeat("x", 10) {
		t.Fatalf("ranged GET = %d %q", res.StatusCode, body)
	}

	if len(d.reads) != 1 || d.reads[0] != 50000 {
		t.Errorf("reads = %v, want one starting at 50000", d.reads)
	}
}

func TestRefusesChanges(t *testing.T) {
	srv := serveDrive(t, NewFS(newFakeDrive()))

	for _, method := range []string{http.MethodPut, "MKCOL", http.MethodDelete} {
		res, _ := do(t, method, srv.URL+"/new-thing", nil)
		if res.StatusCode < 400 {
			t.Errorf("%s accepted with %d on a read-only Drive", method, res.StatusCode)
		}
	}

	if !NewFS(newFakeDrive()).ReadOnly() || !(&Switch{}).ReadOnly() {
		t.Error("a read-only Drive does not say so, and the server would let WebDAV answer 404")
	}

	res, _ := do(t, "MOVE", srv.URL+"/notes.txt", map[string]string{"Destination": srv.URL + "/moved.txt"})
	if res.StatusCode < 400 {
		t.Errorf("MOVE accepted with %d", res.StatusCode)
	}
}

func TestMissingIsNotFound(t *testing.T) {
	srv := serveDrive(t, NewFS(newFakeDrive()))

	if res, _ := do(t, http.MethodGet, srv.URL+"/nope.txt", nil); res.StatusCode != http.StatusNotFound {
		t.Errorf("GET of a missing file = %d", res.StatusCode)
	}
}

func TestSwitchIsAnEmptyFolderUntilDriveArrives(t *testing.T) {
	var sw Switch
	srv := serveDrive(t, &sw)

	res, body := do(t, "PROPFIND", srv.URL+"/", map[string]string{"Depth": "1"})
	if res.StatusCode != http.StatusMultiStatus || strings.Count(body, "<D:response>") != 1 {
		t.Fatalf("empty Drive: %d, %d responses", res.StatusCode, strings.Count(body, "<D:response>"))
	}

	sw.Set(NewFS(newFakeDrive()))

	if _, body := do(t, "PROPFIND", srv.URL+"/", map[string]string{"Depth": "1"}); !strings.Contains(body, "notes.txt") {
		t.Error("Drive connected, but the listing did not change")
	}

	sw.Set(nil)

	if res, _ := do(t, http.MethodGet, srv.URL+"/notes.txt", nil); res.StatusCode != http.StatusNotFound {
		t.Errorf("Drive gone, but its file still served: %d", res.StatusCode)
	}
}

func TestListingAFolderAsksOnceNotOncePerFile(t *testing.T) {
	d := newFakeDrive()
	for i := range 200 {
		d.file(fmt.Sprintf("/Photos/%03d.jpg", i), "jpeg", "image/jpeg", time.Now())
	}

	srv := serveDrive(t, NewFS(d))

	res, body := do(t, "PROPFIND", srv.URL+"/Photos/", map[string]string{"Depth": "1"})
	if res.StatusCode != http.StatusMultiStatus || strings.Count(body, "<D:response>") != 202 {
		t.Fatalf("PROPFIND = %d with %d responses", res.StatusCode, strings.Count(body, "<D:response>"))
	}

	// The folder itself is looked up a few times by WebDAV, however full it
	// is; its 201 entries must come from the listing, not one question each.
	if d.stats > 10 {
		t.Errorf("listing 201 entries asked the helper %d times; the listing already said", d.stats)
	}
}

// writableFake takes changes and does nothing with them; the busy count is
// what is tested.
type writableFake struct{ *fakeDrive }

func (writableFake) Write(_ context.Context, _ string, _ int64, r io.Reader) error {
	_, err := io.Copy(io.Discard, r)

	return err
}
func (writableFake) Mkdir(context.Context, string) error        { return nil }
func (writableFake) Move(context.Context, string, string) error { return nil }
func (writableFake) Copy(context.Context, string, string) error { return nil }
func (writableFake) Trash(context.Context, string) error        { return nil }

// Busy is said once when changes start and once when the last one ends, not
// for every change in between.
func TestBusyIsSaidOnceForOverlappingChanges(t *testing.T) {
	fs := NewFS(writableFake{newFakeDrive()})

	var mu sync.Mutex
	var said []bool
	fs.SetOnBusy(func(busy bool) {
		mu.Lock()
		said = append(said, busy)
		mu.Unlock()
	})

	ctx := context.Background()

	up, err := fs.OpenFile(WithSize(ctx, 2), "/new.txt", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		t.Fatal(err)
	}

	if err := fs.Mkdir(ctx, "/Folder", 0o755); err != nil {
		t.Fatal(err)
	}

	if _, err := up.Write([]byte("hi")); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	if len(said) != 1 || !said[0] {
		t.Errorf("while the upload runs: %v, want [true]", said)
	}
	mu.Unlock()

	if err := up.Close(); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(said) != 2 || said[1] {
		t.Errorf("after the last change: %v, want [true false]", said)
	}
}
