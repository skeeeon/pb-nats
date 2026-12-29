package pbnats

import (
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/nats-io/nkeys"

	pbtypes "github.com/skeeeon/pb-nats/internal/types"
)

// runHandover runs the command as someone would who answers its question with answer.
func runHandover(app *pocketbase.PocketBase, opts Options, answer string) (string, error) {
	o := DefaultCommandOptions()
	o.Synadia, o.EncryptionKey = opts.Synadia, opts.EncryptionKey
	cmd := createHandoverCommand(app, o)
	var out strings.Builder
	cmd.SetArgs(nil)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetIn(strings.NewReader(answer + "\n"))
	err := cmd.Execute()
	return out.String(), err
}

func (f *fakeCloud) hasUser(cloudAccount, pub string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.accounts[cloudAccount].users[pub] != ""
}

func wantOutput(t *testing.T, out string, lines ...string) {
	t.Helper()
	for _, l := range lines {
		if !strings.Contains(out, l) {
			t.Errorf("the output does not say %q:\n%s", l, out)
		}
	}
}

func TestHandover(t *testing.T) {
	t.Parallel()
	r := startRotation(t) // alice, and mallory who is suspended
	role := reload(t, r.app, pbtypes.DefaultUserCollectionName, r.alice).GetString("role_id")
	pub := func(id string) string {
		return reload(t, r.app, pbtypes.DefaultUserCollectionName, id).GetString("public_key")
	}

	kp := must[nkeys.KeyPair](t)(nkeys.CreateUser())
	users := must[*core.Collection](t)(r.app.FindCollectionByNameOrId(pbtypes.DefaultUserCollectionName))
	device := core.NewRecord(users)
	device.Load(map[string]any{
		"nats_username": "door", "account_id": r.account, "role_id": role, "active": true,
		"email": "door@example.com", "password": "password-123", "device_key": true, "public_key": must[string](t)(kp.PublicKey()),
	})
	if err := r.app.Save(device); err != nil {
		t.Fatal(err)
	}
	other, _ := createAccount(t, r.app, "Suspended Inc")
	createUser(t, r.app, "bob", other, role)
	setField(t, r.app, pbtypes.DefaultAccountCollectionName, other, "active", false)
	waitForEmptyQueue(t, r.app)

	app := r.app.(*pocketbase.PocketBase)
	if _, err := runHandover(app, hostedOptions(r.f), ""); err == nil || r.f.count(callImportUser) != 0 {
		t.Fatalf("without a yes: error %v, %d users sent", err, r.f.count(callImportUser))
	}

	before := reload(t, r.app, pbtypes.DefaultUserCollectionName, r.alice)
	out, err := runHandover(app, hostedOptions(r.f), "y")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantOutput(t, out, "alice: handed over", "mallory: left out, it is not active", "door: left out, its device",
		"the account is suspended", "1 handed over, 0 already there, 3 left out, 0 failed")
	if !r.f.hasUser(r.cloudID, pub(r.alice)) || r.f.hasUser(r.cloudID, pub(r.suspended)) {
		t.Error("Synadia must have alice and not mallory")
	}
	if seed := reload(t, r.app, pbtypes.DefaultUserCollectionName, r.alice).GetString("seed"); strings.Contains(out, seed) || strings.Contains(out, "SU") {
		t.Error("the output holds a secret key")
	}
	after := reload(t, r.app, pbtypes.DefaultUserCollectionName, r.alice)
	for _, field := range []string{"jwt", "creds_file", "public_key", "seed", "active"} {
		if before.GetString(field) != after.GetString(field) {
			t.Errorf("the handover changed %s here", field)
		}
	}
	r.f.canConnect(t, r.oldAlice, true, "alice's credentials to keep working")

	// Again, after two changes: alice has another role, and Suspended Inc is back.
	setField(t, r.app, pbtypes.DefaultUserCollectionName, r.alice, "publish_deny_permissions", []string{"secret.>"})
	setField(t, r.app, pbtypes.DefaultAccountCollectionName, other, "active", true)
	out, err = runHandover(app, hostedOptions(r.f), "yes")
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantOutput(t, out, "alice: already there, but it differs", "bob: handed over", "1 handed over, 1 already there, 2 left out, 0 failed")
}

func TestHandoverRefusalAndOutage(t *testing.T) {
	t.Parallel()
	r := startRotation(t)
	app := r.app.(*pocketbase.PocketBase)

	r.f.set(callImportUser, 400)
	out, err := runHandover(app, hostedOptions(r.f), "y")
	if err == nil {
		t.Error("a refused user must make the command fail")
	}
	wantOutput(t, out, "alice: FAILED", "1 failed")

	r.f.set(callImportUser, 503)
	if out, err = runHandover(app, hostedOptions(r.f), "y"); err == nil || !strings.Contains(err.Error(), "run the command again") {
		t.Errorf("during an outage: %v\n%s", err, out)
	}

	r.f.set(callImportUser, 0)
	if out, err = runHandover(app, hostedOptions(r.f), "y"); err != nil {
		t.Errorf("afterwards: %v\n%s", err, out)
	}
	wantOutput(t, out, "1 handed over, 0 already there")
}

// Nothing sends a waiting revocation once the application is gone, so the handover does.
func TestHandoverSendsWaitingRevocations(t *testing.T) {
	t.Parallel()
	f := newFakeCloud(t)
	opts := hostedOptions(f)
	opts.PublishQueueInterval = time.Hour // the queue never runs
	app, _, err := startApp(t, t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}
	account, _ := createAccount(t, app, "Acme")
	mallory := createUser(t, app, "mallory", account, openRole(t, app))
	old := creds(t, app, mallory)
	f.canConnect(t, old, true, "mallory to connect")
	setField(t, app, pbtypes.DefaultUserCollectionName, mallory, "active", false)
	if f.count(callRevoke) != 0 {
		t.Fatal("the queue ran, so this test proves nothing")
	}
	if out, err := runHandover(app, opts, "y"); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	f.canConnect(t, old, false, "mallory to be cut off")
}

func TestHandoverIsOnlyForHosted(t *testing.T) {
	out, err := runHandover(pocketbase.NewWithConfig(pocketbase.Config{DefaultDataDir: t.TempDir()}), DefaultOptions(), "y")
	if err == nil || !strings.Contains(err.Error(), "only for an install on Synadia Cloud") {
		t.Errorf("got %v\n%s", err, out)
	}
}

func TestHandoverIsRegistered(t *testing.T) {
	app := pocketbase.NewWithConfig(pocketbase.Config{DefaultDataDir: t.TempDir()})
	RegisterCommands(app)
	cmd, _, err := app.RootCmd.Find([]string{"nats", "handover"})
	if err != nil || cmd.Name() != "handover" {
		t.Errorf("nats handover: %v, %v", cmd, err)
	}
}
