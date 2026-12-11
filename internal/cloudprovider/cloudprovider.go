// Package cloudprovider puts an account in the cloud section of GNOME Files'
// sidebar, through the D-Bus interface libcloudproviders reads: a status icon
// while something is in progress or wrong, a tooltip saying what, and a menu
// on right-click.
//
// Files finds a provider through the app's .desktop file, which names the bus
// name and object path ([org.freedesktop.CloudProviders] BusName, ObjectPath).
// At that path it expects an org.freedesktop.DBus.ObjectManager listing the
// provider and its accounts; each account's menu and actions are GTK's own
// org.gtk.Menus and org.gtk.Actions, at the account's path, on the same
// connection. Files inserts the actions under the prefix "cloudprovider".
//
// This package has no GTK in it: it speaks those interfaces with godbus, so
// that it can be tested against a private bus.
package cloudprovider

import (
	"errors"
	"fmt"
	"sync"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/introspect"
	"github.com/godbus/dbus/v5/prop"
)

const (
	providerIface      = "org.freedesktop.CloudProviders.Provider"
	accountIface       = "org.freedesktop.CloudProviders.Account"
	objectManagerIface = "org.freedesktop.DBus.ObjectManager"
	menusIface         = "org.gtk.Menus"
	actionsIface       = "org.gtk.Actions"

	// actionPrefix is what Files inserts the account's actions under.
	actionPrefix = "cloudprovider."
)

// Status is an account's state as Files shows it.
type Status int32

const (
	// Invalid hides the row.
	Invalid Status = 0
	// Idle shows the row with no icon at its end.
	Idle Status = 1
	// Syncing shows emblem-synchronizing-symbolic.
	Syncing Status = 2
	// Error shows dialog-warning-symbolic.
	Error Status = 3
)

// Account is what Files shows for one account. Path must be a local path —
// Files opens "file://" + Path — and Icon a GIcon string, such as a themed
// icon name. Details is the row's tooltip.
type Account struct {
	Name    string
	Icon    string
	Path    string
	Status  Status
	Details string
}

// Action is an entry in the account's menu.
type Action struct {
	Name  string
	Label string
	Run   func()
}

// Exporter is one provider with one account, exported on conn.
type Exporter struct {
	conn     *dbus.Conn
	busName  string
	root     dbus.ObjectPath
	provider dbus.ObjectPath
	account  dbus.ObjectPath

	providerProps *prop.Properties
	accountProps  *prop.Properties

	mu      sync.Mutex
	current Account
	actions []Action
}

// Export claims busName on conn and exports a provider called name at root,
// with one account and the given menu. The account starts Invalid — hidden —
// until Set says otherwise.
func Export(conn *dbus.Conn, busName string, root dbus.ObjectPath, name string, actions []Action) (*Exporter, error) {
	if !root.IsValid() {
		return nil, fmt.Errorf("not an object path: %q", root)
	}

	e := &Exporter{
		conn:     conn,
		busName:  busName,
		root:     root,
		provider: root + "/Provider",
		account:  root + "/Account",
		actions:  actions,
	}

	if err := conn.Export(objectManager{e}, root, objectManagerIface); err != nil {
		return nil, err
	}

	var err error

	e.providerProps, err = prop.Export(conn, e.provider, prop.Map{
		providerIface: {"Name": {Value: name, Emit: prop.EmitTrue}},
	})
	if err != nil {
		return nil, err
	}

	e.accountProps, err = prop.Export(conn, e.account, prop.Map{accountIface: accountProps(Account{})})
	if err != nil {
		return nil, err
	}

	if err := conn.Export(menus{e}, e.account, menusIface); err != nil {
		return nil, err
	}

	if err := conn.Export(actionGroup{e}, e.account, actionsIface); err != nil {
		return nil, err
	}

	exportIntrospection(conn, e)

	reply, err := conn.RequestName(busName, dbus.NameFlagDoNotQueue)
	if err != nil {
		return nil, fmt.Errorf("claiming %s: %w", busName, err)
	}

	if reply != dbus.RequestNameReplyPrimaryOwner && reply != dbus.RequestNameReplyAlreadyOwner {
		return nil, fmt.Errorf("%s is already taken", busName)
	}

	return e, nil
}

// accountProps leaves announcing changes to Set, which says them all in one
// PropertiesChanged: one per property would have every Files window rebuild
// its sidebar row once for each.
func accountProps(a Account) map[string]*prop.Prop {
	return map[string]*prop.Prop{
		"Name":          {Value: a.Name, Emit: prop.EmitFalse},
		"Icon":          {Value: a.Icon, Emit: prop.EmitFalse},
		"Path":          {Value: a.Path, Emit: prop.EmitFalse},
		"Status":        {Value: int32(a.Status), Emit: prop.EmitFalse},
		"StatusDetails": {Value: a.Details, Emit: prop.EmitFalse},
	}
}

// Set changes what Files shows. Only what changed is announced, so calling it
// with the same account again costs nothing on the bus.
func (e *Exporter) Set(a Account) {
	e.mu.Lock()
	defer e.mu.Unlock()

	old := e.current
	e.current = a

	changed := map[string]dbus.Variant{}
	set := func(name string, differs bool, value any) {
		if differs {
			e.accountProps.SetMust(accountIface, name, value)
			changed[name] = dbus.MakeVariant(value)
		}
	}

	set("Name", old.Name != a.Name, a.Name)
	set("Icon", old.Icon != a.Icon, a.Icon)
	set("Path", old.Path != a.Path, a.Path)
	set("StatusDetails", old.Details != a.Details, a.Details)
	set("Status", old.Status != a.Status, int32(a.Status))

	if len(changed) > 0 {
		_ = e.conn.Emit(e.account, "org.freedesktop.DBus.Properties.PropertiesChanged", accountIface, changed, []string{})
	}
}

// Close gives up the bus name and takes everything off the bus.
func (e *Exporter) Close() error {
	_, err := e.conn.ReleaseName(e.busName)

	for _, p := range []dbus.ObjectPath{e.root, e.provider, e.account} {
		for _, iface := range []string{objectManagerIface, "org.freedesktop.DBus.Properties", menusIface, actionsIface, "org.freedesktop.DBus.Introspectable"} {
			_ = e.conn.Export(nil, p, iface)
		}
	}

	return err
}

// --- org.freedesktop.DBus.ObjectManager --------------------------------------

type objectManager struct{ e *Exporter }

func (o objectManager) GetManagedObjects() (map[dbus.ObjectPath]map[string]map[string]dbus.Variant, *dbus.Error) {
	o.e.mu.Lock()
	a := o.e.current
	o.e.mu.Unlock()

	name, _ := o.e.providerProps.Get(providerIface, "Name")

	return map[dbus.ObjectPath]map[string]map[string]dbus.Variant{
		o.e.provider: {providerIface: {"Name": dbus.MakeVariant(name.Value())}},
		o.e.account: {accountIface: {
			"Name":          dbus.MakeVariant(a.Name),
			"Icon":          dbus.MakeVariant(a.Icon),
			"Path":          dbus.MakeVariant(a.Path),
			"Status":        dbus.MakeVariant(int32(a.Status)),
			"StatusDetails": dbus.MakeVariant(a.Details),
		}},
	}, nil
}

// --- org.gtk.Menus -----------------------------------------------------------
//
// The menu is one group, 0, holding one menu, 0, that never changes: Start
// hands it over, End has nothing to let go of, and Changed is never sent.

type menus struct{ e *Exporter }

type menuGroup struct {
	Group uint32
	Menu  uint32
	Items []map[string]dbus.Variant
}

func (m menus) Start(groups []uint32) ([]menuGroup, *dbus.Error) {
	var out []menuGroup

	for _, g := range groups {
		if g != 0 {
			continue
		}

		items := make([]map[string]dbus.Variant, 0, len(m.e.actions))
		for _, a := range m.e.actions {
			items = append(items, map[string]dbus.Variant{
				"label":  dbus.MakeVariant(a.Label),
				"action": dbus.MakeVariant(actionPrefix + a.Name),
			})
		}

		out = append(out, menuGroup{Group: 0, Menu: 0, Items: items})
	}

	return out, nil
}

func (menus) End([]uint32) *dbus.Error { return nil }

// --- org.gtk.Actions ---------------------------------------------------------

type actionGroup struct{ e *Exporter }

// description is GTK's (bgav): enabled, parameter type, state — none here.
type description struct {
	Enabled bool
	Param   dbus.Signature
	State   []dbus.Variant
}

// enabled is whether the menu's actions may run: not while the account is
// hidden. Anyone on the session bus can call them; a hidden entry has no
// menu to be called from.
func (g actionGroup) enabled() bool {
	g.e.mu.Lock()
	defer g.e.mu.Unlock()

	return g.e.current.Status != Invalid
}

func (g actionGroup) find(name string) (Action, bool) {
	for _, a := range g.e.actions {
		if a.Name == name {
			return a, true
		}
	}

	return Action{}, false
}

func (g actionGroup) List() ([]string, *dbus.Error) {
	names := make([]string, 0, len(g.e.actions))
	for _, a := range g.e.actions {
		names = append(names, a.Name)
	}

	return names, nil
}

func (g actionGroup) Describe(name string) (description, *dbus.Error) {
	if _, ok := g.find(name); !ok {
		return description{}, dbus.MakeFailedError(errors.New("no such action: " + name))
	}

	return description{Enabled: g.enabled(), State: []dbus.Variant{}}, nil
}

func (g actionGroup) DescribeAll() (map[string]description, *dbus.Error) {
	out := map[string]description{}
	for _, a := range g.e.actions {
		out[a.Name] = description{Enabled: g.enabled(), State: []dbus.Variant{}}
	}

	return out, nil
}

func (g actionGroup) Activate(name string, _ []dbus.Variant, _ map[string]dbus.Variant) *dbus.Error {
	a, ok := g.find(name)
	if !ok {
		return dbus.MakeFailedError(errors.New("no such action: " + name))
	}

	if !g.enabled() {
		return dbus.MakeFailedError(errors.New("the account is not shown: " + name))
	}

	if a.Run != nil {
		// Off the bus's goroutine: an action may take a while, and the
		// reply should not wait for it.
		go a.Run()
	}

	return nil
}

func (actionGroup) SetState(string, dbus.Variant, map[string]dbus.Variant) *dbus.Error {
	return dbus.MakeFailedError(errors.New("no action here has a state"))
}

// --- introspection, for whoever looks with busctl or d-spy -----------------

func exportIntrospection(conn *dbus.Conn, e *Exporter) {
	node := func(ifaces ...introspect.Interface) introspect.Node {
		return introspect.Node{Interfaces: append([]introspect.Interface{introspect.IntrospectData, prop.IntrospectData}, ifaces...)}
	}

	_ = conn.Export(introspect.NewIntrospectable(&introspect.Node{
		Interfaces: []introspect.Interface{introspect.IntrospectData, {Name: objectManagerIface, Methods: introspect.Methods(objectManager{})}},
		Children:   []introspect.Node{{Name: "Provider"}, {Name: "Account"}},
	}), e.root, "org.freedesktop.DBus.Introspectable")

	p := node(introspect.Interface{Name: providerIface, Properties: e.providerProps.Introspection(providerIface)})
	_ = conn.Export(introspect.NewIntrospectable(&p), e.provider, "org.freedesktop.DBus.Introspectable")

	a := node(
		introspect.Interface{Name: accountIface, Properties: e.accountProps.Introspection(accountIface)},
		introspect.Interface{Name: menusIface, Methods: introspect.Methods(menus{})},
		introspect.Interface{Name: actionsIface, Methods: introspect.Methods(actionGroup{})},
	)
	_ = conn.Export(introspect.NewIntrospectable(&a), e.account, "org.freedesktop.DBus.Introspectable")
}
