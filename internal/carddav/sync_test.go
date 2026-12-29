package carddav

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-vcard"

	"github.com/develonrails/carbonate/internal/contacts"
)

// answer is a multistatus as a client reads it.
type answer struct {
	Status  int
	Changed []string
	Gone    []string
	Token   string
	Body    string
}

func ask(t *testing.T, b *Backend, token, props string) answer {
	t.Helper()

	r := httptest.NewRequest("REPORT", bookPath, strings.NewReader(`<?xml version="1.0"?><A:sync-collection xmlns:A="DAV:" xmlns:B="urn:ietf:params:xml:ns:carddav">`+
		`<A:sync-token>`+token+`</A:sync-token><A:sync-level>1</A:sync-level><A:prop>`+props+`</A:prop></A:sync-collection>`))
	r.Header.Set("Content-Type", "text/xml")

	w := httptest.NewRecorder()
	b.Handler().ServeHTTP(w, r)

	var read struct {
		Token     string `xml:"DAV: sync-token"`
		Responses []struct {
			Href     string `xml:"DAV: href"`
			Status   string `xml:"DAV: status"`
			Propstat []struct {
				ETag string `xml:"DAV: prop>getetag"`
			} `xml:"DAV: propstat"`
		} `xml:"DAV: response"`
	}

	if err := xml.Unmarshal(w.Body.Bytes(), &read); err != nil {
		t.Fatalf("the answer is no XML: %v\n%s", err, w.Body)
	}

	out := answer{Status: w.Code, Token: read.Token, Body: w.Body.String()}

	for _, one := range read.Responses {
		switch {
		case strings.Contains(one.Status, "404"):
			out.Gone = append(out.Gone, one.Href)
		case len(one.Propstat) == 1 && one.Propstat[0].ETag != "":
			out.Changed = append(out.Changed, one.Href)
		default:
			t.Errorf("%s is neither changed nor gone:\n%s", one.Href, w.Body)
		}
	}

	return out
}

func person(uid string, modified int64) contacts.Contact {
	card := make(vcard.Card)
	card.SetValue(vcard.FieldVersion, "4.0")
	card.SetValue(vcard.FieldUID, uid)
	card.SetValue(vcard.FieldFormattedName, "Jan <"+uid+">")

	return contacts.Contact{ID: "id-" + uid, UID: uid, Modified: time.Unix(modified, 0), Card: card}
}

func (a answer) check(t *testing.T, when string, changed, gone []string) {
	t.Helper()

	paths := func(uids []string) (out []string) {
		for _, uid := range uids {
			out = append(out, objectPath(uid))
		}

		return out
	}

	if a.Status != http.StatusMultiStatus || !slices.Equal(a.Changed, paths(changed)) || !slices.Equal(a.Gone, paths(gone)) {
		t.Errorf("%s: %d, changed %v and gone %v; want changed %v and gone %v", when, a.Status, a.Changed, a.Gone, changed, gone)
	}
}

func TestSyncTellsWhatChanged(t *testing.T) {
	fake := &fakeContacts{people: []contacts.Contact{person("a", 1), person("b", 1), person("c", 1)}}
	b := New(fake)

	first := ask(t, b, "", "<A:getetag/>")
	first.check(t, "the first time", []string{"a", "b", "c"}, nil)

	same := ask(t, b, first.Token, "<A:getetag/>")
	same.check(t, "nothing happened", nil, nil)

	if same.Token != first.Token {
		t.Errorf("nothing happened, and the token went from %s to %s", first.Token, same.Token)
	}

	fake.people = []contacts.Contact{person("a", 1), person("b", 2), person("d", 1)}
	second := ask(t, b, first.Token, "<A:getetag/>")
	second.check(t, "one changed, one new, one deleted", []string{"b", "d"}, []string{"c"})

	fake.people = []contacts.Contact{person("a", 1), person("b", 2), person("c", 3)}
	ask(t, b, second.Token, "<A:getetag/>").check(t, "one deleted, and one back", []string{"c"}, []string{"d"})
	ask(t, b, first.Token, "<A:getetag/>").check(t, "a client that missed the step between", []string{"b", "c"}, []string{"d"})
	ask(t, b, "", "<A:getetag/>").check(t, "a new client", []string{"a", "b", "c"}, nil)
}

// A client on macOS never finds out about a deletion it was not told of.
func TestSyncSurvivesARestart(t *testing.T) {
	file := filepath.Join(t.TempDir(), "contact-changes.json")
	start := func(people ...contacts.Contact) *Backend {
		b := New(&fakeContacts{people: people})
		if err := b.RememberChanges(file, func(err error) { t.Error(err) }); err != nil {
			t.Fatalf("RememberChanges: %v", err)
		}

		return b
	}

	token := ask(t, start(person("a", 1), person("b", 1)), "", "<A:getetag/>").Token
	ask(t, start(person("a", 1)), token, "<A:getetag/>").check(t, "deleted while carbonate was not running", nil, []string{"b"})
}

func TestSyncRefusesATokenItDoesNotKnow(t *testing.T) {
	b := New(newFakeContacts())
	token := ask(t, b, "", "<A:getetag/>").Token

	for _, unknown := range []string{ask(t, New(newFakeContacts()), "", "<A:getetag/>").Token, strings.Replace(token, ":1:", ":2:", 1), "http://example.com/7", "nonsense"} {
		if got := ask(t, b, unknown, "<A:getetag/>"); got.Status != http.StatusForbidden || !strings.Contains(got.Body, "<valid-sync-token/>") {
			t.Errorf("token %q: %d %s", unknown, got.Status, got.Body)
		}
	}
}

// Without the file, tokens given from then on are no good after a restart, and
// must not be taken for ones that are.
func TestSyncWithoutAPlaceToRemember(t *testing.T) {
	file := filepath.Join(t.TempDir(), "gone", "contact-changes.json")
	b, reported := New(newFakeContacts()), 0

	if err := b.RememberChanges(file, func(error) { reported++ }); err != nil {
		t.Fatalf("RememberChanges: %v", err)
	}

	token := ask(t, b, "", "<A:getetag/>").Token
	if reported != 1 {
		t.Errorf("reported %d times that nothing can be remembered, want 1", reported)
	}

	ask(t, b, token, "<A:getetag/>").check(t, "while it runs", nil, nil)
}

func TestSyncTellsOfTheNameAClientChose(t *testing.T) {
	fake := newFakeContacts()
	b := New(fake)
	token := ask(t, b, "", "<A:getetag/>").Token

	if _, err := b.PutAddressObject(t.Context(), bookPath+"mine.vcf", person("new", 1).Card, nil); err != nil {
		t.Fatalf("PutAddressObject: %v", err)
	}

	got := ask(t, b, token, "<A:getetag/>")
	if !slices.Equal(got.Changed, []string{objectPath("new")}) || !slices.Equal(got.Gone, []string{bookPath + "mine.vcf"}) {
		t.Errorf("changed %v, gone %v", got.Changed, got.Gone)
	}

	ask(t, b, got.Token, "<A:getetag/>").check(t, "and then no more", nil, nil)
}

func TestSyncGivesTheContactsWhenAsked(t *testing.T) {
	b := New(&fakeContacts{people: []contacts.Contact{person("a", 1)}})

	if got := ask(t, b, "", "<A:getetag/><B:address-data/>").Body; !strings.Contains(got, "VERSION:3.0") || !strings.Contains(got, "FN:Jan &lt;a&gt;") {
		t.Errorf("the contact is not in the answer:\n%s", got)
	}

	if got := ask(t, b, "", "<A:getetag/>").Body; strings.Contains(got, "VCARD") {
		t.Errorf("the contact is in the answer unasked:\n%s", got)
	}
}

// Contacts on macOS asks for a report only if the address book says that it can,
// where the home set is listed, and has a token to begin from. It does not wait
// for all contacts to be fetched there.
func TestTheAddressBookSaysItCanSync(t *testing.T) {
	for _, at := range []struct{ path, depth string }{{homeSetPath, "1"}, {bookPath, "0"}, {bookPath, "1"}} {
		fake := newFakeContacts()
		body := properties(t, New(fake), at.path, at.depth)

		_, book, _ := strings.Cut(body, "<href>"+bookPath+"</href>")
		book, _, _ = strings.Cut(book, "</response>")

		if strings.Count(book, "<sync-collection/>") != 1 {
			t.Errorf("%s at depth %s: the address book does not offer it once:\n%s", at.path, at.depth, body)
		}

		if tokenIn(body) == "" || strings.Count(book, "<sync-token") != 1 || strings.Count(body, "<sync-token") != 1 {
			t.Errorf("%s at depth %s: want a token for the address book, and for nothing else:\n%s", at.path, at.depth, body)
		}

		if listing := at.path == bookPath && at.depth == "1"; !listing && fake.listCalls != 0 {
			t.Errorf("%s at depth %s: the contacts were fetched", at.path, at.depth)
		}
	}
}

func TestSyncTellsThatAContactIsGoneThatWasOnlyListed(t *testing.T) {
	fake := &fakeContacts{people: []contacts.Contact{person("a", 1), person("b", 1)}}
	b := New(fake)
	token := tokenIn(properties(t, b, homeSetPath, "1"))

	properties(t, b, bookPath, "1")

	fake.people = fake.people[1:]
	if got := ask(t, b, token, "<A:getetag/>"); !slices.Equal(got.Gone, []string{objectPath("a")}) {
		t.Errorf("gone %v, want a", got.Gone)
	}
}

func TestSyncTellsThatAContactIsGoneThatWasOnlySaved(t *testing.T) {
	fake := newFakeContacts()
	b := New(fake)
	token := ask(t, b, "", "<A:getetag/>").Token

	if _, err := b.PutAddressObject(t.Context(), objectPath("new"), person("new", 1).Card, nil); err != nil {
		t.Fatalf("PutAddressObject: %v", err)
	}

	fake.people = fake.people[:1]
	ask(t, b, token, "<A:getetag/>").check(t, "saved, and deleted elsewhere", nil, []string{"new"})
}

// The token is how some clients see whether to ask at all.
func TestTheTokenMovesWithTheContacts(t *testing.T) {
	fake := newFakeContacts()
	b := New(fake)

	reported := ask(t, b, "", "<A:getetag/>").Token
	if got := tokenIn(properties(t, b, bookPath, "0")); got != reported {
		t.Errorf("nothing happened, and the token went from %s to %s", reported, got)
	}

	fake.people = nil
	if got := tokenIn(properties(t, b, bookPath, "0")); got == reported {
		t.Error("a contact is gone, and the token is the same")
	}
}

// Fetching all contacts takes long enough for one to be saved in between.
func TestAContactSavedDuringAReadIsNotGone(t *testing.T) {
	j := newJournal()
	token, from := j.token(""), j.count()

	if err := j.saved("new", "1"); err != nil {
		t.Fatalf("saved: %v", err)
	}

	for _, step := range []struct {
		when string
		from int
		gone []string
	}{{"read before it was saved", from, nil}, {"read after", j.count(), []string{"new"}}} {
		if err := j.update(step.from, nil, nil); err != nil {
			t.Fatalf("update: %v", err)
		}

		if _, gone, _ := j.since(token); !slices.Equal(gone, step.gone) {
			t.Errorf("%s: gone %v, want %v", step.when, gone, step.gone)
		}
	}
}

// properties asks for what Contacts on macOS wants to know before a sync.
func properties(t *testing.T, b *Backend, path, depth string) string {
	t.Helper()

	r := httptest.NewRequest("PROPFIND", path, strings.NewReader(`<A:propfind xmlns:A="DAV:"><A:prop><A:getetag/><A:resourcetype/><A:supported-report-set/><A:sync-token/></A:prop></A:propfind>`))
	r.Header.Set("Depth", depth)
	r.Header.Set("Content-Type", "application/xml")

	w := httptest.NewRecorder()
	b.Handler().ServeHTTP(w, r)

	return w.Body.String()
}

func tokenIn(body string) string {
	_, token, _ := strings.Cut(body, `<sync-token xmlns="DAV:">`)
	token, _, _ = strings.Cut(token, "<")

	return token
}
