package places

import (
	"os"
	"path/filepath"
	"testing"
)

const others = "file:///home/someone/Documents Documents\nsftp://nas/media\n"

func TestURIEscapesTheAt(t *testing.T) {
	if got := URI("someone@proton.me", "127.0.0.1:8080"); got != "dav://someone%40proton.me@127.0.0.1:8080/" {
		t.Errorf("URI = %q", got)
	}
}

func TestBookmarkIsAddedAndOthersKept(t *testing.T) {
	uri := URI("someone@proton.me", "127.0.0.1:8080")

	got := withBookmark(others, uri, Label, "")
	want := others + uri + " Proton Drive\n"

	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}

	// Again is no different: one bookmark, not two.
	if again := withBookmark(got, uri, Label, ""); again != want {
		t.Errorf("adding twice gave\n%s", again)
	}
}

func TestMovedBridgeLeavesNoDeadBookmark(t *testing.T) {
	old := URI("someone@proton.me", "127.0.0.1:8080")
	moved := URI("someone@proton.me", "127.0.0.1:9090")

	got := withBookmark(others+old+" Proton Drive\n", moved, Label, old)

	if got != others+moved+" Proton Drive\n" {
		t.Errorf("after moving:\n%s", got)
	}
}

func TestRemovingLeavesOthersAlone(t *testing.T) {
	uri := URI("someone@proton.me", "127.0.0.1:8080")

	if got := withoutBookmark(others+uri+" Proton Drive\n", uri); got != others {
		t.Errorf("after removing:\n%s", got)
	}

	if got := withoutBookmark(uri+" Proton Drive\n", uri); got != "" {
		t.Errorf("removing the only bookmark left %q", got)
	}
}

func TestBookmarksFileIsWrittenWhole(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FLATPAK_ID", "")
	t.Setenv("XDG_CONFIG_HOME", dir)

	path := filepath.Join(dir, "gtk-3.0", "bookmarks")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, []byte(others), 0o644); err != nil {
		t.Fatal(err)
	}

	uri := URI("someone@proton.me", "127.0.0.1:8080")

	if err := AddBookmark(uri, ""); err != nil {
		t.Fatal(err)
	}

	got, _ := os.ReadFile(path)
	if string(got) != others+uri+" Proton Drive\n" {
		t.Errorf("file after adding:\n%s", got)
	}

	if err := RemoveBookmark(uri); err != nil {
		t.Fatal(err)
	}

	got, _ = os.ReadFile(path)
	if string(got) != others {
		t.Errorf("file after removing:\n%s", got)
	}

	if leftovers, _ := filepath.Glob(filepath.Join(dir, "gtk-3.0", ".bookmarks-*")); len(leftovers) > 0 {
		t.Errorf("temporary files left behind: %v", leftovers)
	}
}

func TestGVfsAttributes(t *testing.T) {
	a, err := gvfsAttributes("someone@proton.me", "127.0.0.1:8080")
	if err != nil {
		t.Fatal(err)
	}

	// What GVfs's dav backend looks up, field for field.
	want := map[string]string{
		"xdg:schema": "org.gnome.keyring.NetworkPassword",
		"user":       "someone@proton.me",
		"server":     "127.0.0.1",
		"protocol":   "http",
		"object":     "carbonate",
		"authtype":   "basic",
		"port":       "8080",
	}

	for k, v := range want {
		if a[k] != v {
			t.Errorf("%s = %q, want %q", k, a[k], v)
		}
	}

	if _, err := gvfsAttributes("someone@proton.me", "localhost"); err == nil {
		t.Error("an address without a port was accepted")
	}
}

func TestALinkedBookmarksFileIsFollowedNotReplaced(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FLATPAK_ID", "")
	t.Setenv("XDG_CONFIG_HOME", dir)

	// The real file lives elsewhere, as with a dotfile manager.
	real := filepath.Join(t.TempDir(), "bookmarks")
	if err := os.WriteFile(real, []byte(others), 0o644); err != nil {
		t.Fatal(err)
	}

	link := filepath.Join(dir, "gtk-3.0", "bookmarks")
	os.MkdirAll(filepath.Dir(link), 0o700)
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}

	uri := URI("someone@proton.me", "127.0.0.1:8080")
	if err := AddBookmark(uri, ""); err != nil {
		t.Fatal(err)
	}

	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced by a file")
	}

	got, _ := os.ReadFile(real)
	if string(got) != others+uri+" Proton Drive\n" {
		t.Errorf("the linked file now holds:\n%s", got)
	}
}

func TestALinkThatCannotBeFollowedIsLeftAlone(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FLATPAK_ID", "")
	t.Setenv("XDG_CONFIG_HOME", dir)

	link := filepath.Join(dir, "gtk-3.0", "bookmarks")
	os.MkdirAll(filepath.Dir(link), 0o700)
	os.Symlink("/nowhere/carbonate-test/bookmarks", link)

	if err := AddBookmark(URI("someone@proton.me", "127.0.0.1:8080"), ""); err == nil {
		t.Fatal("a link to nowhere was written over")
	}

	if fi, _ := os.Lstat(link); fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the link was replaced")
	}
}

func TestAPrivateBookmarksFileStaysPrivate(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FLATPAK_ID", "")
	t.Setenv("XDG_CONFIG_HOME", dir)

	path := filepath.Join(dir, "gtk-3.0", "bookmarks")
	os.MkdirAll(filepath.Dir(path), 0o700)
	os.WriteFile(path, []byte(others), 0o600)

	if err := AddBookmark(URI(FilesUserForTest, "127.0.0.1:8080"), ""); err != nil {
		t.Fatal(err)
	}

	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode after writing = %v, want 0600", fi.Mode().Perm())
	}
}

const FilesUserForTest = "proton-drive"
