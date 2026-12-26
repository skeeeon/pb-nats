package pbnats

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats.go"

	"github.com/skeeeon/pb-nats/internal/synadia"
	pbtypes "github.com/skeeeon/pb-nats/internal/types"
)

func hostedOptions(f *fakeCloud) Options {
	opts := DefaultOptions()
	opts.LogToConsole = false
	opts.PublishQueueInterval = 50 * time.Millisecond
	opts.DebounceInterval = 10 * time.Millisecond
	opts.EncryptionKey = strings.Repeat("k", 32)
	opts.Synadia = SynadiaOptions{SystemID: "sys1", APIToken: "test-token", BaseURL: f.api.URL}
	return opts
}

// startApp boots pb-nats on dir. stop may be called early, to boot it again.
func startApp(t *testing.T, dir string, opts Options) (app *pocketbase.PocketBase, stop func(), err error) {
	t.Helper()
	app = pocketbase.NewWithConfig(pocketbase.Config{DefaultDataDir: dir, HideStartBanner: true})
	if err := Setup(app, opts); err != nil {
		return nil, nil, err
	}
	err = app.Bootstrap()
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		_ = app.OnTerminate().Trigger(&core.TerminateEvent{App: app}, func(e *core.TerminateEvent) error {
			return e.App.ResetBootstrapState()
		})
	}
	t.Cleanup(stop)
	return app, stop, err
}

func startHosted(t *testing.T) (*fakeCloud, *pocketbase.PocketBase) {
	t.Helper()
	f := newFakeCloud(t)
	app, _, err := startApp(t, t.TempDir(), hostedOptions(f))
	if err != nil {
		t.Fatal(err)
	}
	return f, app
}

// openRole is a role that can use the bus: an empty one is denied everything.
func openRole(t *testing.T, app core.App) string {
	t.Helper()
	id := createRole(t, app, "open")
	rec := reload(t, app, pbtypes.DefaultRoleCollectionName, id)
	for _, f := range []string{"max_subscriptions", "max_data", "max_payload"} {
		rec.Set(f, -1)
	}
	rec.Set("publish_permissions", []string{">"})
	rec.Set("subscribe_permissions", []string{">"})
	if err := app.Save(rec); err != nil {
		t.Fatal(err)
	}
	return id
}

func reload(t *testing.T, app core.App, collection, id string) *core.Record {
	t.Helper()
	rec, err := app.FindRecordById(collection, id)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func creds(t *testing.T, app core.App, userID string) string {
	t.Helper()
	c := reload(t, app, pbtypes.DefaultUserCollectionName, userID).GetString("creds_file")
	if c == "" {
		t.Fatal("the user has no credentials")
	}
	return c
}

func (f *fakeCloud) connect(credsFile string) (*nats.Conn, error) {
	return nats.Connect(f.ns.ClientURL(), nats.UserCredentialBytes([]byte(credsFile)), nats.NoReconnect(),
		nats.ErrorHandler(func(*nats.Conn, *nats.Subscription, error) {}))
}

// canConnect waits for the server to accept or refuse the credentials.
func (f *fakeCloud) canConnect(t *testing.T, credsFile string, want bool, what string) {
	t.Helper()
	waitFor(t, what, func() bool {
		nc, err := f.connect(credsFile)
		if err == nil {
			nc.Close()
			return want
		}
		return !want && errors.Is(err, nats.ErrAuthorization)
	})
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for: %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// The life of one hosted account, with a real nats-server deciding who connects.
func TestHostedAccountLifecycle(t *testing.T) {
	t.Parallel()
	f, app := startHosted(t)
	accountID, accountPub := createAccount(t, app, "Acme")
	role := openRole(t, app)
	alice := createUser(t, app, "alice", accountID, role)
	bob := createUser(t, app, "bob", accountID, role)
	aliceCreds, bobCreds := creds(t, app, alice), creds(t, app, bob)

	account := reload(t, app, pbtypes.DefaultAccountCollectionName, accountID)
	f.mu.Lock()
	cloud := f.accounts[account.GetString("synadia_account_id")]
	f.mu.Unlock()
	if cloud == nil || cloud.claims.Subject != accountPub || cloud.name != "Acme" {
		t.Fatalf("the record does not match the account at Synadia: %+v", cloud)
	}

	// The JWT for edge sites: the same account and signing key, our operator.
	claims := must[*jwt.AccountClaims](t)(jwt.DecodeAccountClaims(account.GetString("jwt")))
	if claims.Subject != accountPub {
		t.Errorf("local JWT names account %s, want %s", claims.Subject, accountPub)
	}
	if _, ok := claims.SigningKeys[cloud.key]; !ok {
		t.Error("the local JWT does not list the signing key Synadia made")
	}
	if strings.Contains(account.GetString("signing_keys_private"), `"seed":"SA`) {
		t.Error("the signing key seed is stored in plaintext although encryption is on")
	}

	f.canConnect(t, aliceCreds, true, "alice to connect")
	bobConn := must[*nats.Conn](t)(f.connect(bobCreds))
	defer bobConn.Close()

	// Revoking alice leaves bob alone, and gives alice new credentials.
	setField(t, app, pbtypes.DefaultUserCollectionName, alice, "revoke", true)
	f.canConnect(t, aliceCreds, false, "alice's old credentials to be refused")
	aliceNew := creds(t, app, alice)
	f.canConnect(t, aliceNew, true, "alice's new credentials to work")
	if bobConn.IsClosed() {
		t.Error("revoking alice disconnected bob")
	}

	// Suspending disconnects everyone. It must never delete the account.
	setField(t, app, pbtypes.DefaultAccountCollectionName, accountID, "active", false)
	waitFor(t, "bob to be disconnected", bobConn.IsClosed)
	f.canConnect(t, bobCreds, false, "bob to be refused while suspended")

	// A user revoked during the suspension stays out afterwards, and the change
	// itself does not lift the suspension.
	setField(t, app, pbtypes.DefaultUserCollectionName, alice, "revoke", true)
	waitForEmptyQueue(t, app)
	f.canConnect(t, bobCreds, false, "bob to stay out after a change in the suspended account")

	setField(t, app, pbtypes.DefaultAccountCollectionName, accountID, "active", true)
	f.canConnect(t, bobCreds, true, "bob's same credentials to work again")
	f.canConnect(t, aliceNew, false, "alice's credentials from before to stay revoked")
	if n := f.count(callDelete); n != 0 {
		t.Fatalf("a suspension deleted the account at Synadia (%d deletes)", n)
	}

	// Only what changed is sent: two revocations in all, however many saves.
	waitForEmptyQueue(t, app)
	setField(t, app, pbtypes.DefaultUserCollectionName, bob, "description", "unrelated")
	waitForEmptyQueue(t, app)
	if n := f.count(callRevoke); n != 2 {
		t.Errorf("sent %d revocations, want 2", n)
	}

	// Deleting the record deletes the account. Each user deleted just before queues
	// a change for it, which must neither cancel the delete nor fail on it.
	for _, id := range []string{alice, bob} {
		if err := app.Delete(reload(t, app, pbtypes.DefaultUserCollectionName, id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.Delete(reload(t, app, pbtypes.DefaultAccountCollectionName, accountID)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the account to be deleted at Synadia", func() bool { return len(f.names()) == 0 })
	waitForEmptyQueue(t, app)
}

// An account created inactive must not be usable, although Synadia creates its
// signing key enabled.
func TestHostedAccountCreatedInactive(t *testing.T) {
	t.Parallel()
	f, app := startHosted(t)
	rec := newRecord(t, app, pbtypes.DefaultAccountCollectionName)
	rec.Set("name", "dormant")
	if err := app.Save(rec); err != nil {
		t.Fatal(err)
	}
	user := createUser(t, app, "u", rec.Id, openRole(t, app))
	waitForEmptyQueue(t, app)
	f.canConnect(t, creds(t, app, user), false, "a user of an inactive account to be refused")
	setField(t, app, pbtypes.DefaultAccountCollectionName, rec.Id, "active", true)
	f.canConnect(t, creds(t, app, user), true, "the user to connect once it is active")
}

// Synadia refusing, or anything failing halfway, leaves nothing on either side.
func TestHostedCreateFails(t *testing.T) {
	t.Parallel()
	f, app := startHosted(t)
	save := func(a core.App, name string) (*core.Record, error) {
		rec := newRecord(t, a, pbtypes.DefaultAccountCollectionName)
		rec.Set("name", name)
		rec.Set("active", true)
		return rec, a.Save(rec)
	}
	clean := func(what string) {
		t.Helper()
		rows := must[[]*core.Record](t)(app.FindAllRecords(pbtypes.DefaultAccountCollectionName))
		if len(rows) != 1 { // the system account
			t.Errorf("%s: %d account rows, want only the system account", what, len(rows))
		}
		if left := f.names(); len(left) != 0 {
			t.Errorf("%s: left behind at Synadia: %v", what, left)
		}
	}

	f.set(callCreate, 402)
	rec, err := save(app, "refused")
	if err == nil || !strings.Contains(err.Error(), "the plan allows no more accounts") {
		t.Errorf("plan full: got %v, want Synadia's own message", err)
	}
	clean("plan full")
	f.set(callCreate, 0)

	f.set(callCreateKey, 500)
	if _, err := save(app, "no-key"); err == nil {
		t.Error("no signing key: the save succeeded")
	}
	clean("no signing key")
	f.set(callCreateKey, 0)

	if _, err := save(app, ""); err == nil {
		t.Error("invalid record: the save succeeded")
	}
	if n := f.count(callCreate); n != 1 {
		t.Errorf("an invalid record reached Synadia (%d creates, want 1)", n)
	}
	clean("invalid record")

	rollback := errors.New("rolled back")
	err = app.RunInTransaction(func(tx core.App) error {
		if _, err := save(tx, "rolled-back"); err != nil {
			t.Errorf("save in a transaction: %v", err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatalf("transaction: %v", err)
	}
	clean("rolled back transaction")

	// Saving the refused record again is how a consumer retries.
	if err := app.Save(rec); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if got := f.names(); !slices.Equal(got, []string{"refused"}) {
		t.Errorf("after the retry Synadia has %v", got)
	}
}

// Losing track of an account at Synadia costs a place in the plan, so whoever
// saved it must hear about it.
func TestHostedCreateSaysWhatIsLeftBehind(t *testing.T) {
	t.Parallel()
	f, app := startHosted(t)
	save := func(name string) error {
		rec := newRecord(t, app, pbtypes.DefaultAccountCollectionName)
		rec.Set("name", name)
		rec.Set("active", true)
		return app.Save(rec)
	}

	f.set(callCreateKey, 500)
	f.set(callDelete, 500)
	if err := save("undeletable"); err == nil || !strings.Contains(err.Error(), "(acc1) was created at Synadia Cloud but not saved") {
		t.Errorf("cleanup failed: got %v, want the account to delete by hand", err)
	}

	offline := synadia.New(SynadiaOptions{SystemID: "s", APIToken: "t", BaseURL: "http://127.0.0.1:1"})
	if _, _, err := offline.CreateAccount(t.Context(), "x"); err == nil || synadia.IsUnclear(err) {
		t.Errorf("nothing was sent, so no account can exist: %v", err)
	}

	f.mu.Lock()
	f.loseMake = true
	f.mu.Unlock()
	if err := save("no-answer"); err == nil || !strings.Contains(err.Error(), "may exist at Synadia") {
		t.Errorf("lost answer: got %v, want a warning that the account may exist", err)
	}
}

// The delete must be on disk with the row's own delete, not after a queue run
// that is waiting for Synadia: a crash in between would lose it for good.
func TestHostedDeleteSurvivesACrash(t *testing.T) {
	t.Parallel()
	f, app := startHosted(t)
	busy, _ := createAccount(t, app, "busy")
	gone, _ := createAccount(t, app, "gone")
	waitForEmptyQueue(t, app)

	hold := make(chan struct{})
	f.mu.Lock()
	f.hold = hold
	f.mu.Unlock()
	setField(t, app, pbtypes.DefaultAccountCollectionName, busy, "active", false)
	time.Sleep(300 * time.Millisecond) // the run now waits, holding the queue lock

	deleted := make(chan error, 1)
	rec := reload(t, app, pbtypes.DefaultAccountCollectionName, gone)
	go func() { deleted <- app.Delete(rec) }()
	waitFor(t, "the row to be deleted", func() bool {
		_, err := app.FindRecordById(pbtypes.DefaultAccountCollectionName, gone)
		return err != nil
	})
	rows := must[[]*core.Record](t)(app.FindAllRecords(pbtypes.PublishQueueCollectionName))
	if !slices.ContainsFunc(rows, func(r *core.Record) bool {
		return r.GetString("account_id") == gone && r.GetString("synadia_account_id") != ""
	}) {
		t.Error("the row is gone and nothing on disk says to delete the account at Synadia")
	}

	close(hold)
	if err := <-deleted; err != nil {
		t.Fatal(err)
	}
	waitForEmptyQueue(t, app)
	if got := f.names(); !slices.Equal(got, []string{"busy"}) {
		t.Errorf("Synadia has %v, want only busy", got)
	}
}

// A revocation waits out an outage longer than the ten attempts a refusal gets.
func TestHostedOutageKeepsRevocation(t *testing.T) {
	t.Parallel()
	f, app := startHosted(t)
	accountID, _ := createAccount(t, app, "Acme")
	user := createUser(t, app, "u", accountID, openRole(t, app))
	old := creds(t, app, user)
	f.canConnect(t, old, true, "the user to connect")
	waitForEmptyQueue(t, app)

	f.set("*", 503)
	setField(t, app, pbtypes.DefaultUserCollectionName, user, "revoke", true)
	// Ten attempts take half a second at this interval.
	time.Sleep(1500 * time.Millisecond)
	rows := must[[]*core.Record](t)(app.FindAllRecords(pbtypes.PublishQueueCollectionName))
	if len(rows) != 1 || rows[0].GetInt("attempts") != 0 || !rows[0].GetDateTime("failed_at").IsZero() {
		t.Fatalf("the outage used up the queue row: %v", rows)
	}
	if !strings.Contains(rows[0].GetString("message"), "503") {
		t.Errorf("the row does not say why it waits: %q", rows[0].GetString("message"))
	}

	f.set("*", 0)
	f.canConnect(t, old, false, "the revocation to arrive after the outage")
}

// The system account exists only here, but every change to one of its users queues
// it like any other account.
func TestHostedSystemAccountStaysLocal(t *testing.T) {
	t.Parallel()
	f, app := startHosted(t)
	sys := must[*core.Record](t)(app.FindFirstRecordByData(pbtypes.DefaultUserCollectionName, "nats_username", "sys"))
	setField(t, app, pbtypes.DefaultUserCollectionName, sys.Id, "description", "x")
	waitForEmptyQueue(t, app)
	// A row that was given up on is not pending, but it is still there.
	if rows := must[[]*core.Record](t)(app.FindAllRecords(pbtypes.PublishQueueCollectionName)); len(rows) != 0 {
		t.Errorf("the system account was sent to Synadia: %s", rows[0].GetString("message"))
	}
	if got := f.names(); len(got) != 0 {
		t.Errorf("Synadia has %v, want no accounts", got)
	}
}

// A real refusal is still given up on, so it cannot be retried forever.
func TestHostedRefusalGivesUp(t *testing.T) {
	t.Parallel()
	f, app := startHosted(t)
	accountID, _ := createAccount(t, app, "Acme")
	waitForEmptyQueue(t, app)
	f.set(callGetGroup, 403)
	setField(t, app, pbtypes.DefaultAccountCollectionName, accountID, "description", "x")
	waitFor(t, "the queue row to be marked failed", func() bool {
		rows, err := app.FindAllRecords(pbtypes.PublishQueueCollectionName)
		return err == nil && len(rows) == 1 && !rows[0].GetDateTime("failed_at").IsZero()
	})
}

func TestHostedRefusesWhatItDoesNotSupport(t *testing.T) {
	t.Parallel()
	f, app := startHosted(t)
	accountID, _ := createAccount(t, app, "Acme")

	for field, value := range map[string]any{"rotate_keys": true, "add_signing_key": true, "remove_signing_key": "A1"} {
		rec := reload(t, app, pbtypes.DefaultAccountCollectionName, accountID)
		rec.Set(field, value)
		if err := app.Save(rec); !errors.Is(err, ErrNotSupportedHosted) {
			t.Errorf("%s: got %v", field, err)
		}
	}
	for _, collection := range []string{pbtypes.DefaultExportCollectionName, pbtypes.DefaultImportCollectionName} {
		rec := newRecord(t, app, collection)
		rec.Set("account_id", accountID)
		if err := app.Save(rec); !errors.Is(err, ErrNotSupportedHosted) {
			t.Errorf("%s: got %v", collection, err)
		}
	}
	// The same account still takes an ordinary change.
	setField(t, app, pbtypes.DefaultAccountCollectionName, accountID, "description", "ok")

	if err := CheckSynadia(context.Background(), hostedOptions(f).Synadia); err != nil {
		t.Errorf("CheckSynadia: %v", err)
	}
	wrong := hostedOptions(f).Synadia
	wrong.APIToken = "wrong"
	if err := CheckSynadia(context.Background(), wrong); err == nil {
		t.Error("CheckSynadia accepted a wrong token")
	} else if strings.Contains(err.Error(), "wrong") {
		t.Errorf("the error shows the token: %v", err)
	}
}

// A record that could name another account at Synadia could suspend or delete it.
func TestSynadiaIDsAreNotWritable(t *testing.T) {
	t.Parallel()
	f := newFakeCloud(t)
	selfOperated := DefaultOptions()
	selfOperated.LogToConsole = false
	selfOperated.NATSServerURL = "nats://127.0.0.1:1"

	for name, opts := range map[string]Options{"hosted": hostedOptions(f), "self-operated": selfOperated} {
		t.Run(name, func(t *testing.T) {
			app, _, err := startApp(t, t.TempDir(), opts)
			if err != nil {
				t.Fatal(err)
			}
			rec := newRecord(t, app, pbtypes.DefaultAccountCollectionName)
			rec.Set("name", "sneaky")
			rec.Set("synadia_account_id", "someone-else")
			rec.Set("synadia_key_group_id", "someone-else")
			if err := app.Save(rec); err != nil {
				t.Fatal(err)
			}
			for _, field := range []string{"synadia_account_id", "synadia_key_group_id"} {
				stored := reload(t, app, pbtypes.DefaultAccountCollectionName, rec.Id)
				if stored.GetString(field) == "someone-else" {
					t.Errorf("create stored a caller's %s", field)
				}
				stored.Set(field, "someone-else")
				if err := app.Save(stored); !errors.Is(err, ErrSynadiaIDImmutable) {
					t.Errorf("update of %s: got %v", field, err)
				}
			}
			setField(t, app, pbtypes.DefaultAccountCollectionName, rec.Id, "description", "ok")
		})
	}
}

func TestBackendCannotSwitch(t *testing.T) {
	t.Parallel()
	f := newFakeCloud(t)
	hosted := hostedOptions(f)
	selfOperated := hosted
	selfOperated.Synadia = SynadiaOptions{}
	selfOperated.NATSServerURL = "nats://127.0.0.1:1"

	for name, c := range map[string]struct{ first, second Options }{
		"hosted to self-operated": {hosted, selfOperated},
		"self-operated to hosted": {selfOperated, hosted},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			boot := func(opts Options, fill bool) error {
				app, stop, err := startApp(t, dir, opts)
				defer stop()
				if err == nil && fill {
					createAccount(t, app, "Acme")
				}
				return err
			}
			if err := boot(c.first, true); err != nil {
				t.Fatal(err)
			}
			if err := boot(c.second, false); !errors.Is(err, ErrBackendMismatch) {
				t.Errorf("switching: got %v", err)
			}
			if err := boot(c.first, false); err != nil {
				t.Errorf("the original backend no longer starts: %v", err)
			}
		})
	}

	half := DefaultOptions()
	half.Synadia.SystemID = "sys1"
	if err := validateOptions(half); err == nil {
		t.Error("a system ID without a token was accepted")
	}
}
