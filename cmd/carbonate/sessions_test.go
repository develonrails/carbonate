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

func TestStaleSessionsLeavesUnnamedSessionsAlone(t *testing.T) {
	// Nothing identifies the current session, so nothing identifies the rest
	// either: an empty name must not pair off with another empty name and
	// carry away a session carbonate never opened.
	sessions := []api.AuthSession{
		{UID: "someone-elses-phone", Revocable: true},
		{UID: "web", ClientID: "web-account", LocalizedClientName: "Proton Account via the web", Revocable: true},
		{UID: "me", Revocable: true},
	}

	if got := uids(staleSessions(sessions, "me")); len(got) != 0 {
		t.Fatalf("staleSessions = %v, want none", got)
	}
}

func TestStaleSessionsLeavesCarbonatesOtherServiceAlone(t *testing.T) {
	// Calendar and Drive are separate sessions under app versions of their
	// own, so a run for one does not reach into the other.
	sessions := []api.AuthSession{
		{UID: "drive", ClientID: "external-drive-carbonate", LocalizedClientName: "carbonate", Revocable: true},
		{UID: "old", ClientID: "linux-mail", LocalizedClientName: "Proton Mail pour GNU/Linux", Revocable: true},
		{UID: "me", ClientID: "linux-mail", LocalizedClientName: "Proton Mail pour GNU/Linux", Revocable: true},
	}

	got := uids(staleSessions(sessions, "me"))
	if len(got) != 1 || got[0] != "old" {
		t.Fatalf("staleSessions = %v, want [old]", got)
	}
}
