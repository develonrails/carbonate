// Package places puts Proton Drive in the sidebar of GNOME Files, under its
// own name.
//
// GNOME Online Accounts names the location it mounts after the account, so
// Drive shows up as "someone@proton.me" — and an address mounted by hand as
// "127.0.0.1:8080". A bookmark can be called anything, so carbonate adds one
// called Proton Drive, and stores the bridge password where GNOME Files looks
// for it, so that opening the bookmark asks for nothing.
package places

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// Label is what the bookmark is called.
const Label = "Proton Drive"

// URI is the address GNOME Files opens for the bridge at addr, signed in as
// user. The username is part of it so that GVfs finds the stored password.
func URI(user, addr string) string {
	return (&url.URL{Scheme: "dav", User: url.User(user), Host: addr, Path: "/"}).String()
}

// BookmarksFile is GTK's bookmarks, which GNOME Files shows in its sidebar.
//
// Inside the Flatpak the configuration directory is the app's own, so the
// host's is named outright; the manifest grants access to that one folder.
func BookmarksFile() (string, error) {
	if os.Getenv("FLATPAK_ID") != "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}

		return filepath.Join(home, ".config", "gtk-3.0", "bookmarks"), nil
	}

	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, "gtk-3.0", "bookmarks"), nil
}

// withBookmark returns the bookmarks with uri under label, replacing any
// line for drop or for uri itself. Everything else is left as it was.
func withBookmark(content, uri, label, drop string) string {
	lines := without(content, uri, drop)

	return strings.Join(append(lines, uri+" "+label), "\n") + "\n"
}

// withoutBookmark returns the bookmarks without the lines for the URIs given.
func withoutBookmark(content string, uris ...string) string {
	lines := without(content, uris...)
	if len(lines) == 0 {
		return ""
	}

	return strings.Join(lines, "\n") + "\n"
}

func without(content string, uris ...string) []string {
	var kept []string

	for _, line := range strings.Split(strings.TrimRight(content, "\n"), "\n") {
		if line == "" {
			continue
		}

		target, _, _ := strings.Cut(line, " ")
		if contains(uris, target) {
			continue
		}

		kept = append(kept, line)
	}

	return kept
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v != "" && v == s {
			return true
		}
	}

	return false
}

// followLink returns where the bookmarks really are. Dotfile managers keep
// them elsewhere and link them in; inside the Flatpak such a target is often
// out of reach, and reading the link as a missing file — then renaming a new
// one over it — would replace every bookmark with ours.
func followLink(path string) (string, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return path, nil
	}

	if err != nil {
		return "", err
	}

	if fi.Mode()&os.ModeSymlink == 0 {
		return path, nil
	}

	target, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("the bookmarks of Files (%s) are a link to a place Carbonate cannot reach; add Proton Drive to the sidebar by hand", path)
	}

	return target, nil
}

// AddBookmark puts uri in the sidebar as Label. previous, if not empty, is
// a bookmark carbonate added before — for another port or account — and is
// taken out, so a change of address does not leave a dead one behind.
func AddBookmark(uri, previous string) error {
	return editBookmarks(func(content string) string {
		return withBookmark(content, uri, Label, previous)
	})
}

// RemoveBookmark takes carbonate's bookmarks out of the sidebar.
func RemoveBookmark(uris ...string) error {
	return editBookmarks(func(content string) string {
		return withoutBookmark(content, uris...)
	})
}

func editBookmarks(edit func(string) string) error {
	file, err := BookmarksFile()
	if err != nil {
		return err
	}

	path, err := followLink(file)
	if err != nil {
		return err
	}

	content, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("reading the bookmarks of Files: %w", err)
	}

	updated := edit(string(content))
	if updated == string(content) {
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	// Written beside and renamed over, so that Files, which watches the file,
	// never reads half of it.
	tmp, err := os.CreateTemp(filepath.Dir(path), ".bookmarks-*")
	if err != nil {
		return fmt.Errorf("writing the bookmarks of Files: %w", err)
	}
	defer os.Remove(tmp.Name())

	if _, err := tmp.WriteString(updated); err != nil {
		tmp.Close()
		return err
	}

	// The file keeps the permissions it had: someone who made theirs private
	// should not find it readable by everyone after Carbonate wrote to it.
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
	}

	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return err
	}

	if err := tmp.Close(); err != nil {
		return err
	}

	return os.Rename(tmp.Name(), path)
}
