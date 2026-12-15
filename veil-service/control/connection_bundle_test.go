package control

import (
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPortableConnectionBundle(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer origin.Close()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: origin.Certificate().Raw})
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, append(cert, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: []byte("must not export")})...), 0600); err != nil {
		t.Fatal(err)
	}
	m, _ := manager(t)
	relay := namedProfile(t, "relay")
	relay.Kind, relay.Inlets = "relay", nil
	relay.Config.TLS.CAFile = ca
	storeProfile(t, m, relay, "", false)
	p := namedProfile(t, "route")
	p.RelayID = relay.ID
	storeProfile(t, m, p, "", false)
	bundle := m.Handle(Request{Version: Version, Action: "connection_export", ID: p.ID})
	if bundle.Error != nil {
		t.Fatal(bundle.Error)
	}
	if bundle.Relay == nil || bundle.Relay.Config.TLS.CAFile != "" || bundle.Relay.Config.TLS.CAPEM != string(cert) {
		t.Fatal("export did not embed only the trust certificate")
	}
	if err := os.Remove(ca); err != nil {
		t.Fatal(err)
	}
	dest, dir := manager(t)
	empty := ""
	imported := dest.Handle(Request{Version: Version, Action: "connection_save", Profile: bundle.Profile, Relay: bundle.Relay, ExpectedRevision: &empty})
	if imported.Error != nil {
		t.Fatal(imported.Error)
	}
	if len(imported.Connections) != 2 {
		t.Fatal("dependency was not imported")
	}
	dest.Close()
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	if len(reopened.catalog.profiles) != 2 {
		t.Fatal("bundle did not persist")
	}
	if r := reopened.Handle(Request{Version: Version, Action: "connection_test", ID: relay.ID}); r.Error == nil || !strings.Contains(r.Error.Message, "complete connection") {
		t.Fatal("relay accepted an exit test")
	}
}

func TestConnectionBundleFailureIsAtomic(t *testing.T) {
	m, _ := manager(t)
	r := namedProfile(t, "relay")
	r.Kind, r.Inlets = "relay", nil
	p := namedProfile(t, "route")
	p.RelayID = r.ID
	p.Inlets[0].Protocol = "invalid"
	empty := ""
	q := Request{Version: Version, Action: "connection_save", Profile: &p, Relay: &r, ExpectedRevision: &empty}
	if m.Handle(q).Error == nil || len(m.catalog.profiles) != 0 {
		t.Fatal("invalid bundle left a relay behind")
	}
	p.Inlets[0].Protocol = "mixed"
	saved := m.Handle(q)
	if saved.Error != nil {
		t.Fatal(saved.Error)
	}
	r.Name = "overwrite"
	q.ExpectedRevision = &saved.Revision
	if m.Handle(q).Error == nil || m.catalog.profiles[r.ID].Name == r.Name {
		t.Fatal("bundle overwrote an existing relay")
	}
}

func TestBackupBundleLifecycle(t *testing.T) {
	m, dir := manager(t)
	p := namedProfile(t, "route")
	a, b := namedProfile(t, "primary"), namedProfile(t, "spare")
	a.Kind, a.Inlets = "relay", nil
	b.Kind, b.Inlets = "relay", nil
	b.Config.Server = "127.0.0.1:8444"
	p.RelayID, p.BackupRelayID, p.Enabled = a.ID, b.ID, true
	empty := ""
	save := Request{Version: Version, Action: "connection_save", Profile: &p, Relay: &a, BackupRelay: &b, Apply: true, ExpectedRevision: &empty}
	b.Name = ""
	if r := m.Handle(save); r.Error == nil || len(m.catalog.profiles) != 0 {
		t.Fatal("invalid backup partially imported")
	}
	b.Name = "spare"
	if r := m.Handle(save); r.Error != nil || len(r.Connections) != 3 {
		t.Fatalf("import failed: %+v", r.Error)
	}
	bundle := m.Handle(Request{Version: Version, Action: "connection_export", ID: p.ID})
	if bundle.Error != nil || bundle.Relay == nil || bundle.BackupRelay == nil || bundle.BackupRelay.ID != b.ID || bundle.Relay.ID != a.ID {
		t.Fatal("lost relay in exported bundle")
	}
	old := m.catalog.entries[p.ID].run
	rev := revision(*bundle.BackupRelay)
	if r := m.Handle(Request{Version: Version, Action: "connection_delete", ID: b.ID, ExpectedRevision: &rev}); r.Error == nil || r.Error.Code != "in_use" {
		t.Fatal("deleted referenced backup")
	}
	b.Config.Server = "127.0.0.1:8445"
	draft := storeProfile(t, m, b, rev, false)
	for _, row := range draft.Connections {
		if row.ID == p.ID && (!row.Pending || row.BackupRelayServer != "127.0.0.1:8444" || row.BackupRelay == nil || row.Failover == nil) {
			t.Fatalf("status did not reflect running path: %+v", row)
		}
	}
	if m.catalog.entries[p.ID].run != old {
		t.Fatal("saving backup interrupted live path")
	}
	updated := storeProfile(t, m, b, draft.Revision, true)
	if m.catalog.entries[p.ID].run == old {
		t.Fatal("applying backup did not reload dependent connection")
	}
	for _, row := range updated.Connections {
		if row.ID == p.ID && (row.Pending || row.BackupRelayID != b.ID || row.BackupRelayServer != b.Config.Server) {
			t.Fatal("backup path stale")
		}
	}
	profileRevision := revision(*bundle.Profile)
	save.ExpectedRevision = &profileRevision
	save.BackupRelay = bundle.BackupRelay
	if r := m.Handle(save); r.Error == nil {
		t.Fatal("embedded backup silently overwrote existing profile")
	}
	m.Close()
	reopened, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	reopened.catalog.Autostart()
	if reopened.catalog.profiles[p.ID].BackupRelayID != b.ID || reopened.catalog.entries[p.ID].run == nil {
		t.Fatal("failed to restore redundant path")
	}
}

func TestRejectBadBackupReference(t *testing.T) {
	m, _ := manager(t)
	a := namedProfile(t, "relay")
	a.Kind, a.Inlets = "relay", nil
	storeProfile(t, m, a, "", false)
	for _, ids := range [][2]string{{"", a.ID}, {a.ID, a.ID}, {a.ID, "missing"}} {
		p := namedProfile(t, "node")
		p.RelayID, p.BackupRelayID = ids[0], ids[1]
		empty := ""
		if r := m.Handle(Request{Version: Version, Action: "connection_save", Profile: &p, ExpectedRevision: &empty}); r.Error == nil {
			t.Fatalf("accepted invalid relays: %v", ids)
		}
	}
}
