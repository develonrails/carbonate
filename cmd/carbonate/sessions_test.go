package main

import (
	"testing"

	api "github.com/ProtonMail/go-proton-api"
)

func uids(sessions []api.AuthSession) []string {
	out := make([]string, 0, len(sessions))
	for _, s := range sessions {
		out = append(out, s.UID)
	}

	return out
}

func TestStaleSessionsFrenchAccount(t *testing.T) {
	// A French account: Proton translates the client name, the ClientID stays.
	sessions := []api.AuthSession{
		{UID: "old", ClientID: "linux-mail", LocalizedClientName: "Proton Mail pour GNU/Linux", Revocable: true},
		{UID: "web", ClientID: "web-account", LocalizedClientName: "Compte Proton via le web", Revocable: true},
		{UID: "bridge", ClientID: "linux-bridge", LocalizedClientName: "Proton Mail Bridge pour GNU/Linux", Revocable: true},
		{UID: "pinned", ClientID: "linux-mail", LocalizedClientName: "Proton Mail pour GNU/Linux", Revocable: false},
		{UID: "me", ClientID: "linux-mail", LocalizedClientName: "Proton Mail pour GNU/Linux", Revocable: true},
	}

	got := uids(staleSessions(sessions, "me"))
	if len(got) != 1 || got[0] != "old" {
		t.Fatalf("staleSessions = %v, want [old]", got)
	}
}

func TestStaleSessionsNoClientID(t *testing.T) {
	// Without a ClientID, the current session's own name decides.
	sessions := []api.AuthSession{
		{UID: "old", LocalizedClientName: "Proton Mail pour GNU/Linux", Revocable: true},
		{UID: "web", LocalizedClientName: "Compte Proton via le web", Revocable: true},
		{UID: "me", LocalizedClientName: "Proton Mail pour GNU/Linux", Revocable: true},
	}

	got := uids(staleSessions(sessions, "me"))
	if len(got) != 1 || got[0] != "old" {
		t.Fatalf("staleSessions = %v, want [old]", got)
	}
}

func TestStaleSessionsCurrentMissing(t *testing.T) {
	// If the current session is not listed, only the English name matches.
	sessions := []api.AuthSession{
		{UID: "old", ClientID: "linux-mail", LocalizedClientName: "Proton Mail for GNU/Linux", Revocable: true},
		{UID: "fr", ClientID: "linux-mail", LocalizedClientName: "Proton Mail pour GNU/Linux", Revocable: true},
		{UID: "web", ClientID: "web-account", LocalizedClientName: "Proton Account via the web", Revocable: true},
	}

	got := uids(staleSessions(sessions, "me"))
	if len(got) != 1 || got[0] != "old" {
		t.Fatalf("staleSessions = %v, want [old]", got)
	}
}
