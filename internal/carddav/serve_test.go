package carddav

import (
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-vcard"

	"github.com/develonrails/carbonate/internal/contacts"
)

func TestListAddressObjects(t *testing.T) {
	b := New(newFakeContacts())

	objects, err := b.ListAddressObjects(context.Background(), bookPath, nil)
	if err != nil {
		t.Fatalf("ListAddressObjects: %v", err)
	}

	if len(objects) != 1 {
		t.Fatalf("got %d objects, want 1", len(objects))
	}

	if objects[0].ETag == "" {
		t.Error("the contact has no ETag, so a client can never skip it")
	}

	if objects[0].Card.Value(vcard.FieldFormattedName) != "Jan Jansen" {
		t.Errorf("card = %v", objects[0].Card)
	}
}

func TestGetAddressObjectFindsByUID(t *testing.T) {
	b := New(newFakeContacts())

	obj, err := b.GetAddressObject(context.Background(), objectPath("person@example.com"), nil)
	if err != nil {
		t.Fatalf("GetAddressObject: %v", err)
	}

	if obj.Card.Value(vcard.FieldUID) != "person@example.com" {
		t.Errorf("got the wrong contact: %v", obj.Card)
	}
}

// A contact edited in Proton's own apps moves the ctag, which sends the client
// back for the contacts. Handing it the old copy then leaves it stale for good:
// it has the new ctag, so it has no reason to ask again.
func TestAContactChangedElsewhereIsServed(t *testing.T) {
	fake := newFakeContacts()
	b := New(fake)

	if _, err := b.ListAddressObjects(context.Background(), bookPath, nil); err != nil {
		t.Fatalf("ListAddressObjects: %v", err)
	}

	card := make(vcard.Card)
	card.SetValue(vcard.FieldUID, "person@example.com")
	card.SetValue(vcard.FieldFormattedName, "Jan de Vries")
	fake.people = []contacts.Contact{{
		ID:       "contact-1",
		UID:      "person@example.com",
		Modified: time.Unix(2000, 0),
		Card:     card,
	}}

	objects, err := b.ListAddressObjects(context.Background(), bookPath, nil)
	if err != nil {
		t.Fatalf("ListAddressObjects: %v", err)
	}

	if got := objects[0].Card.Value(vcard.FieldFormattedName); got != "Jan de Vries" {
		t.Errorf("FN = %q, want the name as it is now", got)
	}
}

// go-webdav looks up each contact of a multiget on its own. Asking Proton each
// time would make the first sync slower with every contact.
func TestMultigetAsksForTheChangeTokenOnce(t *testing.T) {
	fake := newFakeContacts()
	href := "<href>" + objectPath("person@example.com") + "</href>"
	body := `<a:addressbook-multiget xmlns="DAV:" xmlns:a="urn:ietf:params:xml:ns:carddav"><prop><getetag/></prop>` +
		href + href + href + `</a:addressbook-multiget>`

	req := httptest.NewRequest("REPORT", bookPath, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/xml")

	rec := httptest.NewRecorder()
	New(fake).Handler().ServeHTTP(rec, req)

	if n := strings.Count(rec.Body.String(), "200 OK"); n != 3 {
		t.Fatalf("got %d contacts, want 3\n%s", n, rec.Body)
	}

	if fake.tokenCalls != 1 {
		t.Errorf("the change token was asked for %d times, want once", fake.tokenCalls)
	}
}

func TestGetAddressObjectRejectsAnUnknownUID(t *testing.T) {
	b := New(newFakeContacts())

	if _, err := b.GetAddressObject(context.Background(), objectPath("nobody@example.com"), nil); err == nil {
		t.Error("an unknown contact was found")
	}
}

// A client may name a resource whatever it likes, and the answer has to come
// back at the name it asked for.
func TestPutAnswersAtTheClientsPath(t *testing.T) {
	fake := newFakeContacts()
	b := New(fake)

	card := make(vcard.Card)
	card.SetValue(vcard.FieldVersion, "4.0")
	card.SetValue(vcard.FieldUID, "new@example.com")
	card.SetValue(vcard.FieldFormattedName, "New Person")

	path := bookPath + "whatever-i-called-it.vcf"

	obj, err := b.PutAddressObject(context.Background(), path, card, nil)
	if err != nil {
		t.Fatalf("PutAddressObject: %v", err)
	}

	if obj.Path != path {
		t.Errorf("answered at %q, want the path the client used", obj.Path)
	}

	if len(fake.put) != 1 {
		t.Errorf("stored %d contacts, want 1", len(fake.put))
	}
}

// Importing an address book saves its contacts one by one.
func TestPutDoesNotFetchTheAddressBook(t *testing.T) {
	fake := newFakeContacts()
	b := New(fake)

	card := make(vcard.Card)
	card.SetValue(vcard.FieldVersion, "4.0")
	card.SetValue(vcard.FieldUID, "new@example.com")
	card.SetValue(vcard.FieldFormattedName, "Jan de Vries")

	put, err := b.PutAddressObject(context.Background(), bookPath+"new.vcf", card, nil)
	if err != nil {
		t.Fatalf("PutAddressObject: %v", err)
	}

	if fake.listCalls != 0 || fake.tokenCalls != 0 {
		t.Errorf("saving one contact listed them %d times and asked for the change token %d times", fake.listCalls, fake.tokenCalls)
	}

	// A client keeps the ETag it is given here, and fetches the contact again
	// when the address book later shows another one.
	served, err := b.GetAddressObject(context.Background(), bookPath+"new.vcf", nil)
	if err != nil {
		t.Fatalf("GetAddressObject: %v", err)
	}

	if put.ETag != served.ETag {
		t.Errorf("saved with ETag %s, then served with %s", put.ETag, served.ETag)
	}
}

func TestPutRejectsACardWithoutUID(t *testing.T) {
	b := New(newFakeContacts())

	card := make(vcard.Card)
	card.SetValue(vcard.FieldVersion, "4.0")

	if _, err := b.PutAddressObject(context.Background(), bookPath+"x.vcf", card, nil); err == nil {
		t.Error("a card with no UID was accepted, leaving nothing to address it by")
	}
}

func TestDeleteRemovesTheContact(t *testing.T) {
	fake := newFakeContacts()
	b := New(fake)

	if err := b.DeleteAddressObject(context.Background(), objectPath("person@example.com")); err != nil {
		t.Fatalf("DeleteAddressObject: %v", err)
	}

	if len(fake.deleted) != 1 || fake.deleted[0] != "person@example.com" {
		t.Errorf("deleted %v, want the contact's UID", fake.deleted)
	}
}

func TestDeleteReportsAMissingContact(t *testing.T) {
	b := New(newFakeContacts())

	if err := b.DeleteAddressObject(context.Background(), objectPath("nobody@example.com")); err == nil {
		t.Error("deleting a contact that is not there succeeded")
	}
}

// RFC 6352 makes the filter optional and an absent one matches everything.
func TestQueryWithoutFilterReturnsEverything(t *testing.T) {
	b := New(newFakeContacts())

	got, err := b.QueryAddressObjects(context.Background(), bookPath, nil)
	if err != nil {
		t.Fatalf("QueryAddressObjects: %v", err)
	}

	if len(got) != 1 {
		t.Errorf("got %d contacts, want 1 — an unfiltered query must not come back empty", len(got))
	}
}

// A failure must surface rather than be served as an empty address book,
// which a client would read as every contact having been deleted.
func TestStoreFailureIsReported(t *testing.T) {
	fake := newFakeContacts()
	fake.err = errors.New("Proton is unreachable")

	if _, err := New(fake).ListAddressObjects(context.Background(), bookPath, nil); err == nil {
		t.Error("a failing store produced an empty address book instead of an error")
	}
}

func TestContactsAreServedAsVersion3(t *testing.T) {
	object, err := New(newFakeContacts()).GetAddressObject(context.Background(), objectPath("person@example.com"), nil)
	if err != nil {
		t.Fatalf("GetAddressObject: %v", err)
	}

	if got := object.Card.Value(vcard.FieldVersion); got != "3.0" {
		t.Errorf("version = %q, want 3.0", got)
	}
}

// Apple's Contacts looks at the home set, not at the address book, to decide
// whether contacts can be imported.
func TestTheHomeSetIsWritable(t *testing.T) {
	ask := func(path, props string) string {
		t.Helper()

		r := httptest.NewRequest("PROPFIND", path, strings.NewReader(`<propfind xmlns="DAV:"><prop>`+props+`</prop></propfind>`))
		r.Header.Set("Depth", "1")
		r.Header.Set("Content-Type", "application/xml")

		w := httptest.NewRecorder()
		New(newFakeContacts()).Handler().ServeHTTP(w, r)

		return w.Body.String()
	}

	const right = "<write-content/>"

	for name, props := range map[string]string{
		"alone":       `<current-user-privilege-set/>`,
		"with others": `<displayname/><current-user-privilege-set/><resourcetype/>`,
	} {
		home, book, _ := strings.Cut(ask(homeSetPath, props), "</response>")

		found, missing, _ := strings.Cut(home, "HTTP/1.1 200 OK")
		if !strings.Contains(found, right) {
			t.Errorf("%s: the home set is not writable:\n%s", name, home)
		}

		if strings.Contains(missing, "current-user-privilege-set") {
			t.Errorf("%s: the home set says both that it is writable and that it does not know:\n%s", name, home)
		}

		if strings.Count(book, "<privilege") != 2 || strings.Contains(book, right) {
			t.Errorf("%s: the address book no longer answers for itself:\n%s", name, book)
		}
	}

	if got := ask(homeSetPath, `<displayname/>`); strings.Contains(got, "privilege") {
		t.Errorf("the rights are given unasked:\n%s", got)
	}
}
