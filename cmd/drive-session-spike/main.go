// Command drive-session-spike is a throwaway for the Drive SDK spike, not for
// merging. It signs in to Proton Drive through the browser and writes the
// session — UID, refresh token and salted key password — as JSON to the file
// given, readable by its owner only, for the Node spike to pick up. Point it
// at a test account; delete the file afterwards.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/develonrails/carbonate/internal/proton"
)

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: drive-session-spike <out.json>")
		os.Exit(2)
	}

	ctx := context.Background()

	fork, err := proton.BeginFork(ctx, proton.Drive)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	fmt.Printf("Sign in with the TEST account:\n\n%s\n\nWaiting…\n", fork.URL)

	sess, err := fork.Wait(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	out, _ := json.Marshal(map[string]string{
		"email":        sess.Username,
		"uid":          sess.UID,
		"refreshToken": sess.RefreshToken,
		"keyPassword":  string(sess.SaltedKeyPassword),
		"appVersion":   sess.AppVersion,
	})

	if err := os.WriteFile(os.Args[1], out, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	fmt.Printf("Signed in as %s; session written to %s\n", sess.Username, os.Args[1])
}
