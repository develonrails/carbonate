package session

import (
	"crypto/rand"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/crypto/nacl/secretbox"
)

// TestLoadsSessionFromBeforeAppVersion writes a session file exactly as
// carbonate did before sessions recorded their app version, and checks it
// still opens with everything an update needs to keep serving: the tokens,
// the mailbox password, and no app version — which the proton package reads
// as the linux-mail every such session was created under.
func TestLoadsSessionFromBeforeAppVersion(t *testing.T) {
	// The plaintext of an old file: these fields, these names, nothing more.
	old := map[string]any{
		"Username":          "someone@proton.me",
		"UserID":            "user-id",
		"UID":               "session-uid",
		"RefreshToken":      "refresh-token",
		"MailboxPassword":   []byte("mailbox-password"),
		"SaltedKeyPassword": []byte("salted"),
	}

	plaintext, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}

	salt := make([]byte, saltLen)
	var nonce [24]byte

	if _, err := rand.Read(salt); err != nil {
		t.Fatal(err)
	}

	if _, err := rand.Read(nonce[:]); err != nil {
		t.Fatal(err)
	}

	key, err := deriveKey("bridge-password", salt)
	if err != nil {
		t.Fatal(err)
	}

	data, err := json.Marshal(envelope{Version: 1, Salt: salt, Nonce: nonce[:], Box: secretbox.Seal(nil, plaintext, &nonce, key)})
	if err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := Load(path, "bridge-password")
	if err != nil {
		t.Fatalf("an old session no longer opens: %v", err)
	}

	if got.UID != "session-uid" || got.RefreshToken != "refresh-token" {
		t.Errorf("tokens lost: %+v", got)
	}

	if string(got.MailboxPassword) != "mailbox-password" || string(got.SaltedKeyPassword) != "salted" {
		t.Errorf("key material lost: %+v", got)
	}

	if got.AppVersion != "" {
		t.Errorf("AppVersion = %q, want empty for an old session", got.AppVersion)
	}
}

// TestDrivePathSitsBesideTheSession keeps both sessions in the directory
// carbonate already owns and the Flatpak already persists.
func TestDrivePathSitsBesideTheSession(t *testing.T) {
	if got := DrivePath("/home/x/.config/carbonate/auth.json"); got != "/home/x/.config/carbonate/drive.json" {
		t.Errorf("DrivePath = %q", got)
	}
}
