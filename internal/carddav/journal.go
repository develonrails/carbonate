package carddav

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// journal knows when each contact last changed or went away, so that a client
// can be told what happened since it last asked.
//
// Proton has no such list for contacts, so it is made here: every time they are
// read for a client, they are compared with what they were the time before.
// Changes are counted, and the count is what a client's sync token stands for.
type journal struct {
	// reading is held from before the contacts are fetched until they have been
	// compared. A list that was fetched before another one, but compared after
	// it, would undo what that one found.
	reading sync.Mutex

	mu   sync.Mutex
	file string

	kept struct {
		// ID tells this journal from another one. A token of a journal that was
		// lost must not be mistaken for a count in this one.
		ID    string
		Count int

		// Members are the contacts there are, by path. Gone has the count at
		// which others were removed.
		Members map[string]member
		Gone    map[string]int
	}
}

type member struct {
	ETag    string
	Changed int
}

// tokenPrefix makes the token a URI, as RFC 6578 requires.
const tokenPrefix = "urn:carbonate:contacts:"

func newJournal() *journal {
	j := &journal{}
	j.reset()

	return j
}

func (j *journal) reset() {
	id := make([]byte, 8)
	rand.Read(id)

	j.kept.ID, j.kept.Count = hex.EncodeToString(id), 0
	j.kept.Members, j.kept.Gone = make(map[string]member), make(map[string]int)
}

// open reads the journal kept in file, and keeps it there from now on.
//
// Without a file the journal starts anew with the process. Clients then read
// the whole address book once more, and some of them miss what was deleted in
// the meantime: Contacts on macOS 26 does not find that out by itself.
func (j *journal) open(file string) error {
	j.mu.Lock()
	defer j.mu.Unlock()

	j.file = file

	raw, err := os.ReadFile(file)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	if err == nil {
		err = json.Unmarshal(raw, &j.kept)
	}

	if err == nil && (j.kept.ID == "" || j.kept.Members == nil || j.kept.Gone == nil) {
		err = errors.New("it is incomplete")
	}

	if err != nil {
		j.reset()

		return fmt.Errorf("reading what changed in the contacts from %s: %w", file, err)
	}

	return nil
}

// update brings the journal up to date with the contacts there are now, given
// as the ETag of each path. renamed are paths a client saved a contact at that
// is served at another one. The caller holds j.reading.
//
// from is the count from before they were fetched. What was saved since then
// may be missing from them, and is left as it is.
func (j *journal) update(from int, now map[string]string, renamed []string) error {
	j.mu.Lock()
	defer j.mu.Unlock()

	count := j.kept.Count + 1
	changed := false

	for path, etag := range now {
		if was, ok := j.kept.Members[path]; !ok || was.ETag != etag && was.Changed <= from {
			j.kept.Members[path] = member{ETag: etag, Changed: count}
			delete(j.kept.Gone, path)
			changed = true
		}
	}

	for path, was := range j.kept.Members {
		if _, ok := now[path]; !ok && was.Changed <= from {
			delete(j.kept.Members, path)
			j.kept.Gone[path] = count
			changed = true
		}
	}

	for _, path := range renamed {
		_, served := now[path]
		if _, known := j.kept.Gone[path]; !served && !known {
			j.kept.Gone[path] = count
			changed = true
		}
	}

	if !changed {
		return nil
	}

	return j.raise(count)
}

// saved records a contact that a client has just saved. It may be deleted
// elsewhere before the contacts are read again.
func (j *journal) saved(path, etag string) error {
	j.mu.Lock()
	defer j.mu.Unlock()

	if j.kept.Members[path].ETag == etag {
		return nil
	}

	count := j.kept.Count + 1
	j.kept.Members[path] = member{ETag: etag, Changed: count}
	delete(j.kept.Gone, path)

	return j.raise(count)
}

// raise sets the count and keeps the journal. The caller holds j.mu.
func (j *journal) raise(count int) error {
	j.kept.Count = count

	if err := j.save(); err != nil {
		// Clients are given tokens the file does not know about. After a
		// restart it would count on from an earlier one, and take a token for
		// something it is not. Under another ID it takes them for unknown.
		id := make([]byte, 8)
		rand.Read(id)
		j.kept.ID = hex.EncodeToString(id)

		return fmt.Errorf("remembering what changed in the contacts: %w", err)
	}

	return nil
}

// since returns what changed and what went away after a token was given, in
// order, and the count that covers them. It reports false for a token that is
// not one of this journal's. An empty one is a client's first, which is told of
// all there is and of nothing that is gone.
func (j *journal) since(token string) (changed, gone []string, count int, ok bool) {
	j.mu.Lock()
	defer j.mu.Unlock()

	from := 0

	if token != "" {
		id, rest, _ := strings.Cut(strings.TrimPrefix(token, tokenPrefix), ":")
		count, _, _ := strings.Cut(rest, ":")

		n, err := strconv.Atoi(count)
		if err != nil || id != j.kept.ID || n < 0 || n > j.kept.Count {
			return nil, nil, 0, false
		}

		from = n
	}

	for path, m := range j.kept.Members {
		if m.Changed > from {
			changed = append(changed, path)
		}
	}

	if token != "" {
		for path, at := range j.kept.Gone {
			if at > from {
				gone = append(gone, path)
			}
		}
	}

	slices.Sort(changed)
	slices.Sort(gone)

	return changed, gone, j.kept.Count, true
}

// entry returns what the journal holds for a contact that is there.
func (j *journal) entry(path string) member {
	j.mu.Lock()
	defer j.mu.Unlock()

	return j.kept.Members[path]
}

func (j *journal) count() int {
	j.mu.Lock()
	defer j.mu.Unlock()

	return j.kept.Count
}

// token returns what a client is to give the next time.
//
// change is Proton's own token for the contacts. It is not needed to tell what
// changed since, but moves when a contact does, before the journal knows. A
// client that compares tokens, to see whether to ask at all, relies on that.
func (j *journal) token(change string) string {
	return j.tokenAt(j.count(), change)
}

// tokenAt is token for a client that has been told of what changed up to count,
// and of nothing after it.
func (j *journal) tokenAt(count int, change string) string {
	j.mu.Lock()
	defer j.mu.Unlock()

	return tokenPrefix + j.kept.ID + ":" + strconv.Itoa(count) + ":" + change
}

func (j *journal) save() error {
	if j.file == "" {
		return nil
	}

	raw, err := json.Marshal(j.kept)
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(filepath.Dir(j.file), "."+filepath.Base(j.file)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())

	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()

		return err
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmp.Name(), j.file)
}
