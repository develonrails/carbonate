package proton

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	api "github.com/ProtonMail/go-proton-api"

	"github.com/develonrails/carbonate/internal/session"
)

// Signing in through the browser.
//
// carbonate never asks for the Proton password. It asks Proton for a fork
// selector, sends the person to account.proton.me with a key of its own in
// the URL fragment, and waits. Once they have signed in there — with whatever
// two-factor, CAPTCHA or security key their account needs — Proton hands the
// waiting client a session of its own, and the browser leaves the key
// password for it, encrypted to the key in the fragment, which never reached
// a server.
//
// This is how Proton's own desktop apps and Drive CLI sign in. The flow is
// taken from Proton's account package (incubating/account/js/src/authWeb.ts
// in ProtonDriveApps/sdk), and the rights each kind of session gets were
// established by trying them; see docs/BROWSER-LOGIN-PLAN.md.

// Service is what a session is for. Proton gives no third-party session both
// calendar and Drive, so each is its own session under its own name.
type Service int

const (
	// CalendarContacts signs in as Proton Mail for GNU/Linux, the client that
	// is given calendar scope. Proton allows it on paid plans only.
	CalendarContacts Service = iota

	// Drive signs in as a third-party Drive client, the name Proton's
	// guidelines ask such clients to use. It works on free plans too.
	Drive
)

// DriveAppVersion is what a Drive session identifies as. Proton's guidelines
// for third-party Drive clients ask for exactly this shape.
var DriveAppVersion = "external-drive-carbonate@0.1.0-alpha"

// appVersion is what a new session for this service is created as, and then
// keeps — see VersionFor.
//
// CARBONATE_APP_VERSION is for the calendar session, the one whose version
// Proton has been known to stop accepting. A Drive session keeps the name
// Proton's guidelines give third-party Drive clients, whatever that variable
// says: an override meant for the calendar must not have Drive pose as
// another client. CARBONATE_DRIVE_APP_VERSION changes it, for a new version
// of carbonate's own, and only in that shape.
func (s Service) appVersion() string {
	if s == Drive {
		if v := os.Getenv("CARBONATE_DRIVE_APP_VERSION"); strings.HasPrefix(v, "external-drive-") {
			return v
		}

		return DriveAppVersion
	}

	if v := versionOverride(); v != "" {
		return v
	}

	return defaultAppVersion
}

// app is what account.proton.me is told the sign-in is for. It must be part
// of the client ID, or the page refuses the request.
func (s Service) app() string {
	if s == Drive {
		return "drive"
	}

	return "mail"
}

func (s Service) clientID() string {
	if s == Drive {
		return "external-drive"
	}

	return "linux-mail"
}

// ErrPaidPlanRequired is Proton refusing the calendar session to a free
// account. It says so only after the person has signed in, when the session
// is collected.
var ErrPaidPlanRequired = errors.New("Proton only allows calendar and contacts apps like this one on a paid Proton Mail plan")

// ErrConnectAgain means a session from the browser no longer opens the
// account's keys — a key was added or rotated since. Such a session carries
// no mailbox password to derive a new key password from.
var ErrConnectAgain = errors.New("this connection no longer opens your Proton keys; connect again")

// ForkTimeout is how long a sign-in is waited for, the same as Proton's own
// clients allow.
const ForkTimeout = 10 * time.Minute

// forkPollInterval is how often Proton is asked whether the sign-in is done.
// A variable so that tests need not wait.
var forkPollInterval = 5 * time.Second

// Codes the fork endpoints answer with.
const (
	// forkNotReady: nobody has signed in for this selector yet. Proton says
	// "Invalid selector", which is also what it says once it has been used.
	forkNotReady = 2001

	// paidPlanCode: the client is restricted to paid plans.
	paidPlanCode = 9200
)

// Fork is a sign-in in progress.
type Fork struct {
	// URL is what the person opens. It holds the key the session's secrets
	// come back encrypted to, in the fragment, so it is for them alone.
	URL string

	service  Service
	version  string
	selector string
	key      []byte
}

// accountURL is where people sign in. Tests point it elsewhere.
func accountURL() string {
	if u := os.Getenv("CARBONATE_ACCOUNT_URL"); u != "" {
		return u
	}

	return "https://account.proton.me"
}

// BeginFork asks Proton for a sign-in for service.
func BeginFork(ctx context.Context, service Service) (*Fork, error) {
	version := service.appVersion()

	var res struct {
		Selector string
		UserCode string
	}

	if _, _, err := forkRequest(ctx, version, "/auth/v4/sessions/forks", &res); err != nil {
		return nil, fmt.Errorf("asking Proton for a sign-in: %w", explainVersion(err))
	}

	if res.Selector == "" || res.UserCode == "" {
		return nil, errors.New("Proton's sign-in answer is missing its selector")
	}

	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return nil, err
	}

	payload := fmt.Sprintf("0:%s:%s:%s", res.UserCode, base64.StdEncoding.EncodeToString(key), service.clientID())

	return &Fork{
		URL:      accountURL() + "/desktop/login?app=" + service.app() + "&pv=3#payload=" + url.QueryEscape(payload),
		service:  service,
		version:  version,
		selector: res.Selector,
		key:      key,
	}, nil
}

// Wait blocks until the person has signed in, the context ends, or
// ForkTimeout passes, and returns the session ready to store.
func (f *Fork) Wait(ctx context.Context) (*session.Session, error) {
	ctx, cancel := context.WithTimeout(ctx, ForkTimeout)
	defer cancel()

	var res struct {
		UID          string
		AccessToken  string
		RefreshToken string
		Payload      string
	}

	for {
		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, errors.New("nobody signed in within ten minutes; connect again")
			}

			return nil, ctx.Err()
		case <-time.After(forkPollInterval):
		}

		_, code, err := forkRequest(ctx, f.version, "/auth/v4/sessions/forks/"+url.PathEscape(f.selector), &res)

		switch {
		case err == nil:
		case code == forkNotReady:
			continue
		case code == paidPlanCode:
			return nil, ErrPaidPlanRequired
		default:
			return nil, fmt.Errorf("collecting the sign-in: %w", err)
		}

		break
	}

	m := newManager(f.version)
	defer m.Close()

	uid, refresh := res.UID, res.RefreshToken

	c := m.NewClient(res.UID, res.AccessToken, res.RefreshToken)
	defer c.Close()

	keyPassword, err := openForkPayload(f.key, res.Payload)
	if err != nil {
		_ = c.AuthDelete(context.WithoutCancel(ctx))

		return nil, fmt.Errorf("reading what the browser sent: %w", err)
	}

	// A fresh token should not need refreshing, but if it does the refresh
	// token rotates, and the one stored has to be the new one.
	c.AddAuthHandler(func(a api.Auth) { uid, refresh = a.UID, a.RefreshToken })

	// From here the session exists at Proton. Should it turn out unusable,
	// it is signed out rather than left in the account's list of devices.
	abandon := func(err error) (*session.Session, error) {
		_ = c.AuthDelete(context.WithoutCancel(ctx))

		return nil, err
	}

	user, err := c.GetUser(ctx)
	if err != nil {
		return abandon(fmt.Errorf("fetching the account: %w", err))
	}

	// Confirm now, rather than at the first sync, that what the browser sent
	// opens the keys.
	kr, err := user.Keys.Unlock(keyPassword, nil)
	if err != nil || kr == nil || kr.CountDecryptionEntities() == 0 {
		return abandon(errors.New("the key password from the browser does not open this account's keys"))
	}

	return &session.Session{
		Username:          user.Email,
		UserID:            user.ID,
		UID:               uid,
		RefreshToken:      refresh,
		SaltedKeyPassword: keyPassword,
		AppVersion:        f.version,
	}, nil
}

// SignOut ends a stored session at Proton, so that disconnecting leaves no
// session behind in the account's list.
func SignOut(ctx context.Context, s *session.Session) error {
	m := newManager(VersionFor(s.AppVersion))
	defer m.Close()

	c, _, err := m.NewClientWithRefresh(ctx, s.UID, s.RefreshToken)
	if err != nil {
		return fmt.Errorf("resuming the session to sign it out: %w", err)
	}
	defer c.Close()

	return c.AuthDelete(ctx)
}

// forkRequest makes one unauthenticated GET and decodes the answer. It
// returns Proton's own code alongside any error, since the fork endpoints use
// 422 for both "not yet" and "never".
func forkRequest(ctx context.Context, version, path string, out any) (int, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hostURL()+path, nil)
	if err != nil {
		return 0, 0, err
	}

	req.Header.Set("x-pm-appversion", version)

	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer res.Body.Close()

	raw, err := io.ReadAll(res.Body)
	if err != nil {
		return res.StatusCode, 0, err
	}

	if res.StatusCode < 200 || res.StatusCode > 299 {
		var apiErr struct {
			Code  int
			Error string
		}

		_ = json.Unmarshal(raw, &apiErr)

		return res.StatusCode, apiErr.Code, fmt.Errorf("%s (Code=%d, Status=%d)", apiErr.Error, apiErr.Code, res.StatusCode)
	}

	return res.StatusCode, 0, json.Unmarshal(raw, out)
}

// openForkPayload decrypts what the browser left: AES-256-GCM, the nonce
// first and the tag last, with "fork" as associated data, around
// {"keyPassword": …} — the salted key password, ready to open the keys.
func openForkPayload(key []byte, encoded string) ([]byte, error) {
	blob, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decoding: %w", err)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	if len(blob) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errors.New("too short")
	}

	plain, err := gcm.Open(nil, blob[:gcm.NonceSize()], blob[gcm.NonceSize():], []byte("fork"))
	if err != nil {
		return nil, errors.New("it does not decrypt with this sign-in's key")
	}

	var body struct {
		KeyPassword string `json:"keyPassword"`
	}

	if err := json.Unmarshal(plain, &body); err != nil || body.KeyPassword == "" {
		return nil, errors.New("it holds no key password")
	}

	return []byte(body.KeyPassword), nil
}
