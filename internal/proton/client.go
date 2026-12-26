// Package proton wraps Proton's private API: SRP authentication, key
// unlocking, and the event-loop endpoint used for delta sync.
//
// It builds on go-proton-api, the library underneath the official Proton Mail
// Bridge, rather than reimplementing SRP and OpenPGP handling.
package proton

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"

	api "github.com/ProtonMail/go-proton-api"
	"github.com/ProtonMail/gopenpgp/v2/crypto"

	"github.com/develonrails/carbonate/internal/session"
)

// ErrWrongMailboxPassword means the password did not unlock any of the user's
// keys. Proton cannot tell us this directly, because the unlock happens
// locally.
var ErrWrongMailboxPassword = errors.New("mailbox password did not unlock any keys")

// ErrFIDO2Unsupported is returned for accounts whose only second factor is a
// security key.
var ErrFIDO2Unsupported = errors.New("account requires a FIDO2 security key, which carbonate does not support yet")

// defaultAppVersion identifies carbonate to Proton.
//
// The shape is Proton's, and only part of it is load-bearing. Tried against
// the live API:
//
//	linux-mail@1.0.0      accepted
//	linux-mail@0.0.1      accepted
//	linux-mail@99.99.99   accepted
//	carbonate@1.0.0       2064, platform and product must be separated
//	linux-calendar@5.0.0  5002, invalid app version
//	linux-bridge@3.0.0    8004, operation not allowed
//
// So the version number is not checked at all, and the product is checked
// against a list carbonate is not on. "mail" is what works. "bridge" — what
// carbonate actually is — is refused outright, which is worth knowing before
// anyone decides to be more honest here. Since late 2026 Proton refuses
// linux-mail to new logins on free plans as well (9200), by password or
// through the browser; see fork.go.
//
// CARBONATE_APP_VERSION overrides it, for the day this stops being true.
const defaultAppVersion = "linux-mail@1.0.0"

// versionOverride is CARBONATE_APP_VERSION, empty when it is not set.
func versionOverride() string {
	return os.Getenv("CARBONATE_APP_VERSION")
}

// appVersion is what a session being created identifies as.
func appVersion() string {
	if v := versionOverride(); v != "" {
		return v
	}

	return defaultAppVersion
}

// VersionFor is what a session that already exists identifies as: the
// version it was created under, which is recorded in the session itself.
//
// The override deliberately does not apply here. Proton ties a session to the
// app version that asked for it, so speaking a different one on a refresh is
// what gets an existing session refused — and a Drive session created as
// DriveAppVersion would otherwise be resumed as linux-mail, or as whatever
// the environment happened to say. Setting the override changes what the
// *next* session is created as, and that session then keeps it for life.
//
// A session from before carbonate recorded a version has nothing to go on, so
// the override still speaks for those: it is the only way to say what they
// are.
func VersionFor(sessionVersion string) string {
	if sessionVersion != "" {
		return sessionVersion
	}

	return appVersion()
}

// apiURL returns the Proton API host. Empty means the production API; tests
// point this at a fake server.
func apiURL() string {
	return os.Getenv("CARBONATE_API_URL")
}

// Prompter supplies the interactive parts of login. The caller owns terminal
// handling so this package stays testable and headless-friendly.
type Prompter interface {
	// Password reads a secret without echoing it.
	Password(prompt string) ([]byte, error)
	// Line reads a visible line, such as a TOTP code.
	Line(prompt string) (string, error)
	// Verify answers a human-verification challenge: the caller shows the
	// message, which contains a URL, and returns the token the person brings
	// back. Returning an error abandons the login.
	Verify(message string) (string, error)
}

// Conn is a live, authenticated connection to Proton.
type Conn struct {
	Manager *api.Manager
	Client  *api.Client

	// UserKR is the unlocked user keyring. Address and calendar keys are
	// unlocked through it, not directly from the mailbox password.
	UserKR *crypto.KeyRing

	// saltedKeyPass is the mailbox password after salting. Modern address keys
	// carry a token that the user keyring opens, but legacy ones still need
	// this passphrase directly.
	saltedKeyPass []byte

	// version is the app version this session identifies as.
	version string

	// Credentials for raw requests, kept current as Proton rotates them.
	mu          sync.RWMutex
	uid         string
	accessToken string

	// refresh provokes go-proton-api into renewing the access token, which
	// fires the auth handler that updates the credentials above. Held as a
	// function so the retry can be exercised without a live client.
	refresh func(ctx context.Context) error

	onClose []func()
}

// setCredentials records the tokens used for raw requests.
func (c *Conn) setCredentials(uid, accessToken string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.uid, c.accessToken = uid, accessToken
}

// Get performs an authenticated GET against a Proton API path and decodes the
// JSON response into out.
//
// go-proton-api's structs have drifted from the live API — a calendar's name,
// for example, moved into the member object and is no longer decoded at all —
// so carbonate occasionally needs the response as Proton actually sends it.
func (c *Conn) Get(ctx context.Context, path string, out any) error {
	return c.do(ctx, http.MethodGet, path, nil, out)
}

// Put sends body as JSON and decodes the response into out.
//
// Proton's calendar write path is a single PUT .../events/sync that carries
// create, update and delete as differently shaped entries.
func (c *Conn) Put(ctx context.Context, path string, body, out any) error {
	return c.do(ctx, http.MethodPut, path, body, out)
}

// Post sends body as JSON and decodes the response into out.
//
// Creating a calendar, and giving it a key, are the two places Proton wants
// a POST; go-proton-api has neither.
func (c *Conn) Post(ctx context.Context, path string, body, out any) error {
	return c.do(ctx, http.MethodPost, path, body, out)
}

func (c *Conn) do(ctx context.Context, method, path string, body, out any) error {
	status, err := c.attempt(ctx, method, path, body, out)
	if err != nil {
		return err
	}

	if status != http.StatusUnauthorized {
		return nil
	}

	// Raw requests carry a snapshot of the access token, and Proton expires
	// them. go-proton-api refreshes on its own 401s, so provoke one cheaply:
	// it fires the auth handler, which updates our copy. Then try once more.
	if c.refresh == nil {
		return fmt.Errorf("requesting %s: unauthorised, and there is no way to refresh the token", path)
	}

	if err := c.refresh(ctx); err != nil {
		return fmt.Errorf("refreshing expired token: %w", err)
	}

	status, err = c.attempt(ctx, method, path, body, out)
	if err != nil {
		return err
	}

	if status == http.StatusUnauthorized {
		return fmt.Errorf("requesting %s: still unauthorised after refreshing the token", path)
	}

	return nil
}

// attempt makes one request. It returns the status code when the request was
// rejected in a way worth retrying, and otherwise reports the failure.
func (c *Conn) attempt(ctx context.Context, method, path string, body, out any) (int, error) {
	c.mu.RLock()
	uid, token := c.uid, c.accessToken
	c.mu.RUnlock()

	var payload io.Reader

	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, fmt.Errorf("encoding request for %s: %w", path, err)
		}

		payload = bytes.NewReader(encoded)
	}

	req, err := http.NewRequestWithContext(ctx, method, hostURL()+path, payload)
	if err != nil {
		return 0, fmt.Errorf("building request for %s: %w", path, err)
	}

	version := c.version
	if version == "" {
		version = appVersion()
	}

	req.Header.Set("x-pm-appversion", version)
	req.Header.Set("x-pm-uid", uid)
	req.Header.Set("Authorization", "Bearer "+token)

	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, fmt.Errorf("requesting %s: %w", path, err)
	}
	defer res.Body.Close()

	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return 0, fmt.Errorf("reading %s: %w", path, err)
	}

	if os.Getenv("CARBONATE_DEBUG") != "" {
		fmt.Fprintf(os.Stderr, "carbonate: %s %s -> %s\n%s\n", method, path, res.Status, raw)
	}

	if res.StatusCode == http.StatusUnauthorized {
		return res.StatusCode, nil
	}

	if res.StatusCode < 200 || res.StatusCode > 299 {
		// Proton puts the useful reason in the body, not the status line.
		return res.StatusCode, fmt.Errorf("requesting %s: %s: %s", path, res.Status, strings.TrimSpace(string(raw)))
	}

	if out == nil {
		return res.StatusCode, nil
	}

	if err := json.Unmarshal(raw, out); err != nil {
		return res.StatusCode, fmt.Errorf("decoding %s: %w", path, err)
	}

	return res.StatusCode, nil
}

// AddressKeyRing unlocks the keys of a single address.
func (c *Conn) AddressKeyRing(addr api.Address) (*crypto.KeyRing, error) {
	kr, err := addr.Keys.Unlock(c.saltedKeyPass, c.UserKR)
	if err != nil {
		return nil, fmt.Errorf("unlocking keys for %s: %w", addr.Email, err)
	}

	if kr == nil || kr.CountDecryptionEntities() == 0 {
		return nil, fmt.Errorf("no usable keys for address %s", addr.Email)
	}

	return kr, nil
}

// PublicKeyRing returns the keys an address can be encrypted to, or nil when
// there are none to encrypt to.
//
// Proton answers for any address, inside or out, so the recipient type is what
// tells an account apart from an outsider: only an internal recipient has keys
// we may encrypt to. Obsolete keys are dropped — Proton keeps them so that old
// mail stays readable, not so that new mail can be sent to them.
func (c *Conn) PublicKeyRing(ctx context.Context, address string) (*crypto.KeyRing, error) {
	keys, recipient, err := c.Client.GetPublicKeys(ctx, address)
	if err != nil {
		return nil, fmt.Errorf("fetching public keys for %s: %w", address, err)
	}

	if recipient != api.RecipientTypeInternal {
		return nil, nil
	}

	usable := make(api.PublicKeys, 0, len(keys))

	for _, key := range keys {
		if key.Flags&api.KeyStateActive != 0 {
			usable = append(usable, key)
		}
	}

	if len(usable) == 0 {
		return nil, nil
	}

	kr, err := usable.GetKeyRing()
	if err != nil {
		return nil, fmt.Errorf("building a keyring for %s: %w", address, err)
	}

	return kr, nil
}

// ErrSessionLostScope means Proton has demoted the session. It happens when a
// client holds more sessions than Proton allows: rather than refusing the
// newest, it strips scope from older ones, so the failure surfaces later on an
// unrelated request and looks like a permissions problem.
var ErrSessionLostScope = errors.New("this Proton session no longer has full access; log in again")

// Codes Proton returns that mean something carbonate can explain better than
// the bare message does.
const (
	// scopeCode: the session may no longer make this request.
	scopeCode = 9101

	// versionCode: the client version reported at login is no longer accepted.
	versionCode = 5003
)

// ErrAppVersionRejected means Proton no longer accepts the version carbonate
// reports. The value is a guess that happens to be recognised, so this will
// come true eventually.
var ErrAppVersionRejected = errors.New("Proton no longer accepts the version carbonate reports; set CARBONATE_APP_VERSION to a version it recognises")

// explainVersion turns Proton's rejection of the client version into
// something that names the knob to turn.
func explainVersion(err error) error {
	if err == nil || !strings.Contains(err.Error(), strconv.Itoa(versionCode)) {
		return err
	}

	return fmt.Errorf("%w (%v)", ErrAppVersionRejected, err)
}

// explainScope turns Proton's bare complaint about scope into something
// actionable.
func explainScope(err error) error {
	if err == nil || !strings.Contains(err.Error(), strconv.Itoa(scopeCode)) {
		return err
	}

	return fmt.Errorf("%w (%v)", ErrSessionLostScope, err)
}

// UID identifies the session this connection is using.
func (c *Conn) UID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()

	return c.uid
}

// Sessions lists the Proton sessions open for this account.
func (c *Conn) Sessions(ctx context.Context) ([]api.AuthSession, error) {
	return c.Client.AuthSessions(ctx)
}

// RevokeOtherSessions ends every session except this one.
//
// This logs out other clients too — the web app, a phone — so it is never
// done on carbonate's own initiative.
func (c *Conn) RevokeOtherSessions(ctx context.Context) error {
	return c.Client.AuthRevokeAll(ctx)
}

// RevokeSession ends a Proton session by its UID.
//
// Used to retire the session being replaced at login: Proton keeps a limited
// number, and leaving them behind eventually costs the newest one its scope.
func (c *Conn) RevokeSession(ctx context.Context, uid string) error {
	return c.Client.AuthRevoke(ctx, uid)
}

// verifyAndRetry asks a person to answer Proton's challenge and tries the
// login again with their answer.
func verifyAndRetry(ctx context.Context, m *api.Manager, username string, password []byte, details *api.APIHVDetails, p Prompter) (*api.Client, api.Auth, error) {
	// Both are wrapped: a front end needs to tell a person who chose to stop
	// from one who could not go on.
	token, err := verificationToken(details, p)
	if err != nil {
		return nil, api.Auth{}, fmt.Errorf("%w: %w", ErrVerificationNeeded, err)
	}

	if strings.TrimSpace(token) == "" {
		return nil, api.Auth{}, ErrVerificationNeeded
	}

	c, auth, err := m.NewClientWithLoginWithHVToken(ctx, username, password, solved(details, token))

	// The same demand again reads as Proton asking for the first time, when
	// what happened is that it did not take the answer.
	if humanVerification(err) != nil {
		return nil, api.Auth{}, fmt.Errorf("%w (%v)", ErrVerificationRefused, err)
	}

	return c, auth, err
}

// ContactKeyRing unlocks everything a contact might be encrypted to: the
// primary address keys and the account's own user keys.
//
// Which of the two Proton picks depends on the client that wrote the contact.
// The web app encrypts to the user key; the keys carbonate was built against
// are the address ones. A keyring holding both reads either, and OpenPGP
// picks the matching key by its id, so nothing has to guess.
//
// Getting this wrong is not a contact that arrives blank — it is a hard
// decryption failure, and the listing stops at it. One unreadable card takes
// the whole address book down with it.
func (c *Conn) ContactKeyRing(ctx context.Context) (*crypto.KeyRing, error) {
	addrKR, err := c.PrimaryAddressKeyRing(ctx)
	if err != nil {
		return nil, err
	}

	kr, err := crypto.NewKeyRing(nil)
	if err != nil {
		return nil, fmt.Errorf("building the contact keyring: %w", err)
	}

	for _, key := range append(addrKR.GetKeys(), c.UserKR.GetKeys()...) {
		if err := kr.AddKey(key); err != nil {
			return nil, fmt.Errorf("building the contact keyring: %w", err)
		}
	}

	return kr, nil
}

// ContactWriteKeyRing is what a contact is encrypted and signed with.
//
// Proton's own apps use the account's user key for both, and read contacts
// back with it alone. Writing with the address key instead produces a contact
// Proton cannot open: its web app shows "The decryption of the encrypted
// content failed" and offers to discard the data. carbonate could still read
// what it had written, so nothing looked wrong from this side.
//
// Reading stays broader — see ContactKeyRing — because contacts written
// before this, or by a client that made the same assumption, are still on the
// address key and should keep opening.
//
// Only the first key, the account's primary one. An account that has replaced
// its key still holds the old one, and Proton refuses a contact encrypted to
// both with code 2060, "Invalid PGP packets".
func (c *Conn) ContactWriteKeyRing() (*crypto.KeyRing, error) {
	kr, err := c.UserKR.FirstKey()
	if err != nil {
		return nil, fmt.Errorf("selecting the primary user key: %w", err)
	}

	return kr, nil
}

// PrimaryAddressKeyRing unlocks the keys of the account's primary address.
func (c *Conn) PrimaryAddressKeyRing(ctx context.Context) (*crypto.KeyRing, error) {
	addresses, err := c.Client.GetAddresses(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching addresses: %w", err)
	}

	// Addresses come back ordered; the first one that can receive is the one
	// Proton treats as primary.
	for _, addr := range addresses {
		if addr.Status != api.AddressStatusEnabled {
			continue
		}

		return c.AddressKeyRing(addr)
	}

	return nil, fmt.Errorf("account has no enabled address")
}

// CalendarKeys is everything needed to read or write a calendar's events.
type CalendarKeys struct {
	// MemberID identifies our membership. Writes are attributed to it.
	MemberID string

	// Email is the address that membership belongs to. Proton requires an
	// event with attendees to name an organiser, and this is ours.
	Email string

	// Addresses are all of the account's, any of which a client may take for
	// ours.
	Addresses []string

	// CalKR decrypts and encrypts event content.
	CalKR *crypto.KeyRing

	// AddrKR verifies signatures on read, and makes them on write. Proton
	// rejects an event signed with anything but the member's own address key.
	AddrKR *crypto.KeyRing
}

// CalendarKeys unlocks a calendar's keys.
//
// A calendar key is wrapped in a passphrase encrypted to a member's address
// key, so the address keyring is needed both to get in and to handle the
// signatures on event parts.
func (c *Conn) CalendarKeys(ctx context.Context, calendarID string) (*CalendarKeys, error) {
	members, err := c.Client.GetCalendarMembers(ctx, calendarID)
	if err != nil {
		return nil, fmt.Errorf("fetching calendar members: %w", err)
	}

	addresses, err := c.Client.GetAddresses(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching addresses: %w", err)
	}

	// Membership is recorded by email, so pair it back up with our address.
	var member api.CalendarMember
	var addr api.Address

	for _, m := range members {
		for _, a := range addresses {
			if strings.EqualFold(m.Email, a.Email) {
				member, addr = m, a
			}
		}
	}

	if member.ID == "" {
		return nil, fmt.Errorf("no membership of calendar %s belongs to this account", calendarID)
	}

	addrKR, err := c.AddressKeyRing(addr)
	if err != nil {
		return nil, err
	}

	passphrase, err := c.Client.GetCalendarPassphrase(ctx, calendarID)
	if err != nil {
		return nil, fmt.Errorf("fetching calendar passphrase: %w", err)
	}

	raw, err := passphrase.Decrypt(member.ID, addrKR)
	if err != nil {
		return nil, fmt.Errorf("decrypting calendar passphrase: %w", err)
	}

	keys, err := c.Client.GetCalendarKeys(ctx, calendarID)
	if err != nil {
		return nil, fmt.Errorf("fetching calendar keys: %w", err)
	}

	calKR, err := keys.Unlock(raw)
	if err != nil {
		return nil, fmt.Errorf("unlocking calendar keys: %w", err)
	}

	own := make([]string, 0, len(addresses))
	for _, a := range addresses {
		own = append(own, a.Email)
	}

	return &CalendarKeys{MemberID: member.ID, Email: addr.Email, Addresses: own, CalKR: calKR, AddrKR: addrKR}, nil
}

// OnClose registers work to run when the connection is closed, so that a
// caller holding a resource for the connection's lifetime can let it go
// without tracking the connection itself.
func (c *Conn) OnClose(fn func()) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.onClose = append(c.onClose, fn)
}

// Close releases the client, its underlying manager, and anything registered
// with OnClose.
func (c *Conn) Close() {
	if c.Client != nil {
		c.Client.Close()
	}

	if c.Manager != nil {
		c.Manager.Close()
	}

	c.mu.Lock()
	handlers := c.onClose
	c.onClose = nil
	c.mu.Unlock()

	for _, fn := range handlers {
		fn()
	}
}

func newManager(version string) *api.Manager {
	opts := []api.Option{api.WithAppVersion(version)}

	if u := apiURL(); u != "" {
		opts = append(opts, api.WithHostURL(u))
	}

	// CARBONATE_DEBUG dumps full requests and responses, including access
	// tokens and encrypted payloads. For diagnosing API drift, not for
	// everyday use.
	//
	// It is also where the library's own HTTP logging belongs. Left alone,
	// resty narrates every failed request to stderr as it happens — which
	// carbonate then catches and explains in its own words, so one problem
	// arrives as three lines, two of them written for nobody. Silencing it
	// loses no information: the failure still travels up as an error.
	if os.Getenv("CARBONATE_DEBUG") != "" {
		opts = append(opts, api.WithDebug(true))
	} else {
		opts = append(opts, api.WithLogger(quietLogger{}))
	}

	return api.New(opts...)
}

// quietLogger discards the HTTP client's running commentary.
//
// It satisfies resty's logger interface without importing resty: the methods
// are all carbonate needs to say that it would rather do the talking.
type quietLogger struct{}

func (quietLogger) Errorf(string, ...any) {}
func (quietLogger) Warnf(string, ...any)  {}
func (quietLogger) Debugf(string, ...any) {}

// Login performs a full interactive login and returns a session ready to be
// persisted. It verifies the mailbox password before returning, so a stored
// session is always one that actually works.
func Login(ctx context.Context, username string, loginPassword []byte, p Prompter) (*session.Session, error) {
	m, err := newAnonymousManager(ctx)
	if err != nil {
		return nil, err
	}
	defer m.Close()

	c, auth, err := m.NewClientWithLogin(ctx, username, loginPassword)

	// Proton may ask for proof that a person is present. The challenge has to
	// be answered in a browser, so the login is retried with what they bring
	// back rather than solved here.
	if details := humanVerification(err); details != nil {
		c, auth, err = verifyAndRetry(ctx, m, username, loginPassword, details, p)
	}

	if err != nil {
		return nil, fmt.Errorf("login failed: %w", explainVersion(err))
	}
	defer c.Close()

	switch {
	case auth.TwoFA.Enabled&api.HasTOTP != 0:
		code, err := p.Line("Two-factor code: ")
		if err != nil {
			return nil, err
		}

		if err := c.Auth2FA(ctx, api.Auth2FAReq{TwoFactorCode: code}); err != nil {
			return nil, fmt.Errorf("two-factor authentication failed: %w", err)
		}

	case auth.TwoFA.Enabled&api.HasFIDO2 != 0:
		return nil, ErrFIDO2Unsupported
	}

	mailboxPassword, err := mailboxPasswordFor(auth, loginPassword, p)
	if err != nil {
		return nil, err
	}

	user, err := c.GetUser(ctx)
	if err != nil {
		return nil, fmt.Errorf("fetching user: %w", err)
	}

	_, salted, err := unlock(ctx, c, user, mailboxPassword)
	if err != nil {
		return nil, err
	}

	return &session.Session{
		Username:          username,
		UserID:            user.ID,
		UID:               auth.UID,
		RefreshToken:      auth.RefreshToken,
		MailboxPassword:   mailboxPassword,
		SaltedKeyPassword: salted,
	}, nil
}

// mailboxPasswordFor returns the password that unlocks the user's keys.
//
// Most accounts use one password for both jobs. In two-password mode they are
// separate: the login password only proves who you are to Proton, while the
// mailbox password never leaves the machine and is the only thing that can
// decrypt anything. Reusing the login password there would fail later, at the
// unlock, with an error that says nothing about a second password existing.
func mailboxPasswordFor(auth api.Auth, loginPassword []byte, p Prompter) ([]byte, error) {
	if auth.PasswordMode != api.TwoPasswordMode {
		return loginPassword, nil
	}

	return p.Password("Mailbox password: ")
}

// TokenStore is a session together with somewhere to keep it.
//
// Resume takes this rather than a callback deliberately. Proton rotates the
// refresh token on every use and discards the old one, so a callback that
// does nothing leaves the stored session holding a dead token — and it
// compiles, runs, and fails much later as an account that seems broken.
// session.File satisfies this and cannot forget.
type TokenStore interface {
	// Session returns the session to resume.
	Session() *session.Session

	// Update records rotated credentials and stores them.
	Update(uid, refreshToken string) error
}

// Resume restores a stored session and unlocks the user's keys.
//
// The store is updated with the rotated token immediately, and again on every
// later refresh.
func Resume(ctx context.Context, store TokenStore) (*Conn, error) {
	s := store.Session()

	version := VersionFor(s.AppVersion)
	m := newManager(version)

	c, auth, err := m.NewClientWithRefresh(ctx, s.UID, s.RefreshToken)
	if err != nil {
		m.Close()
		return nil, fmt.Errorf("resuming session (re-run `carbonate auth`): %w", err)
	}

	// Refreshing already rotated the token, so store it before anything else
	// can fail and strand us with a token Proton has discarded.
	if err := store.Update(auth.UID, auth.RefreshToken); err != nil {
		c.Close()
		m.Close()
		return nil, fmt.Errorf("persisting refreshed token: %w", err)
	}

	conn := &Conn{Manager: m, Client: c, version: version}
	conn.setCredentials(auth.UID, auth.AccessToken)

	// Any authenticated call will do: go-proton-api renews the token when it
	// meets a 401 of its own, and the auth handler below records the result.
	conn.refresh = func(ctx context.Context) error {
		_, err := c.GetUser(ctx)

		return err
	}

	c.AddAuthHandler(func(a api.Auth) {
		conn.setCredentials(a.UID, a.AccessToken)

		if err := store.Update(a.UID, a.RefreshToken); err != nil {
			fmt.Fprintf(os.Stderr, "carbonate: failed to store the refreshed token: %v\n", err)
		}
	})

	user, err := c.GetUser(ctx)
	if err != nil {
		c.Close()
		m.Close()
		return nil, fmt.Errorf("fetching user: %w", err)
	}

	userKR, salted, err := unlockStored(ctx, c, user, s, store)
	if err != nil {
		c.Close()
		m.Close()

		return nil, err
	}

	conn.UserKR = userKR
	conn.saltedKeyPass = salted

	return conn, nil
}

// unlockStored opens the user's keyring using the salted passphrase kept with
// the session, falling back to asking Proton for the salts.
//
// Fetching the salts needs a scope that a refreshed session eventually loses:
// ordinary requests keep working while /core/v4/keys/salts answers 403, which
// stopped the bridge with an error about permissions that had nothing to do
// with what it was trying to read. Keeping the salted passphrase avoids the
// endpoint altogether.
//
// The fallback matters for sessions stored before this existed, and for the
// day a key is added or rotated and the old passphrase stops working.
func unlockStored(ctx context.Context, c *api.Client, user api.User, s *session.Session, store TokenStore) (*crypto.KeyRing, []byte, error) {
	if len(s.SaltedKeyPassword) > 0 {
		if kr, err := user.Keys.Unlock(s.SaltedKeyPassword, nil); err == nil && kr != nil && kr.CountDecryptionEntities() > 0 {
			return kr, s.SaltedKeyPassword, nil
		}
	}

	// A session from the browser carries only the salted key password: the
	// mailbox password never reached carbonate. If that no longer opens the
	// keys, there is nothing to derive a new one from.
	if len(s.MailboxPassword) == 0 {
		return nil, nil, ErrConnectAgain
	}

	kr, salted, err := unlock(ctx, c, user, s.MailboxPassword)
	if err != nil {
		return nil, nil, err
	}

	// Keep what was just derived, so the salts are not needed again.
	s.SaltedKeyPassword = salted

	if saver, ok := store.(interface{ Save() error }); ok {
		if err := saver.Save(); err != nil {
			fmt.Fprintf(os.Stderr, "carbonate: could not store the salted key password: %v\n", err)
		}
	}

	return kr, salted, nil
}

// unlock derives the salted key passphrase and opens the user's keyring.
//
// A wrong mailbox password surfaces here rather than at the API: keys are
// unlocked locally. Current go-proton-api reports it as "not able to unlock
// any key"; older versions returned an empty keyring with a nil error, so
// both are treated as the same thing.
func unlock(ctx context.Context, c *api.Client, user api.User, mailboxPassword []byte) (*crypto.KeyRing, []byte, error) {
	salts, err := c.GetSalts(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("fetching key salts: %w", explainScope(err))
	}

	saltedPassword, err := salts.SaltForKey(mailboxPassword, user.Keys.Primary().ID)
	if err != nil {
		return nil, nil, fmt.Errorf("salting mailbox password: %w", err)
	}

	userKR, err := user.Keys.Unlock(saltedPassword, nil)
	if err != nil {
		// Unlock's only realistic failure is that no key opened.
		return nil, nil, fmt.Errorf("%w: %v", ErrWrongMailboxPassword, err)
	}

	if userKR == nil || userKR.CountDecryptionEntities() == 0 {
		return nil, nil, ErrWrongMailboxPassword
	}

	return userKR, saltedPassword, nil
}
