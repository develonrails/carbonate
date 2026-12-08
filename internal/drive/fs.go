package drive

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/webdav"
)

// Reserved are the top-level names carbonate's own endpoints answer to. Drive
// is served from the root of the address so that GNOME Online Accounts finds
// it with no Files address of its own, which means a folder of the same name
// at the top of Drive cannot be reached there. It is left out of the listing
// rather than shown as something that cannot be opened.
var Reserved = map[string]bool{"caldav": true, "carddav": true, ".well-known": true}

// errReadOnly answers every attempt to change what cannot be changed. WebDAV
// reports it as 403 Forbidden, and GNOME Files as "permission denied".
var errReadOnly = os.ErrPermission

// FS is Drive as a webdav.FileSystem: read-only, unless its Source is also a
// Writer.
type FS struct {
	src Source

	// known holds what the last listings said about each path. WebDAV
	// answers a listing by opening every entry in it one by one; without
	// this, a folder of a thousand files would be a thousand more questions
	// to the helper, each with an answer already in hand.
	mu    sync.Mutex
	known map[string]knownEntry

	// busy counts changes in progress; onBusy hears when that goes from
	// none to some and back, for a status that says something is under way.
	busyMu sync.Mutex
	busy   int
	onBusy func(bool)
}

// SetOnBusy says who hears that changes started or all finished. Set before
// the file system is served.
func (f *FS) SetOnBusy(on func(busy bool)) { f.onBusy = on }

func (f *FS) begin() {
	f.busyMu.Lock()
	f.busy++
	first := f.busy == 1
	f.busyMu.Unlock()

	if first && f.onBusy != nil {
		f.onBusy(true)
	}
}

func (f *FS) end() {
	f.busyMu.Lock()
	f.busy--
	last := f.busy == 0
	f.busyMu.Unlock()

	if last && f.onBusy != nil {
		f.onBusy(false)
	}
}

type knownEntry struct {
	e    Entry
	seen time.Time
}

// knownFor is how long a listing's answer stands in for asking again. Short,
// because Drive can change underneath: the helper's own listings follow
// Proton's events, these follow the helper.
const knownFor = 5 * time.Second

// NewFS serves src.
func NewFS(src Source) *FS { return &FS{src: src, known: map[string]knownEntry{}} }

func (f *FS) remember(dir string, entries []Entry) {
	now := time.Now()

	f.mu.Lock()
	defer f.mu.Unlock()

	// Old answers are swept as new ones come in, so the map stays the size
	// of what was recently looked at.
	for p, k := range f.known {
		if now.Sub(k.seen) > knownFor {
			delete(f.known, p)
		}
	}

	for _, e := range entries {
		if validName(e.Name) {
			f.known[path.Join(dir, e.Name)] = knownEntry{e: e, seen: now}
		}
	}
}

// forget drops what is known of p and everything beneath it, after a change:
// a listing's answer from before it is no longer true.
func (f *FS) forget(paths ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()

	for k := range f.known {
		for _, p := range paths {
			if k == p || strings.HasPrefix(k, strings.TrimSuffix(p, "/")+"/") {
				delete(f.known, k)
			}
		}
	}
}

func (f *FS) recall(p string) (Entry, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	k, ok := f.known[p]
	if !ok || time.Since(k.seen) > knownFor {
		return Entry{}, false
	}

	return k.e, true
}

func (f *FS) stat(ctx context.Context, p string) (Entry, error) {
	if e, ok := f.recall(p); ok {
		return e, nil
	}

	return f.src.Stat(ctx, p)
}

func clean(name string) string {
	return path.Clean("/" + name)
}

// validName keeps out what cannot be a path segment. Names in Drive are
// end-to-end encrypted, so Proton cannot check them, and a folder called ".."
// would send a WebDAV client walking the tree round in circles. The helper
// leaves these out too; this does not rely on it.
func validName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

func reserved(name string) bool {
	top, _, _ := strings.Cut(strings.TrimPrefix(clean(name), "/"), "/")

	return Reserved[top]
}

func (f *FS) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	if reserved(name) || !utf8.ValidString(name) {
		return nil, os.ErrNotExist
	}

	e, err := f.stat(ctx, clean(name))
	if err != nil {
		return nil, err
	}

	if clean(name) == "/" {
		e.Name = "/"
	}

	return info{e}, nil
}

func (f *FS) OpenFile(ctx context.Context, name string, flag int, _ os.FileMode) (webdav.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0 {
		return f.create(ctx, name, flag)
	}

	fi, err := f.Stat(ctx, name)
	if err != nil {
		return nil, err
	}

	// The request's own context: a client that hangs up ends what it asked
	// the helper for, rather than leaving it to run to the end of the file.
	return &file{fs: f, ctx: ctx, path: clean(name), info: fi.(info)}, nil
}

// ReadOnly tells the server to refuse changes before they reach WebDAV, which
// would otherwise report a refused upload as 404 Not Found.
func (f *FS) ReadOnly() bool { return f.writer() == nil }

func (f *FS) writer() Writer {
	w, _ := f.src.(Writer)

	return w
}

// changeable resolves name to a path that may be changed: not the top of
// Drive, not under carbonate's own names, and named as Drive can hold it.
func (f *FS) changeable(name string) (string, Writer, error) {
	w := f.writer()
	p := clean(name)

	// Names are sent on to the helper as text: bytes that are not UTF-8
	// would arrive as U+FFFD, and two different names as the same one.
	if w == nil || p == "/" || reserved(p) || !validName(path.Base(p)) || !utf8.ValidString(p) {
		return "", nil, errReadOnly
	}

	return p, w, nil
}

// create opens a file for writing, which is how WebDAV uploads — PUT — and
// nothing else: O_TRUNC with O_RDWR or O_WRONLY. Anything else that would
// write, such as the O_RDWR a property change asks for, would otherwise
// upload an empty file over the one there.
func (f *FS) create(ctx context.Context, name string, flag int) (webdav.File, error) {
	if flag&os.O_TRUNC == 0 || flag&os.O_APPEND != 0 || flag&(os.O_WRONLY|os.O_RDWR) == 0 {
		return nil, errReadOnly
	}

	p, w, err := f.changeable(name)
	if err != nil {
		return nil, err
	}

	// WebDAV answers "not found" here with 409 Conflict, as RFC 4918 asks
	// for an upload into a folder that is not there.
	parent, err := f.stat(ctx, path.Dir(p))
	if err != nil || !parent.IsDir() {
		return nil, os.ErrNotExist
	}

	if e, err := f.stat(ctx, p); err == nil && e.IsDir() {
		return nil, errReadOnly
	}

	f.begin()

	return &upload{fs: f, w: w, ctx: ctx, path: p, size: sizeFrom(ctx)}, nil
}

func (f *FS) Mkdir(ctx context.Context, name string, _ os.FileMode) error {
	p, w, err := f.changeable(name)
	if err != nil {
		return err
	}

	f.begin()
	defer f.end()
	defer f.forget(p)

	return w.Mkdir(ctx, p)
}

// RemoveAll moves to Drive's trash: from GNOME Files, delete as well as move
// to trash. Restoring is done in Proton's own apps.
func (f *FS) RemoveAll(ctx context.Context, name string) error {
	p, w, err := f.changeable(name)
	if err != nil {
		return err
	}

	f.begin()
	defer f.end()
	defer f.forget(p)

	return w.Trash(ctx, p)
}

func (f *FS) Rename(ctx context.Context, oldName, newName string) error {
	from, w, err := f.changeable(oldName)
	if err != nil {
		return err
	}

	to, _, err := f.changeable(newName)
	if err != nil {
		return err
	}

	f.begin()
	defer f.end()
	defer f.forget(from, to)

	return w.Move(ctx, from, to)
}

// ErrNoSource and ErrNoParent tell a MOVE or COPY of nothing (404) from one
// into a folder that is not there (409).
var (
	ErrNoSource = errors.New("nothing to move or copy there")
	ErrNoParent = errors.New("the destination's folder is not there")
)

// Transfer moves or copies from one path to another, as MOVE and COPY ask.
// It is the server's, not WebDAV's: WebDAV sends what Overwrite: T replaces
// to the trash before it knows whether the move can happen at all — a
// retried MOVE of a file already moved would trash the file it moved.
//
// Here everything that can be known is checked first: the source is there,
// neither path is the top of Drive or inside the other, the destination's
// folder is there, and Drive will take the names. Only then does what is
// replaced go to the trash. replaced reports that something was.
func (f *FS) Transfer(ctx context.Context, move bool, oldName, newName string, overwrite bool) (replaced bool, err error) {
	from, w, err := f.changeable(oldName)
	if err != nil {
		return false, err
	}

	to, _, err := f.changeable(newName)
	if err != nil {
		return false, err
	}

	if from == to || strings.HasPrefix(to+"/", from+"/") || strings.HasPrefix(from+"/", to+"/") {
		return false, errReadOnly
	}

	if _, err := f.stat(ctx, from); err != nil {
		return false, ErrNoSource
	}

	if parent, err := f.stat(ctx, path.Dir(to)); err != nil || !parent.IsDir() {
		return false, ErrNoParent
	}

	// Drive has no move-and-rename in one step: with the old name taken in
	// the new folder, the helper renames first, which needs the new name
	// free in the old one. Refused now rather than after a trash.
	if move && path.Dir(from) != path.Dir(to) && path.Base(from) != path.Base(to) {
		_, inNew := f.stat(ctx, path.Join(path.Dir(to), path.Base(from)))
		_, inOld := f.stat(ctx, path.Join(path.Dir(from), path.Base(to)))

		if inNew == nil && inOld == nil {
			return false, os.ErrExist
		}
	}

	f.begin()
	defer f.end()
	defer f.forget(from, to)

	if _, err := f.stat(ctx, to); err == nil {
		if !overwrite {
			return false, os.ErrExist
		}

		if err := w.Trash(ctx, to); err != nil {
			return false, err
		}

		replaced = true
	}

	if move {
		return replaced, w.Move(ctx, from, to)
	}

	return replaced, w.Copy(ctx, from, to)
}

type sizeKey struct{}

// WithSize tells an upload how long the client said its body is, so that one
// that comes up short is refused rather than stored. The server sets it from
// Content-Length; webdav.FileSystem has no other way to hear it.
func WithSize(ctx context.Context, size int64) context.Context {
	return context.WithValue(ctx, sizeKey{}, size)
}

func sizeFrom(ctx context.Context) int64 {
	if size, ok := ctx.Value(sizeKey{}).(int64); ok && size >= 0 {
		return size
	}

	return -1
}

// errShort ends an upload whose body did not come to the size it announced.
var errShort = errors.New("the upload ended before all of it arrived")

// upload is a file being written. What is written streams straight through
// to the helper, and on to Proton, as it arrives: nothing is held whole, in
// memory or on disk. Close waits for Drive to have it.
type upload struct {
	fs   *FS
	w    Writer
	ctx  context.Context
	path string
	size int64

	mu      sync.Mutex
	pipe    *io.PipeWriter
	done    chan error
	written int64
	closed  bool
}

func (u *upload) start() {
	if u.pipe != nil {
		return
	}

	r, w := io.Pipe()
	u.pipe, u.done = w, make(chan error, 1)

	go func() {
		err := u.w.Write(u.ctx, u.path, u.size, r)

		// Whatever the helper did not read is not going anywhere.
		r.CloseWithError(errors.Join(err, errors.New("the upload stopped")))
		u.done <- err
	}()
}

func (u *upload) Write(p []byte) (int, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.closed {
		return 0, os.ErrClosed
	}

	u.start()

	n, err := u.pipe.Write(p)
	u.written += int64(n)

	return n, err
}

// Close finishes the upload, or abandons it: one that came up short of its
// size, or whose client went away, is ended with an error, so that the
// helper aborts it and Drive keeps nothing of it.
func (u *upload) Close() error {
	u.mu.Lock()
	defer u.mu.Unlock()

	if u.closed {
		return nil
	}

	u.closed = true
	defer u.fs.end()
	u.start()

	switch {
	case u.ctx.Err() != nil:
		u.pipe.CloseWithError(u.ctx.Err())
	case u.size >= 0 && u.written != u.size:
		u.pipe.CloseWithError(errShort)
	default:
		u.pipe.Close()
	}

	err := <-u.done

	u.fs.forget(u.path)

	if err == nil && u.size >= 0 && u.written != u.size {
		return errShort
	}

	return err
}

func (u *upload) Stat() (os.FileInfo, error) {
	u.mu.Lock()
	defer u.mu.Unlock()

	return info{Entry{Name: path.Base(u.path), Type: "file", Size: u.written, Mtime: time.Now()}}, nil
}

func (u *upload) Read([]byte) (int, error) {
	return 0, errors.New("a file being uploaded cannot be read")
}
func (u *upload) Seek(int64, int) (int64, error) {
	return 0, errors.New("a file being uploaded cannot seek")
}
func (u *upload) Readdir(int) ([]os.FileInfo, error) { return nil, errors.New("not a folder") }

// info is an Entry as os.FileInfo.
type info struct{ e Entry }

func (i info) Name() string       { return i.e.Name }
func (i info) Size() int64        { return i.e.Size }
func (i info) ModTime() time.Time { return i.e.Mtime }
func (i info) IsDir() bool        { return i.e.IsDir() }
func (i info) Sys() any           { return nil }

func (i info) Mode() fs.FileMode {
	if i.IsDir() {
		return fs.ModeDir | 0o755
	}

	return 0o644
}

// ContentType saves WebDAV from sniffing the type, which would mean fetching
// the first bytes of every file in a folder just to list it.
func (i info) ContentType(context.Context) (string, error) {
	if i.e.Mime != "" {
		return i.e.Mime, nil
	}

	return "application/octet-stream", nil
}

// file is an open file or folder. Contents are fetched lazily and read as
// one stream from the current position; a seek elsewhere starts another.
// GET with Range is one seek and one stream, not a request per 32 KiB.
type file struct {
	fs   *FS
	ctx  context.Context
	path string
	info info

	mu     sync.Mutex
	pos    int64
	reader io.ReadCloser
	listed bool
}

func (f *file) Stat() (os.FileInfo, error) { return f.info, nil }

func (f *file) Write([]byte) (int, error) { return 0, errReadOnly }

func (f *file) Readdir(count int) ([]os.FileInfo, error) {
	if !f.info.IsDir() {
		return nil, errors.New("not a folder")
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	// One listing per open: WebDAV reads a folder in a single call.
	if f.listed {
		if count > 0 {
			return nil, io.EOF
		}

		return nil, nil
	}

	f.listed = true

	entries, err := f.fs.src.List(f.ctx, f.path)
	if err != nil {
		return nil, err
	}

	f.fs.remember(f.path, entries)

	out := make([]os.FileInfo, 0, len(entries))
	for _, e := range entries {
		if !validName(e.Name) || (f.path == "/" && Reserved[e.Name]) {
			continue
		}

		out = append(out, info{e})
	}

	return out, nil
}

func (f *file) Read(p []byte) (int, error) {
	if f.info.IsDir() {
		return 0, errors.New("a folder has no contents")
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if f.pos >= f.info.Size() {
		return 0, io.EOF
	}

	if f.reader == nil {
		r, err := f.fs.src.Read(f.ctx, f.path, f.pos)
		if err != nil {
			return 0, err
		}

		f.reader = r
	}

	n, err := f.reader.Read(p)
	f.pos += int64(n)

	return n, err
}

func (f *file) Seek(offset int64, whence int) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()

	var next int64

	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = f.pos + offset
	case io.SeekEnd:
		next = f.info.Size() + offset
	}

	if next < 0 {
		return 0, errors.New("seek before the start of the file")
	}

	if next != f.pos && f.reader != nil {
		f.reader.Close()
		f.reader = nil
	}

	f.pos = next

	return next, nil
}

func (f *file) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.reader != nil {
		err := f.reader.Close()
		f.reader = nil

		return err
	}

	return nil
}

// Switch is the file system the server holds on to while Drive comes and
// goes: connected later, disconnected, the helper restarted. Without Drive it
// is an empty folder, so GNOME Files shows nothing rather than an error.
type Switch struct {
	mu sync.RWMutex
	fs webdav.FileSystem
}

// Set serves fs from now on; nil serves the empty folder.
func (s *Switch) Set(fs webdav.FileSystem) {
	s.mu.Lock()
	s.fs = fs
	s.mu.Unlock()
}

func (s *Switch) current() webdav.FileSystem {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if s.fs == nil {
		return empty{}
	}

	return s.fs
}

// ReadOnly reports whether what is served now accepts no changes.
func (s *Switch) ReadOnly() bool {
	ro, ok := s.current().(interface{ ReadOnly() bool })

	return ok && ro.ReadOnly()
}

// Transfer moves or copies within what is served now, if it can.
func (s *Switch) Transfer(ctx context.Context, move bool, oldName, newName string, overwrite bool) (bool, error) {
	t, ok := s.current().(interface {
		Transfer(context.Context, bool, string, string, bool) (bool, error)
	})
	if !ok {
		return false, errReadOnly
	}

	return t.Transfer(ctx, move, oldName, newName, overwrite)
}

func (s *Switch) Mkdir(ctx context.Context, name string, perm os.FileMode) error {
	return s.current().Mkdir(ctx, name, perm)
}

func (s *Switch) OpenFile(ctx context.Context, name string, flag int, perm os.FileMode) (webdav.File, error) {
	return s.current().OpenFile(ctx, name, flag, perm)
}

func (s *Switch) RemoveAll(ctx context.Context, name string) error {
	return s.current().RemoveAll(ctx, name)
}

func (s *Switch) Rename(ctx context.Context, oldName, newName string) error {
	return s.current().Rename(ctx, oldName, newName)
}

func (s *Switch) Stat(ctx context.Context, name string) (os.FileInfo, error) {
	return s.current().Stat(ctx, name)
}

// empty is the root folder and nothing else.
type empty struct{}

var emptyRoot = info{Entry{Name: "/", Type: "folder", Mtime: time.Unix(0, 0)}}

func (empty) Stat(_ context.Context, name string) (os.FileInfo, error) {
	if clean(name) != "/" {
		return nil, os.ErrNotExist
	}

	return emptyRoot, nil
}

func (e empty) OpenFile(ctx context.Context, name string, flag int, _ os.FileMode) (webdav.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC|os.O_APPEND) != 0 {
		return nil, errReadOnly
	}

	if _, err := e.Stat(ctx, name); err != nil {
		return nil, err
	}

	return &file{fs: &FS{src: emptySource{}}, ctx: ctx, path: "/", info: emptyRoot}, nil
}

func (empty) ReadOnly() bool { return true }

func (empty) Mkdir(context.Context, string, os.FileMode) error { return errReadOnly }
func (empty) RemoveAll(context.Context, string) error          { return errReadOnly }
func (empty) Rename(context.Context, string, string) error     { return errReadOnly }

type emptySource struct{}

func (emptySource) Stat(context.Context, string) (Entry, error)   { return Entry{}, os.ErrNotExist }
func (emptySource) List(context.Context, string) ([]Entry, error) { return nil, nil }
func (emptySource) Read(context.Context, string, int64) (io.ReadCloser, error) {
	return nil, os.ErrNotExist
}
