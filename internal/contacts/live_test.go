package contacts_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/ProtonMail/gopenpgp/v2/crypto"
	"github.com/emersion/go-vcard"

	"github.com/develonrails/carbonate/internal/contacts"
	"github.com/develonrails/carbonate/internal/protontest"
)

// card builds a vCard with a name, an address and a phone number, so that a
// test covers both halves of the split: the fields Proton must be able to
// read, and the ones it must not.
func card(uid, name string) vcard.Card {
	c := make(vcard.Card)
	c.SetValue(vcard.FieldVersion, "4.0")
	c.SetValue(vcard.FieldUID, uid)
	c.SetValue(vcard.FieldFormattedName, name)
	c.SetValue(vcard.FieldEmail, "someone@example.com")
	c.SetValue(vcard.FieldTelephone, "+31600000000")

	return c
}

func TestPutThenListReturnsTheContact(t *testing.T) {
	conn := protontest.New(t).Connect(t)
	ctx := context.Background()

	if _, created, err := contacts.NewBook(conn).Put(ctx, card("one@example.com", "Jan Jansen")); err != nil {
		t.Fatalf("Put: %v", err)
	} else if !created {
		t.Error("the first write of a UID reported a replacement")
	}

	all, unreadable, err := contacts.List(ctx, conn)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(unreadable) != 0 {
		t.Errorf("carbonate could not read back what it wrote: %v", unreadable)
	}

	if len(all) != 1 {
		t.Fatalf("got %d contacts, want 1", len(all))
	}

	if got := all[0].Card.Value(vcard.FieldFormattedName); got != "Jan Jansen" {
		t.Errorf("FN = %q", got)
	}

	// The phone number lives in the encrypted card. Getting it back proves
	// the encrypted half survived the round trip, not just the signed one.
	if got := all[0].Card.Value(vcard.FieldTelephone); got != "+31600000000" {
		t.Errorf("TEL = %q, want the number back from the encrypted card", got)
	}
}

// Writing the same UID twice must replace rather than accumulate. A client
// that re-saves a contact would otherwise fill the address book with copies.
func TestPutTwiceReplaces(t *testing.T) {
	conn := protontest.New(t).Connect(t)
	ctx := context.Background()

	if _, _, err := contacts.NewBook(conn).Put(ctx, card("one@example.com", "Jan Jansen")); err != nil {
		t.Fatalf("first Put: %v", err)
	}

	_, created, err := contacts.NewBook(conn).Put(ctx, card("one@example.com", "Jan de Jong"))
	if err != nil {
		t.Fatalf("second Put: %v", err)
	}

	if created {
		t.Error("writing an existing UID reported a creation")
	}

	all, _, err := contacts.List(ctx, conn)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(all) != 1 {
		t.Fatalf("got %d contacts, want 1 — the second write did not replace", len(all))
	}

	if got := all[0].Card.Value(vcard.FieldFormattedName); got != "Jan de Jong" {
		t.Errorf("FN = %q, want the second write", got)
	}
}

func TestDeleteRemovesTheContact(t *testing.T) {
	conn := protontest.New(t).Connect(t)
	ctx := context.Background()

	if _, _, err := contacts.NewBook(conn).Put(ctx, card("one@example.com", "Jan Jansen")); err != nil {
		t.Fatalf("Put: %v", err)
	}

	found, err := contacts.NewBook(conn).Delete(ctx, "one@example.com")
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if !found {
		t.Error("Delete did not find the contact it had just written")
	}

	all, _, err := contacts.List(ctx, conn)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(all) != 0 {
		t.Errorf("the contact is still listed after being deleted: %v", all)
	}
}

func TestDeleteReportsAnUnknownUID(t *testing.T) {
	conn := protontest.New(t).Connect(t)

	found, err := contacts.NewBook(conn).Delete(context.Background(), "never-written@example.com")
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}

	if found {
		t.Error("Delete claimed to have removed a contact that was never there")
	}
}

// Proton encrypts and signs a contact with the account's user key, and reads
// it back with that key alone. carbonate used the address key, and the result
// was a contact Proton itself could not open — invisible from this side,
// because carbonate could read back everything it had written.
//
// So the check is not "can we read our own write", which passed throughout.
// It is "can the user key alone read it", which is what Proton will do.
func TestContactsAreEncryptedToTheUserKey(t *testing.T) {
	conn := protontest.New(t).Connect(t)
	ctx := context.Background()

	if _, _, err := contacts.NewBook(conn).Put(ctx, card("one@example.com", "Jan Jansen")); err != nil {
		t.Fatalf("Put: %v", err)
	}

	index, err := conn.Client.GetAllContacts(ctx)
	if err != nil {
		t.Fatalf("GetAllContacts: %v", err)
	}

	if len(index) != 1 {
		t.Fatalf("got %d contacts, want 1", len(index))
	}

	stored, err := conn.Client.GetContact(ctx, index[0].ID)
	if err != nil {
		t.Fatalf("GetContact: %v", err)
	}

	if _, err := stored.Cards.Merge(conn.UserKR); err != nil {
		t.Fatalf("Proton could not open the contact carbonate wrote: %v", err)
	}
}

// An account that has replaced its key keeps the old one, to read what was
// written with it. Proton refuses a contact encrypted to both.
func TestPutWithAReplacedUserKey(t *testing.T) {
	conn := protontest.New(t).Connect(t)
	ctx := context.Background()

	old, err := crypto.GenerateKey("old", "old@example.com", "x25519", 0)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}

	if err := conn.UserKR.AddKey(old); err != nil {
		t.Fatalf("AddKey: %v", err)
	}

	if _, _, err := contacts.NewBook(conn).Put(ctx, card("one@example.com", "Jan Jansen")); err != nil {
		t.Fatalf("Put: %v", err)
	}

	all, _, err := contacts.List(ctx, conn)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(all) != 1 {
		t.Errorf("got %d contacts, want 1", len(all))
	}
}

// The same Book remembers what it wrote, and has to notice what others did.
func TestBookKeepsUpWithOtherClients(t *testing.T) {
	conn := protontest.New(t).Connect(t)
	ctx := context.Background()
	ours, theirs := contacts.NewBook(conn), contacts.NewBook(conn)

	put := func(book *contacts.Book, uid, name string, want bool) contacts.Contact {
		t.Helper()

		stored, created, err := book.Put(ctx, card(uid, name))
		if err != nil {
			t.Fatalf("Put %s: %v", name, err)
		}

		if created != want {
			t.Errorf("Put %s: created is %v, want %v", name, created, want)
		}

		return stored
	}

	put(ours, "one@example.com", "Jan Jansen", true)
	put(ours, "one@example.com", "Jan de Jong", false)
	put(theirs, "two@example.com", "Piet Jansen", true)
	last := put(ours, "two@example.com", "Piet de Jong", false)

	if found, err := theirs.Delete(ctx, "one@example.com"); err != nil || !found {
		t.Fatalf("Delete: %v, %v", found, err)
	}

	if found, err := ours.Delete(ctx, "one@example.com"); err != nil || found {
		t.Errorf("deleting what another client deleted: %v, %v", found, err)
	}

	all, _, err := contacts.List(ctx, conn)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	if len(all) != 1 || all[0].Card.Value(vcard.FieldFormattedName) != "Piet de Jong" {
		t.Fatalf("left with %v, want Piet de Jong alone", all)
	}

	if all[0].ID != last.ID || !all[0].Modified.Equal(last.Modified) {
		t.Errorf("Put returned %s at %v, and it is listed as %s at %v", last.ID, last.Modified, all[0].ID, all[0].Modified)
	}
}

// With enough contacts to make it worth it, only what changed is read again.
func TestRereadReadsWhatChanged(t *testing.T) {
	conn := protontest.New(t).Connect(t)
	ctx := context.Background()
	book := contacts.NewBook(conn)

	put := func(uid, name string) {
		t.Helper()

		if _, _, err := book.Put(ctx, card(uid, name)); err != nil {
			t.Fatalf("Put %s: %v", uid, err)
		}
	}

	for i := range 52 {
		put(fmt.Sprintf("%d@example.com", i), "Jan Jansen")
	}

	before, _, err := contacts.List(ctx, conn)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	// Known to be different from what Proton has, to see where it comes from.
	for _, c := range before {
		c.Card.SetValue(vcard.FieldFormattedName, "remembered")
	}

	check := func(when string, want map[string]string, total int) {
		t.Helper()

		now, unreadable, err := contacts.Reread(ctx, conn, before)
		if err != nil || len(unreadable) != 0 {
			t.Fatalf("%s: %v, unreadable %v", when, err, unreadable)
		}

		if len(now) != total {
			t.Errorf("%s: got %d contacts, want %d", when, len(now), total)
		}

		for _, c := range now {
			name := want[c.UID]
			if name == "" {
				name = "remembered"
			}

			if got := c.Card.Value(vcard.FieldFormattedName); got != name {
				t.Errorf("%s: %s is called %q, want %q", when, c.UID, got, name)
			}
		}

		before = now
	}

	put("7@example.com", "Piet Jansen")
	check("one changed", map[string]string{"7@example.com": "Piet Jansen"}, 52)

	put("new@example.com", "Piet de Jong")
	check("one added", map[string]string{"7@example.com": "Piet Jansen", "new@example.com": "Piet de Jong"}, 53)

	if _, err := book.Delete(ctx, "7@example.com"); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	check("one deleted", map[string]string{"new@example.com": "Piet de Jong"}, 52)
}
