package drive

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"time"
)

// Entry is a file or folder as the helper describes it.
type Entry struct {
	Name  string    `json:"name"`
	Type  string    `json:"type"` // "file" or "folder"
	Size  int64     `json:"size"`
	Mtime time.Time `json:"mtime"`
	Mime  string    `json:"mime,omitempty"`
}

// IsDir reports whether the entry is a folder.
func (e Entry) IsDir() bool { return e.Type == "folder" }

// Source is what the file system reads from. The helper is one; tests use a
// map.
type Source interface {
	Stat(ctx context.Context, path string) (Entry, error)
	List(ctx context.Context, path string) ([]Entry, error)
	Read(ctx context.Context, path string, offset int64) (io.ReadCloser, error)
}

// Writer is what the file system changes Drive through. Without one it is
// read-only.
type Writer interface {
	// Write stores what r carries at path: a new file, or a new revision of
	// the one there. size is what the client announced, or -1; an upload
	// that does not come to it is refused, and leaves nothing behind.
	Write(ctx context.Context, path string, size int64, r io.Reader) error
	Mkdir(ctx context.Context, path string) error
	Move(ctx context.Context, from, to string) error
	Copy(ctx context.Context, from, to string) error
	// Trash moves to Drive's trash. Nothing deletes permanently.
	Trash(ctx context.Context, path string) error
}

// writeTimeout bounds a change that is not an upload: one or two requests to
// Proton, retried by the SDK when Proton is busy.
const writeTimeout = 2 * time.Minute

func (h *Helper) Write(ctx context.Context, path string, size int64, r io.Reader) error {
	query := url.Values{"path": {path}, "size": {strconv.FormatInt(size, 10)}}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://helper/write?"+query.Encode(), r)
	if err != nil {
		return err
	}

	// The helper is told the size in the query; the body itself is streamed
	// as it comes from the client, never held here whole.
	req.ContentLength = -1

	return h.do(req)
}

func (h *Helper) Mkdir(ctx context.Context, path string) error {
	return h.post(ctx, "/mkdir", url.Values{"path": {path}})
}

func (h *Helper) Move(ctx context.Context, from, to string) error {
	return h.post(ctx, "/move", url.Values{"path": {from}, "to": {to}})
}

func (h *Helper) Copy(ctx context.Context, from, to string) error {
	return h.post(ctx, "/copy", url.Values{"path": {from}, "to": {to}})
}

func (h *Helper) Trash(ctx context.Context, path string) error {
	return h.post(ctx, "/trash", url.Values{"path": {path}})
}

func (h *Helper) post(ctx context.Context, endpoint string, query url.Values) error {
	ctx, cancel := context.WithTimeout(ctx, writeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://helper"+endpoint+"?"+query.Encode(), nil)
	if err != nil {
		return err
	}

	return h.do(req)
}

func (h *Helper) do(req *http.Request) error {
	res, err := h.client.Do(req)
	if err != nil {
		return fmt.Errorf("asking the Drive helper: %w", err)
	}
	defer res.Body.Close()

	if res.StatusCode == http.StatusOK {
		return nil
	}

	return statusError(res)
}

// statusError turns the helper's refusal into what WebDAV answers with: a
// missing parent is "not found", a taken name "exists", a name or place Drive
// cannot take "permission denied".
func statusError(res *http.Response) error {
	var body struct{ Error string }
	_ = json.NewDecoder(res.Body).Decode(&body)

	switch res.StatusCode {
	case http.StatusNotFound:
		return fmt.Errorf("Proton Drive: %s: %w", body.Error, os.ErrNotExist)
	case http.StatusConflict:
		return fmt.Errorf("Proton Drive: %s: %w", body.Error, os.ErrExist)
	case http.StatusForbidden, http.StatusBadRequest:
		return fmt.Errorf("Proton Drive: %s: %w", body.Error, os.ErrPermission)
	}

	return fmt.Errorf("Proton Drive: %s", body.Error)
}

// Stat describes the file or folder at path. A path that does not exist is
// os.ErrNotExist, which WebDAV turns into a 404.
func (h *Helper) Stat(ctx context.Context, path string) (Entry, error) {
	var e Entry
	err := h.get(ctx, "/stat", path, &e)

	return e, err
}

// List returns the contents of the folder at path.
func (h *Helper) List(ctx context.Context, path string) ([]Entry, error) {
	var body struct {
		Entries []Entry `json:"entries"`
	}

	err := h.get(ctx, "/list", path, &body)

	return body.Entries, err
}

// Read returns the file's contents from offset to the end, as they arrive
// from Proton.
func (h *Helper) Read(ctx context.Context, path string, offset int64) (io.ReadCloser, error) {
	res, err := h.request(ctx, "/read", path, url.Values{"offset": {strconv.FormatInt(offset, 10)}})
	if err != nil {
		return nil, err
	}

	return res.Body, nil
}

// metadataTimeout bounds a stat or a listing. A large folder the first time
// can take a while — Proton is asked for it page by page — but not this long.
const metadataTimeout = 2 * time.Minute

func (h *Helper) get(ctx context.Context, endpoint, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, metadataTimeout)
	defer cancel()

	res, err := h.request(ctx, endpoint, path, nil)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	return json.NewDecoder(res.Body).Decode(out)
}

func (h *Helper) request(ctx context.Context, endpoint, path string, extra url.Values) (*http.Response, error) {
	query := url.Values{"path": {path}}
	for k, v := range extra {
		query[k] = v
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://helper"+endpoint+"?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}

	res, err := h.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("asking the Drive helper: %w", err)
	}

	if res.StatusCode == http.StatusOK {
		return res, nil
	}

	defer res.Body.Close()

	if res.StatusCode == http.StatusNotFound {
		return nil, os.ErrNotExist
	}

	var body struct{ Error string }
	_ = json.NewDecoder(res.Body).Decode(&body)

	return nil, fmt.Errorf("Proton Drive: %s", body.Error)
}
