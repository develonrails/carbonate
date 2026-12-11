package cloudprovider

import (
	"bufio"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

// privateBus starts a dbus-daemon of the test's own, so nothing reaches the
// desktop's session bus.
func privateBus(t *testing.T) string {
	t.Helper()

	daemon, err := exec.LookPath("dbus-daemon")
	if err != nil {
		t.Skip("no dbus-daemon to test against")
	}

	cmd := exec.Command(daemon, "--session", "--nofork", "--print-address")
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})

	addr, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}

	return strings.TrimSpace(addr)
}

func connect(t *testing.T, addr string) *dbus.Conn {
	t.Helper()

	conn, err := dbus.Connect(addr)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { conn.Close() })

	return conn
}

const (
	testBus  = "io.github.develonrails.Carbonate.Test.CloudProviders"
	testRoot = dbus.ObjectPath("/io/github/develonrails/Carbonate/CloudProviders")
)

func TestFilesFindsTheProviderAndItsAccount(t *testing.T) {
	addr := privateBus(t)
	server, client := connect(t, addr), connect(t, addr)

	e, err := Export(server, testBus, testRoot, "Carbonate", nil)
	if err != nil {
		t.Fatal(err)
	}

	e.Set(Account{Name: "Proton Drive", Icon: "folder-remote", Path: "/run/user/1000/gvfs/dav:x", Status: Idle, Details: "Up to date"})

	var objects map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := client.Object(testBus, testRoot).Call(objectManagerIface+".GetManagedObjects", 0).Store(&objects); err != nil {
		t.Fatal(err)
	}

	if got := objects[testRoot+"/Provider"][providerIface]["Name"].Value(); got != "Carbonate" {
		t.Errorf("provider name = %v", got)
	}

	account := objects[testRoot+"/Account"][accountIface]
	if account["Name"].Value() != "Proton Drive" || account["Status"].Value() != int32(Idle) || account["Path"].Value() != "/run/user/1000/gvfs/dav:x" {
		t.Errorf("account = %v", account)
	}

	// Files keeps a proxy, which reads properties the ordinary way too.
	v, err := client.Object(testBus, testRoot+"/Account").GetProperty(accountIface + ".StatusDetails")
	if err != nil || v.Value() != "Up to date" {
		t.Errorf("StatusDetails = %v, %v", v, err)
	}
}

func TestAStatusChangeIsAnnouncedAndNothingElse(t *testing.T) {
	addr := privateBus(t)
	server, client := connect(t, addr), connect(t, addr)

	e, err := Export(server, testBus, testRoot, "Carbonate", nil)
	if err != nil {
		t.Fatal(err)
	}

	a := Account{Name: "Proton Drive", Icon: "folder-remote", Path: "/p", Status: Idle, Details: "Up to date"}
	e.Set(a)

	if err := client.AddMatchSignal(dbus.WithMatchInterface("org.freedesktop.DBus.Properties"), dbus.WithMatchMember("PropertiesChanged")); err != nil {
		t.Fatal(err)
	}

	signals := make(chan *dbus.Signal, 10)
	client.Signal(signals)

	a.Status, a.Details = Syncing, "Uploading 2 files…"
	e.Set(a)
	e.Set(a) // the same again: nothing new to say

	changed := map[string]any{}
	deadline := time.After(2 * time.Second)
	received := 0

	for len(changed) < 2 {
		select {
		case s := <-signals:
			received++
			for k, v := range s.Body[1].(map[string]dbus.Variant) {
				if _, seen := changed[k]; seen {
					t.Errorf("%s announced twice", k)
				}

				changed[k] = v.Value()
			}
		case <-deadline:
			t.Fatalf("announced %v", changed)
		}
	}

	if changed["Status"] != int32(Syncing) || changed["StatusDetails"] != "Uploading 2 files…" {
		t.Errorf("announced %v", changed)
	}

	if received != 1 {
		t.Errorf("the change took %d signals; one says it all", received)
	}

	select {
	case s := <-signals:
		t.Errorf("more was announced: %v", s.Body)
	case <-time.After(200 * time.Millisecond):
	}
}

func TestTheMenuNamesActionsThatRun(t *testing.T) {
	addr := privateBus(t)
	server, client := connect(t, addr), connect(t, addr)

	ran := make(chan string, 1)
	e, err := Export(server, testBus, testRoot, "Carbonate", []Action{
		{Name: "open-web", Label: "Open Proton Drive on the web", Run: func() { ran <- "open-web" }},
		{Name: "stop", Label: "Stop serving Drive"},
	})
	if err != nil {
		t.Fatal(err)
	}

	account := client.Object(testBus, testRoot+"/Account")

	// Hidden, the account's actions are off: anyone on the bus could call
	// them, and there is no menu to call them from.
	if err := account.Call(actionsIface+".Activate", 0, "open-web", []dbus.Variant{}, map[string]dbus.Variant{}).Err; err == nil {
		t.Error("an action ran while the account was hidden")
	}

	e.Set(Account{Name: "Proton Drive", Icon: "folder-remote", Path: "/p", Status: Idle})

	var groups []menuGroup
	if err := account.Call(menusIface+".Start", 0, []uint32{0}).Store(&groups); err != nil {
		t.Fatal(err)
	}

	if len(groups) != 1 || len(groups[0].Items) != 2 {
		t.Fatalf("menu = %+v", groups)
	}

	if got := groups[0].Items[0]["action"].Value(); got != "cloudprovider.open-web" {
		t.Errorf("first item's action = %v; Files looks under cloudprovider.", got)
	}

	var all map[string]description
	if err := account.Call(actionsIface+".DescribeAll", 0).Store(&all); err != nil {
		t.Fatal(err)
	}

	if !all["open-web"].Enabled || !all["stop"].Enabled {
		t.Errorf("actions = %+v", all)
	}

	if err := account.Call(actionsIface+".Activate", 0, "open-web", []dbus.Variant{}, map[string]dbus.Variant{}).Err; err != nil {
		t.Fatal(err)
	}

	select {
	case got := <-ran:
		if got != "open-web" {
			t.Errorf("ran %s", got)
		}
	case <-time.After(2 * time.Second):
		t.Error("the action did not run")
	}

	if err := account.Call(actionsIface+".Activate", 0, "nope", []dbus.Variant{}, map[string]dbus.Variant{}).Err; err == nil {
		t.Error("an unknown action was accepted")
	}
}

func TestASecondProviderCannotTakeTheName(t *testing.T) {
	addr := privateBus(t)

	if _, err := Export(connect(t, addr), testBus, testRoot, "Carbonate", nil); err != nil {
		t.Fatal(err)
	}

	if _, err := Export(connect(t, addr), testBus, testRoot, "Carbonate", nil); err == nil {
		t.Error("a second exporter took the name")
	}
}

func TestMain(m *testing.M) {
	// Never the desktop's own bus.
	os.Unsetenv("DBUS_SESSION_BUS_ADDRESS")
	os.Exit(m.Run())
}
