// Package carddav exposes Proton Contacts over CardDAV.
package carddav

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"

	"github.com/emersion/go-vcard"
	"github.com/emersion/go-webdav"
	"github.com/emersion/go-webdav/carddav"

	"github.com/develonrails/carbonate/internal/cache"
	"github.com/develonrails/carbonate/internal/contacts"
	"github.com/develonrails/carbonate/internal/davcompat"
)

// Paths served. go-webdav derives a resource's kind from path depth, so the
// principal must sit at depth 1 and the home set at 2. Proton has a single,
// unnamed collection of contacts, so the address book below is a fixed one.
const (
	prefix        = "/carddav"
	principalPath = prefix + "/principal/"
	homeSetPath   = principalPath + "contacts/"
	bookPath      = homeSetPath + "default/"
	bookName      = "Proton Contacts"
)

// Backend serves one Proton account's contacts.
type Backend struct {
	store Store
	cache *cache.Entries[contacts.Contact]

	// names maps a client-chosen resource path to the UID stored there.
	// CardDAV lets the client name the resource, and Proton knows only the UID.
	mu    sync.RWMutex
	names map[string]string

	// journal is what a client is told changed since it last asked. See sync.go.
	journal *journal

	// report is told what went wrong without failing a request.
	report func(error)
}

func New(store Store) *Backend {
	return &Backend{
		store:   store,
		cache:   cache.New[contacts.Contact](),
		names:   make(map[string]string),
		journal: newJournal(),
		report:  func(error) {},
	}
}

// RememberChanges keeps what changed in the contacts in file, so that after a
// restart clients can still be told what they missed. Trouble with that later
// on is given to report.
func (b *Backend) RememberChanges(file string, report func(error)) error {
	b.report = report

	return b.journal.open(file)
}

// Handler returns an http.Handler serving CardDAV for this backend.
// addressbook-query and addressbook-multiget are what go-webdav answers, and
// sync-collection is answered in sync.go. Nothing is claimed that is not served.
const supportedReportSet = `<supported-report-set xmlns="DAV:">` +
	`<supported-report><report><addressbook-query xmlns="urn:ietf:params:xml:ns:carddav"/></report></supported-report>` +
	`<supported-report><report><addressbook-multiget xmlns="urn:ietf:params:xml:ns:carddav"/></report></supported-report>` +
	`<supported-report><report><sync-collection/></report></supported-report>` +
	`</supported-report-set>`

// Handler returns an http.Handler serving CardDAV for this backend.
//
// The same corrections as the calendar: go-webdav reports read and write as
// one malformed privilege element, which a client reads as read-only, and
// leaves PUT out of the Allow header. Without them Evolution shows the
// address book and never writes to it — or syncs it.
func (b *Backend) Handler() http.Handler {
	h := davcompat.Wrap(&carddav.Handler{Backend: b, Prefix: prefix}, davcompat.Options{
		ServeSync:        b.serveSync,
		SyncToken:        b.syncToken,
		Reports:          func(p string) bool { return path.Clean(p) == path.Clean(bookPath) },
		SupportedReports: supportedReportSet,
		CTag:             b.ctag,
		WritableHome:     homeSetPath,
	})

	// A multiget looks up every contact separately. Proton is asked for the
	// change token once per request, not once per contact.
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := sync.OnceValues(func() (string, error) { return b.store.ChangeToken(r.Context()) })

		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), tokenKey{}, token)))
	})
}

// tokenKey holds the request's change token in its context.
type tokenKey struct{}

// ctag returns a token that changes whenever anything in the address book
// does.
//
// Without it a client has no way to tell that a contact was added or changed
// somewhere else: it fetches the book once, and every poll afterwards finds
// nothing to compare against and so refetches nothing. Writing from the
// client still works, which makes the gap look like a one-way bridge rather
// than a missing property.
func (b *Backend) ctag(ctx context.Context, p string) (string, error) {
	// Only the address book itself has one. The same reply may describe the
	// contacts inside it, and saying nothing for those has to be a refusal
	// rather than an empty answer, or each would be handed a ctag of its own.
	if path.Clean(p) != path.Clean(bookPath) {
		return "", webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("not an address book: %s", p))
	}

	return b.store.ChangeToken(ctx)
}

func (b *Backend) CurrentUserPrincipal(ctx context.Context) (string, error) {
	return principalPath, nil
}

func (b *Backend) AddressBookHomeSetPath(ctx context.Context) (string, error) {
	return homeSetPath, nil
}

func (b *Backend) ListAddressBooks(ctx context.Context) ([]carddav.AddressBook, error) {
	return []carddav.AddressBook{{
		Path:            bookPath,
		Name:            bookName,
		MaxResourceSize: 100 * 1024,
	}}, nil
}

func (b *Backend) GetAddressBook(ctx context.Context, p string) (*carddav.AddressBook, error) {
	if strings.TrimSuffix(path.Clean(p), "/")+"/" != bookPath {
		return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("no such address book: %s", p))
	}

	books, err := b.ListAddressBooks(ctx)
	if err != nil {
		return nil, err
	}

	return &books[0], nil
}

// Proton has exactly one collection of contacts, which carbonate neither
// creates nor removes.
func (b *Backend) CreateAddressBook(ctx context.Context, ab *carddav.AddressBook) error {
	return webdav.NewHTTPError(http.StatusForbidden, fmt.Errorf("Proton has a single address book, which cannot be created"))
}

func (b *Backend) DeleteAddressBook(ctx context.Context, p string) error {
	return webdav.NewHTTPError(http.StatusForbidden, fmt.Errorf("Proton's address book cannot be deleted"))
}

// list returns the account's contacts, refetching only when the change token
// says something has moved. It is the token the ctag is built from, so a
// client that was told of a change is also given it.
func (b *Backend) list(ctx context.Context) ([]contacts.Contact, error) {
	token, err := b.changeToken(ctx)
	if err != nil {
		// Without a token there is no way to tell stale from current, so
		// serve fresh data rather than risk serving old.
		token = ""
	}

	return b.cache.Get(ctx, "contacts", token, func(ctx context.Context) ([]contacts.Contact, error) {
		return b.store.Contacts(ctx)
	})
}

func (b *Backend) changeToken(ctx context.Context) (string, error) {
	if token, ok := ctx.Value(tokenKey{}).(func() (string, error)); ok {
		return token()
	}

	return b.store.ChangeToken(ctx)
}

func objectPath(uid string) string {
	return bookPath + url.PathEscape(uid) + ".vcf"
}

// objectUID returns the UID of the contact stored at a path, preferring a name
// the client chose when it wrote there.
func (b *Backend) objectUID(p string) (string, error) {
	clean := path.Clean(p)

	b.mu.RLock()
	uid, ok := b.names[clean]
	b.mu.RUnlock()

	if ok {
		return uid, nil
	}

	base := path.Base(clean)

	name := strings.TrimSuffix(base, ".vcf")
	if name == base {
		return "", webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("not a contact: %s", p))
	}

	unescaped, err := url.PathUnescape(name)
	if err != nil {
		return "", webdav.NewHTTPError(http.StatusBadRequest, fmt.Errorf("malformed contact path %s: %w", p, err))
	}

	return unescaped, nil
}

// etag changes whenever Proton reports the contact as edited.
func etag(c contacts.Contact) string {
	sum := sha256.Sum256([]byte(c.ID))

	return strconv.FormatInt(c.Modified.Unix(), 10) + "-" + hex.EncodeToString(sum[:4])
}

func object(c contacts.Contact) carddav.AddressObject {
	return carddav.AddressObject{
		Path:    objectPath(c.UID),
		ModTime: c.Modified,
		ETag:    etag(c),
		Card:    contacts.ToV3(c.Card),
	}
}

func (b *Backend) ListAddressObjects(ctx context.Context, p string, req *carddav.AddressDataRequest) ([]carddav.AddressObject, error) {
	b.journal.reading.Lock()
	defer b.journal.reading.Unlock()

	// A client that has seen a contact has to be told when it is gone.
	all, err := b.catchUp(ctx)
	if err != nil {
		return nil, err
	}

	out := make([]carddav.AddressObject, 0, len(all))
	for _, c := range all {
		out = append(out, object(c))
	}

	return out, nil
}

func (b *Backend) GetAddressObject(ctx context.Context, p string, req *carddav.AddressDataRequest) (*carddav.AddressObject, error) {
	uid, err := b.objectUID(p)
	if err != nil {
		return nil, err
	}

	all, err := b.list(ctx)
	if err != nil {
		return nil, err
	}

	for _, c := range all {
		if c.UID != uid {
			continue
		}

		obj := object(c)

		// Answer at the path the client asked for, not the canonical one.
		obj.Path = path.Clean(p)

		return &obj, nil
	}

	return nil, webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("no contact with UID %s", uid))
}

func (b *Backend) QueryAddressObjects(ctx context.Context, p string, query *carddav.AddressBookQuery) ([]carddav.AddressObject, error) {
	objects, err := b.ListAddressObjects(ctx, p, nil)
	if err != nil {
		return nil, err
	}

	// RFC 6352 makes the filter optional, and an absent one matches
	// everything. go-webdav's matcher reads a filter with no conditions as
	// matching nothing instead, which hands the client an empty address book.
	if query == nil || len(query.PropFilters) == 0 {
		return objects, nil
	}

	return carddav.Filter(query, objects)
}

func (b *Backend) PutAddressObject(ctx context.Context, p string, card vcard.Card, opts *carddav.PutAddressObjectOptions) (*carddav.AddressObject, error) {
	uid := card.Value(vcard.FieldUID)
	if uid == "" {
		return nil, webdav.NewHTTPError(http.StatusBadRequest, fmt.Errorf("contact has no UID"))
	}

	stored, created, err := b.store.Put(ctx, card)
	if err != nil {
		return nil, err
	}

	if !created {
		davcompat.MarkReplaced(ctx)
	}

	b.mu.Lock()
	b.names[path.Clean(p)] = uid
	b.mu.Unlock()

	b.cache.Invalidate("contacts")

	// Answered from what was stored. Asking for the contact again would fetch
	// all of them, for each one a client uploads.
	obj := object(stored)
	obj.Path = path.Clean(p)

	if err := b.journal.saved(objectPath(uid), obj.ETag); err != nil {
		b.report(err)
	}

	return &obj, nil
}

func (b *Backend) DeleteAddressObject(ctx context.Context, p string) error {
	uid, err := b.objectUID(p)
	if err != nil {
		return err
	}

	deleted, err := b.store.Delete(ctx, uid)
	if err != nil {
		return err
	}

	b.mu.Lock()
	delete(b.names, path.Clean(p))
	b.mu.Unlock()

	b.cache.Invalidate("contacts")

	if !deleted {
		return webdav.NewHTTPError(http.StatusNotFound, fmt.Errorf("no contact with UID %s", uid))
	}

	return nil
}
