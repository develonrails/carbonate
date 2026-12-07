package server

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/develonrails/carbonate/internal/drive"
)

// writableDrive is Drive as a map, writable the way the helper is: an upload
// is kept only when it arrived whole and at the size it announced, deleting
// moves to a trash, and a copy is made without reading anything.
type writableDrive struct {
	mu      sync.Mutex
	entries map[string]drive.Entry
	content map[string]string
	trashed []string
	reads   int
}

func newWritableDrive() *writableDrive {
	d := &writableDrive{entries: map[string]drive.Entry{}, content: map[string]string{}}
	d.entries["/"] = drive.Entry{Type: "folder"}
	d.entries["/Docs"] = drive.Entry{Name: "Docs", Type: "folder"}
	d.put("/notes.txt", "hello")

	return d
}

func (d *writableDrive) put(p, content string) {
	d.entries[p] = drive.Entry{Name: path.Base(p), Type: "file", Size: int64(len(content)), Mtime: time.Now()}
	d.content[p] = content
}

func (d *writableDrive) has(p string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()

	_, ok := d.entries[p]

	return ok
}

func (d *writableDrive) Stat(_ context.Context, p string) (drive.Entry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	e, ok := d.entries[p]
	if !ok {
		return drive.Entry{}, os.ErrNotExist
	}

	return e, nil
}

func (d *writableDrive) List(_ context.Context, p string) ([]drive.Entry, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	var out []drive.Entry

	for k, e := range d.entries {
		if k != "/" && path.Dir(k) == p {
			out = append(out, e)
		}
	}

	return out, nil
}

func (d *writableDrive) Read(_ context.Context, p string, offset int64) (io.ReadCloser, error) {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.reads++

	return io.NopCloser(strings.NewReader(d.content[p][offset:])), nil
}

func (d *writableDrive) Write(_ context.Context, p string, size int64, r io.Reader) error {
	buf, err := io.ReadAll(r)
	if err != nil {
		return err
	}

	if size >= 0 && int64(len(buf)) != size {
		return fmt.Errorf("integrity: %d bytes, %d announced", len(buf), size)
	}

	d.mu.Lock()
	defer d.mu.Unlock()

	if _, ok := d.entries[path.Dir(p)]; !ok {
		return os.ErrNotExist
	}

	d.put(p, string(buf))

	return nil
}

func (d *writableDrive) Mkdir(_ context.Context, p string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	if _, ok := d.entries[p]; ok {
		return os.ErrExist
	}

	d.entries[p] = drive.Entry{Name: path.Base(p), Type: "folder"}

	return nil
}

func (d *writableDrive) Move(_ context.Context, from, to string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	e := d.entries[from]
	e.Name = path.Base(to)
	d.entries[to], d.content[to] = e, d.content[from]
	delete(d.entries, from)

	return nil
}

func (d *writableDrive) Copy(_ context.Context, from, to string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	e := d.entries[from]
	e.Name = path.Base(to)
	d.entries[to], d.content[to] = e, d.content[from]

	return nil
}

func (d *writableDrive) Trash(_ context.Context, p string) error {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.trashed = append(d.trashed, p)
	delete(d.entries, p)

	return nil
}

func serveWritable(t *testing.T) (*writableDrive, *httptest.Server) {
	t.Helper()

	d := newWritableDrive()
	sw := &drive.Switch{}
	sw.Set(drive.NewFS(d))

	srv := httptest.NewServer(Root(sw, nil))
	t.Cleanup(srv.Close)

	return d, srv
}

func send(t *testing.T, method, url, body string, header map[string]string) int {
	t.Helper()

	req, _ := http.NewRequest(method, url, strings.NewReader(body))
	for k, v := range header {
		req.Header.Set(k, v)
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	_, _ = io.Copy(io.Discard, res.Body)

	return res.StatusCode
}

func TestUploadsAFileAndReadsItBack(t *testing.T) {
	d, srv := serveWritable(t)

	if code := send(t, http.MethodPut, srv.URL+"/Docs/new.txt", "fresh", nil); code != http.StatusCreated {
		t.Fatalf("PUT = %d, want 201", code)
	}

	if d.content["/Docs/new.txt"] != "fresh" {
		t.Errorf("stored %q", d.content["/Docs/new.txt"])
	}

	res, err := http.Get(srv.URL + "/Docs/new.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()

	if body, _ := io.ReadAll(res.Body); string(body) != "fresh" {
		t.Errorf("GET after PUT = %q", body)
	}
}

// A client that announces more than it sends, then goes away: Drive keeps
// nothing, not the part that arrived.
func TestAnUploadCutShortLeavesNothing(t *testing.T) {
	d, srv := serveWritable(t)

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}

	fmt.Fprintf(conn, "PUT /half.bin HTTP/1.1\r\nHost: %s\r\nContent-Length: 1000\r\n\r\n%s", strings.TrimPrefix(srv.URL, "http://"), strings.Repeat("x", 400))
	time.Sleep(50 * time.Millisecond)
	conn.Close()
	time.Sleep(100 * time.Millisecond)

	if d.has("/half.bin") {
		t.Error("a partial upload was stored")
	}
}

func TestAnUploadIntoNoFolderIsAConflict(t *testing.T) {
	_, srv := serveWritable(t)

	if code := send(t, http.MethodPut, srv.URL+"/Nope/f.txt", "x", nil); code != http.StatusConflict {
		t.Errorf("PUT into a missing folder = %d, want 409", code)
	}
}

func TestFoldersAreMadeOnce(t *testing.T) {
	_, srv := serveWritable(t)

	if code := send(t, "MKCOL", srv.URL+"/New", "", nil); code != http.StatusCreated {
		t.Errorf("MKCOL = %d, want 201", code)
	}

	if code := send(t, "MKCOL", srv.URL+"/New", "", nil); code != http.StatusMethodNotAllowed {
		t.Errorf("MKCOL again = %d, want 405", code)
	}
}

func TestRenamingAndOverwriteRules(t *testing.T) {
	d, srv := serveWritable(t)

	if code := send(t, "MOVE", srv.URL+"/notes.txt", "", map[string]string{"Destination": srv.URL + "/Docs/renamed.txt"}); code != http.StatusCreated {
		t.Fatalf("MOVE = %d, want 201", code)
	}

	if !d.has("/Docs/renamed.txt") || d.has("/notes.txt") {
		t.Error("the move did not land")
	}

	d.put("/other.txt", "other")

	if code := send(t, "MOVE", srv.URL+"/other.txt", "", map[string]string{"Destination": srv.URL + "/Docs/renamed.txt", "Overwrite": "F"}); code != http.StatusPreconditionFailed {
		t.Errorf("MOVE onto a taken name with Overwrite: F = %d, want 412", code)
	}

	// Overwrite: T — what is replaced goes to the trash, not away. GVfs
	// always sends the header; WebDAV here only overwrites when it is there.
	if code := send(t, "MOVE", srv.URL+"/other.txt", "", map[string]string{"Destination": srv.URL + "/Docs/renamed.txt", "Overwrite": "T"}); code != http.StatusNoContent {
		t.Errorf("MOVE onto a taken name = %d, want 204", code)
	}

	if len(d.trashed) != 1 || d.trashed[0] != "/Docs/renamed.txt" {
		t.Errorf("trashed = %v; the replaced file belongs in the trash", d.trashed)
	}
}

func TestDeletingMovesToTheTrash(t *testing.T) {
	d, srv := serveWritable(t)

	if code := send(t, http.MethodDelete, srv.URL+"/notes.txt", "", nil); code != http.StatusNoContent {
		t.Fatalf("DELETE = %d, want 204", code)
	}

	if len(d.trashed) != 1 {
		t.Errorf("trashed = %v", d.trashed)
	}

	if code := send(t, http.MethodDelete, srv.URL+"/", "", nil); code < 400 {
		t.Errorf("DELETE / = %d; the top of Drive cannot go", code)
	}
}

// Proton copies; carbonate reads nothing.
func TestCopyingIsDoneByProton(t *testing.T) {
	d, srv := serveWritable(t)

	if code := send(t, "COPY", srv.URL+"/notes.txt", "", map[string]string{"Destination": srv.URL + "/Docs/copy.txt"}); code != http.StatusCreated {
		t.Fatalf("COPY = %d, want 201", code)
	}

	if d.content["/Docs/copy.txt"] != "hello" || !d.has("/notes.txt") {
		t.Error("the copy did not land, or the original went")
	}

	if d.reads != 0 {
		t.Errorf("COPY read the file %d times; Proton copies it", d.reads)
	}

	if code := send(t, "COPY", srv.URL+"/notes.txt", "", map[string]string{"Destination": srv.URL + "/Docs/copy.txt", "Overwrite": "F"}); code != http.StatusPreconditionFailed {
		t.Errorf("COPY onto a taken name with Overwrite: F = %d, want 412", code)
	}

	if code := send(t, "COPY", srv.URL+"/gone.txt", "", map[string]string{"Destination": srv.URL + "/Docs/x.txt"}); code != http.StatusNotFound {
		t.Errorf("COPY of nothing = %d, want 404", code)
	}

	if code := send(t, "COPY", srv.URL+"/notes.txt", "", map[string]string{"Destination": "http://elsewhere.example/x"}); code != http.StatusBadGateway {
		t.Errorf("COPY to another server = %d, want 502", code)
	}
}

// A property change would open the file for writing and upload nothing over
// it; LOCK on a new name would create it empty.
func TestPropertyChangesAndLocksTouchNothing(t *testing.T) {
	d, srv := serveWritable(t)

	for _, method := range []string{"PROPPATCH", "LOCK", "UNLOCK"} {
		if code := send(t, method, srv.URL+"/notes.txt", `<?xml version="1.0"?><x/>`, nil); code != http.StatusForbidden {
			t.Errorf("%s = %d, want 403", method, code)
		}
	}

	if d.content["/notes.txt"] != "hello" {
		t.Errorf("notes.txt is now %q", d.content["/notes.txt"])
	}

	if code := send(t, "LOCK", srv.URL+"/brand-new.txt", "", nil); code != http.StatusForbidden || d.has("/brand-new.txt") {
		t.Errorf("LOCK on a new name = %d, created=%v", code, d.has("/brand-new.txt"))
	}
}

// What Overwrite: T would replace is only trashed once the move or copy is
// known to be possible. WebDAV's own handling trashed it first.
func TestNothingIsTrashedForAMoveOrCopyThatCannotHappen(t *testing.T) {
	cases := []struct{ method, from, to string }{
		{"MOVE", "/gone.txt", "/notes.txt"},      // a retried move of a file already moved
		{"MOVE", "/", "/Docs"},                   // the top of Drive
		{"MOVE", "/Docs/inner.txt", "/Docs"},     // onto the folder it is in
		{"COPY", "/Docs/inner.txt", "/Docs"},     // the same, copying
		{"COPY", "/", "/Docs"},                   // the top of Drive
		{"COPY", "/Docs", "/Docs/inner.txt"},     // into itself
		{"MOVE", "/notes.txt", "/Missing/x.txt"}, // into no folder
	}

	for _, c := range cases {
		d, srv := serveWritable(t)
		d.put("/Docs/inner.txt", "inside")

		code := send(t, c.method, srv.URL+c.from, "", map[string]string{"Destination": srv.URL + c.to, "Overwrite": "T"})

		if code < 400 {
			t.Errorf("%s %s → %s = %d, want a refusal", c.method, c.from, c.to, code)
		}

		if len(d.trashed) != 0 {
			t.Errorf("%s %s → %s trashed %v", c.method, c.from, c.to, d.trashed)
		}
	}
}

func TestAMoveOfNothingIsNotFound(t *testing.T) {
	_, srv := serveWritable(t)

	if code := send(t, "MOVE", srv.URL+"/gone.txt", "", map[string]string{"Destination": srv.URL + "/notes.txt"}); code != http.StatusNotFound {
		t.Errorf("MOVE of nothing = %d, want 404", code)
	}

	if code := send(t, "MOVE", srv.URL+"/notes.txt", "", map[string]string{"Destination": srv.URL + "/Missing/x.txt"}); code != http.StatusConflict {
		t.Errorf("MOVE into no folder = %d, want 409", code)
	}
}

// Chunks that stop parsing while the connection stays open: WebDAV ignores
// the error and closes the file. The upload must abort, not store a part.
func TestABrokenChunkedUploadStoresNothing(t *testing.T) {
	d, srv := serveWritable(t)

	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	fmt.Fprintf(conn, "PUT /notes.txt HTTP/1.1\r\nHost: %s\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\nZZZ\r\n", strings.TrimPrefix(srv.URL, "http://"))

	buf := make([]byte, 512)
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _ = conn.Read(buf)

	if got := d.content["/notes.txt"]; got != "hello" {
		t.Errorf("notes.txt is now %q; a broken upload replaced it", got)
	}
}

// Bytes that are not UTF-8 would reach the helper as U+FFFD, two names as
// one.
func TestNamesThatAreNotUTF8AreRefused(t *testing.T) {
	d, srv := serveWritable(t)

	if code := send(t, http.MethodPut, srv.URL+"/%FF.txt", "x", nil); code < 400 {
		t.Errorf("PUT of a name that is not UTF-8 = %d", code)
	}

	if len(d.entries) != 3 {
		t.Errorf("something was stored: %v", d.entries)
	}
}
