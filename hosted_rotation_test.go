package pbnats

import (
	"errors"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/nats-io/nats.go"

	pbtypes "github.com/skeeeon/pb-nats/internal/types"
)

// rotation is a hosted account with two users, one of them suspended.
type rotation struct {
	f                    *fakeCloud
	app                  core.App
	account, cloudID     string
	alice, suspended     string
	oldAlice, oldSuspend string // their credentials before the rotation
}

func startRotation(t *testing.T) *rotation {
	t.Helper()
	f, app := startHosted(t)
	r := &rotation{f: f, app: app}
	r.account, _ = createAccount(t, app, "Acme")
	role := openRole(t, app)
	r.alice, r.suspended = createUser(t, app, "alice", r.account, role), createUser(t, app, "mallory", r.account, role)
	r.oldAlice, r.oldSuspend = creds(t, app, r.alice), creds(t, app, r.suspended)
	setField(t, app, pbtypes.DefaultUserCollectionName, r.suspended, "active", false)
	r.cloudID = r.rec(t).GetString("synadia_account_id")
	waitForEmptyQueue(t, app)
	f.canConnect(t, r.oldAlice, true, "alice to connect")
	return r
}

func (r *rotation) rec(t *testing.T) *core.Record {
	t.Helper()
	return reload(t, r.app, pbtypes.DefaultAccountCollectionName, r.account)
}

func (r *rotation) set(t *testing.T, field string, value any) {
	t.Helper()
	setField(t, r.app, pbtypes.DefaultAccountCollectionName, r.account, field, value)
}

func (r *rotation) tryRotate(t *testing.T) error {
	t.Helper()
	rec := r.rec(t)
	rec.Set("rotate_keys", true)
	return r.app.Save(rec)
}

// done checks the end of every rotation: only the new credentials work.
func (r *rotation) done(t *testing.T) {
	t.Helper()
	r.f.canConnect(t, r.oldAlice, false, "alice's old credentials to be refused")
	r.f.canConnect(t, creds(t, r.app, r.alice), true, "alice's new credentials to work")
	r.f.canConnect(t, r.oldSuspend, false, "the suspended user to stay out")
	waitForEmptyQueue(t, r.app)
	if g := r.f.groupNames(r.cloudID); len(g) != 1 {
		t.Errorf("key groups left at Synadia: %v, want 1", g)
	}
}

func TestHostedRotateKeys(t *testing.T) {
	t.Parallel()
	r := startRotation(t)
	conn := must[*nats.Conn](t)(r.f.connect(r.oldAlice))
	defer conn.Close()
	// Older than the rotation, but not made by pb-nats.
	r.f.mu.Lock()
	a := r.f.accounts[r.cloudID]
	mine := &fakeGroup{id: "sk-" + a.id + "-x", name: "pb-nats by hand", key: a.groups[0].key, disabled: true}
	a.groups = append(a.groups, mine)
	r.f.mu.Unlock()

	before := r.rec(t)
	r.set(t, "rotate_keys", true)
	waitFor(t, "alice's open connection to be closed", conn.IsClosed)
	waitForEmptyQueue(t, r.app)
	if g := r.f.groupNames(r.cloudID); len(g) != 2 || g[0] != mine.name {
		t.Errorf("key groups at Synadia: %v, want the one made by hand and the new one", g)
	}
	r.f.mu.Lock()
	a.groups = a.groups[1:]
	r.f.mu.Unlock()
	r.done(t)

	after := r.rec(t)
	if after.GetBool("rotate_keys") {
		t.Error("the trigger did not clear itself")
	}
	if after.GetString("public_key") != before.GetString("public_key") || after.GetString("synadia_account_id") != r.cloudID {
		t.Error("a rotation changed the account itself")
	}
	if keys := after.GetString("signing_keys"); strings.Count(keys, "public_key") != 1 || keys == before.GetString("signing_keys") {
		t.Errorf("want exactly one new signing key, got %s", keys)
	}
	if creds(t, r.app, r.suspended) == "" || r.f.count(callDelete) != 0 {
		t.Error("the rotation touched more than the keys")
	}

	// And once more, from an account that has been rotated before.
	r.oldAlice = creds(t, r.app, r.alice)
	r.set(t, "rotate_keys", true)
	r.done(t)
}

// A save that fails after the new key was made changes nothing, and no later change
// deletes the key that is in use or one whose save may still be running.
func TestHostedRotateSaveFails(t *testing.T) {
	t.Parallel()
	r := startRotation(t)
	fail := true
	r.app.OnRecordUpdateExecute(pbtypes.DefaultAccountCollectionName).BindFunc(func(e *core.RecordEvent) error {
		if fail {
			return errors.New("disk full")
		}
		return e.Next()
	})
	if err := r.tryRotate(t); err == nil {
		t.Fatal("the save should have failed")
	}
	fail = false

	r.set(t, "description", "an ordinary change")
	waitForEmptyQueue(t, r.app)
	if g := r.f.groupNames(r.cloudID); len(g) != 2 {
		t.Errorf("key groups at Synadia: %v, want the current one and the newer one", g)
	}
	r.f.canConnect(t, r.oldAlice, true, "alice's credentials to work after a failed rotation")

	r.set(t, "rotate_keys", true)
	r.done(t) // which also cleans up the leftover
}

// Rotating is what you do while an account is suspended for a leaked key.
func TestHostedRotateWhileSuspended(t *testing.T) {
	t.Parallel()
	r := startRotation(t)
	r.set(t, "active", false)
	r.f.canConnect(t, r.oldAlice, false, "alice to be refused while suspended")

	r.set(t, "rotate_keys", true)
	waitForEmptyQueue(t, r.app)
	r.f.canConnect(t, creds(t, r.app, r.alice), false, "the new credentials to be refused too")

	r.set(t, "active", true)
	r.done(t)

	// With no active user, no reissue asks for the sync that finishes the rotation.
	setField(t, r.app, pbtypes.DefaultUserCollectionName, r.alice, "active", false)
	r.set(t, "active", false)
	waitForEmptyQueue(t, r.app)
	r.set(t, "rotate_keys", true)
	waitForEmptyQueue(t, r.app)
	r.f.mu.Lock()
	defer r.f.mu.Unlock()
	if g := r.f.accounts[r.cloudID].groups; len(g) != 1 || !g[0].disabled {
		t.Errorf("want one key group, disabled; got %d", len(g))
	}
}

func TestHostedRotateDuringOutage(t *testing.T) {
	t.Parallel()
	r := startRotation(t)

	// No answer at all: refused, and nothing changed.
	r.f.set("*", 503)
	before := r.rec(t).GetString("signing_keys")
	if err := r.tryRotate(t); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("want a refusal that says why, got: %v", err)
	}
	if r.rec(t).GetString("signing_keys") != before {
		t.Error("the refused rotation changed the stored key")
	}
	r.f.set("*", 0)
	r.f.canConnect(t, r.oldAlice, true, "alice's credentials to still work")

	// The new key is made, then Synadia goes away: the old key dies when it is back.
	r.f.set(callPatchGroup, 503)
	r.set(t, "rotate_keys", true)
	r.f.canConnect(t, creds(t, r.app, r.alice), true, "the new credentials to work already")
	time.Sleep(1500 * time.Millisecond) // longer than ten attempts take
	r.f.canConnect(t, r.oldAlice, true, "the old key to still be there")
	r.f.set(callPatchGroup, 0)
	r.done(t)

	// Disabling already cuts the old key off, so a failed delete only leaves a leftover.
	r.oldAlice = creds(t, r.app, r.alice)
	r.f.set(callDropGroup, 503)
	r.set(t, "rotate_keys", true)
	r.f.canConnect(t, r.oldAlice, false, "the old key to be refused before it is deleted")
	r.f.set(callDropGroup, 0)
	r.done(t)
}
