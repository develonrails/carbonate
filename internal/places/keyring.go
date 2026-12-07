package places

import (
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/godbus/dbus/v5"
)

// GVfs, which opens WebDAV locations for GNOME Files, looks up passwords in
// the Secret Service under the old GNOME Keyring network-password schema,
// with the attributes below (gvfskeyring.c and gvfsbackenddav.c, gvfs 1.62):
// the protocol of the URL it speaks, the realm of the server's Basic
// challenge as the object, and "basic" as the kind. Stored the same way, the
// bridge password is found and nothing is asked.
const (
	networkSchema = "org.gnome.keyring.NetworkPassword"

	// realm is what carbonate's server names in its Basic challenge.
	realm = "carbonate"
)

func gvfsAttributes(user, addr string) (map[string]string, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("the bridge address %q has no port: %w", addr, err)
	}

	if _, err := strconv.Atoi(port); err != nil {
		return nil, fmt.Errorf("the bridge address %q has no port number", addr)
	}

	return map[string]string{
		"xdg:schema": networkSchema,
		"user":       user,
		"server":     host,
		"protocol":   "http",
		"object":     realm,
		"authtype":   "basic",
		"port":       port,
	}, nil
}

const (
	secrets       = "org.freedesktop.secrets"
	secretsPath   = dbus.ObjectPath("/org/freedesktop/secrets")
	defaultAlias  = dbus.ObjectPath("/org/freedesktop/secrets/aliases/default")
	noPrompt      = dbus.ObjectPath("/")
	promptTimeout = 2 * time.Minute
)

// secret is the Secret Service's Secret struct, (oayays).
type secret struct {
	Session     dbus.ObjectPath
	Parameters  []byte
	Value       []byte
	ContentType string
}

// StorePassword keeps the bridge password where GNOME Files looks for it.
// An entry for the same address and user is replaced.
func StorePassword(user, addr, password string) error {
	attributes, err := gvfsAttributes(user, addr)
	if err != nil {
		return err
	}

	conn, err := dbus.SessionBus()
	if err != nil {
		return fmt.Errorf("reaching the keyring: %w", err)
	}

	service := conn.Object(secrets, secretsPath)

	var output dbus.Variant
	var session dbus.ObjectPath
	if err := service.Call("org.freedesktop.Secret.Service.OpenSession", 0, "plain", dbus.MakeVariant("")).Store(&output, &session); err != nil {
		return fmt.Errorf("opening a keyring session: %w", err)
	}
	defer conn.Object(secrets, session).Call("org.freedesktop.Secret.Session.Close", 0)

	if err := unlock(conn, service, defaultAlias); err != nil {
		return err
	}

	properties := map[string]dbus.Variant{
		"org.freedesktop.Secret.Item.Label":      dbus.MakeVariant(fmt.Sprintf("%s (Carbonate, %s)", Label, addr)),
		"org.freedesktop.Secret.Item.Attributes": dbus.MakeVariant(attributes),
	}

	var item, prompt dbus.ObjectPath
	call := conn.Object(secrets, defaultAlias).Call("org.freedesktop.Secret.Collection.CreateItem", 0,
		properties, secret{Session: session, Parameters: []byte{}, Value: []byte(password), ContentType: "text/plain"}, true)
	if err := call.Store(&item, &prompt); err != nil {
		return fmt.Errorf("storing the password for Files: %w", err)
	}

	if prompt != noPrompt {
		return runPrompt(conn, prompt)
	}

	return nil
}

// ForgetPassword removes what StorePassword stored.
func ForgetPassword(user, addr string) error {
	attributes, err := gvfsAttributes(user, addr)
	if err != nil {
		return err
	}

	conn, err := dbus.SessionBus()
	if err != nil {
		return fmt.Errorf("reaching the keyring: %w", err)
	}

	var unlocked, locked []dbus.ObjectPath
	if err := conn.Object(secrets, secretsPath).Call("org.freedesktop.Secret.Service.SearchItems", 0, attributes).Store(&unlocked, &locked); err != nil {
		return fmt.Errorf("searching the keyring: %w", err)
	}

	var errs []error

	for _, item := range append(unlocked, locked...) {
		var prompt dbus.ObjectPath
		if err := conn.Object(secrets, item).Call("org.freedesktop.Secret.Item.Delete", 0).Store(&prompt); err != nil {
			errs = append(errs, err)

			continue
		}

		// A locked keyring answers with a prompt, and deletes nothing until
		// it has been answered.
		if prompt != noPrompt {
			errs = append(errs, runPrompt(conn, prompt))
		}
	}

	return errors.Join(errs...)
}

func unlock(conn *dbus.Conn, service dbus.BusObject, collection dbus.ObjectPath) error {
	var unlocked []dbus.ObjectPath
	var prompt dbus.ObjectPath

	if err := service.Call("org.freedesktop.Secret.Service.Unlock", 0, []dbus.ObjectPath{collection}).Store(&unlocked, &prompt); err != nil {
		return fmt.Errorf("unlocking the keyring: %w", err)
	}

	if prompt == noPrompt {
		return nil
	}

	return runPrompt(conn, prompt)
}

// runPrompt shows the keyring's own prompt, such as for its password, and
// waits for the person to answer it.
func runPrompt(conn *dbus.Conn, prompt dbus.ObjectPath) error {
	if err := conn.AddMatchSignal(dbus.WithMatchObjectPath(prompt), dbus.WithMatchInterface("org.freedesktop.Secret.Prompt")); err != nil {
		return err
	}
	defer conn.RemoveMatchSignal(dbus.WithMatchObjectPath(prompt), dbus.WithMatchInterface("org.freedesktop.Secret.Prompt"))

	signals := make(chan *dbus.Signal, 4)
	conn.Signal(signals)
	defer conn.RemoveSignal(signals)

	if err := conn.Object(secrets, prompt).Call("org.freedesktop.Secret.Prompt.Prompt", 0, "").Err; err != nil {
		return fmt.Errorf("asking the keyring: %w", err)
	}

	timeout := time.After(promptTimeout)

	for {
		select {
		case s := <-signals:
			if s.Path != prompt || s.Name != "org.freedesktop.Secret.Prompt.Completed" {
				continue
			}

			if dismissed, _ := s.Body[0].(bool); dismissed {
				return errors.New("the keyring was not unlocked")
			}

			return nil
		case <-timeout:
			return errors.New("the keyring did not answer")
		}
	}
}
