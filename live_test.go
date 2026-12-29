package pbnats

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/skeeeon/pb-nats/internal/synadia"
	pbtypes "github.com/skeeeon/pb-nats/internal/types"
)

// TestSynadiaLive runs the smoke test against Synadia Cloud itself. Without the
// two variables it is skipped. It creates one account, and deletes it again
// unless the run is killed.
func TestSynadiaLive(t *testing.T) {
	opts := SynadiaOptions{SystemID: os.Getenv("SYNADIA_SYSTEM_ID"), APIToken: os.Getenv("SYNADIA_API_TOKEN")}
	if !opts.Enabled() {
		t.Skip("set SYNADIA_SYSTEM_ID and SYNADIA_API_TOKEN to run against Synadia Cloud")
	}
	smoke(t, opts, "tls://connect.ngs.global", "wss://connect.ngs.global", "tls://connect.ngs.global:7422")
}

// TestSynadiaSmoke keeps the smoke test itself working.
func TestSynadiaSmoke(t *testing.T) {
	t.Parallel()
	f := newFakeCloud(t)
	varz := must[*server.Varz](t)(f.ns.Varz(nil))
	smoke(t, hostedOptions(f).Synadia, f.ns.ClientURL(), f.ns.WebsocketURL(),
		fmt.Sprintf("nats://127.0.0.1:%d", varz.LeafNode.Port))
	if left := f.names(); len(left) != 0 {
		t.Errorf("accounts left behind: %v", left)
	}
}

// smoke checks everything pb-nats relies on Synadia for, through pb-nats.
func smoke(t *testing.T, cloud SynadiaOptions, natsURL, wsURL, leafURL string) {
	opts := DefaultOptions()
	opts.LogToConsole = false
	opts.PublishQueueInterval = time.Second
	opts.DebounceInterval = 10 * time.Millisecond
	opts.Synadia = cloud
	app, _, err := startApp(t, t.TempDir(), opts)
	if err != nil {
		t.Fatal(err)
	}

	accountID, accountPub := createAccount(t, app, fmt.Sprintf("pb-nats-smoke-%d", time.Now().Unix()))
	account := reload(t, app, pbtypes.DefaultAccountCollectionName, accountID)
	// The test deletes the account itself at the end. This is for when it fails.
	t.Cleanup(func() {
		id := account.GetString("synadia_account_id")
		if err := synadia.New(cloud).DeleteAccount(context.Background(), id); err != nil {
			t.Errorf("delete account %s by hand in the Synadia console: %v", account.GetString("name"), err)
		}
	})

	full := openRole(t, app)
	limited := createRole(t, app, "limited")
	setField(t, app, pbtypes.DefaultRoleCollectionName, limited, "publish_permissions", []string{"demo.>"})
	for _, f := range []string{"max_subscriptions", "max_data", "max_payload"} {
		setField(t, app, pbtypes.DefaultRoleCollectionName, limited, f, -1)
	}
	bob := createUser(t, app, "bob", accountID, full)
	alice := createUser(t, app, "alice", accountID, limited)
	bobCreds, aliceCreds := creds(t, app, bob), creds(t, app, alice)

	connects := func(url, credsFile string, want bool, what string, o ...nats.Option) *nats.Conn {
		t.Helper()
		var nc *nats.Conn
		waitFor(t, what, func() bool {
			var err error
			nc, err = nats.Connect(url, append(o, nats.UserCredentialBytes([]byte(credsFile)), nats.NoReconnect(),
				nats.ErrorHandler(func(*nats.Conn, *nats.Subscription, error) {}))...)
			if err != nil {
				return !want && errors.Is(err, nats.ErrAuthorization)
			}
			if !want {
				nc.Close()
			}
			return want
		})
		if nc != nil {
			t.Cleanup(nc.Close)
		}
		t.Log("ok:", what)
		return nc
	}
	crosses := func(from, to *nats.Conn, subject string, want bool, what string) {
		t.Helper()
		sub := must[*nats.Subscription](t)(to.SubscribeSync(subject))
		defer func() { _ = sub.Unsubscribe() }()
		if err := to.Flush(); err != nil {
			t.Fatal(err)
		}
		got := false
		// Repeated, because a new subscription takes a moment to cross a leaf link.
		for deadline := time.Now().Add(10 * time.Second); !got && time.Now().Before(deadline); {
			_ = from.Publish(subject, []byte("x"))
			_, err := sub.NextMsg(500 * time.Millisecond)
			got = err == nil
			if !want && !got && time.Until(deadline) < 7*time.Second {
				break
			}
		}
		if got != want {
			t.Fatalf("%s: message arrived = %v, want %v", what, got, want)
		}
		t.Log("ok:", what)
	}

	hub := connects(natsURL, bobCreds, true, "a user we signed connects")
	device := connects(natsURL, aliceCreds, true, "a limited user connects")
	crosses(device, hub, "demo.a", true, "an allowed subject")
	crosses(device, hub, "other.a", false, "a refused subject")
	connects(wsURL, bobCreds, true, "a browser from another origin connects",
		nats.WebSocketConnectionHeaders(http.Header{"Origin": {"https://console.example.com"}}))

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	js := must[jetstream.JetStream](t)(jetstream.New(hub))
	_, err = js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "unsized", Storage: jetstream.FileStorage})
	var apiErr *jetstream.APIError
	if !errors.As(err, &apiErr) || apiErr.ErrorCode != 10113 {
		// The platform's console asks for a size when it sees this code.
		t.Errorf("a bucket without a size: got %v, want error 10113", err)
	}
	if _, err := js.CreateKeyValue(ctx, jetstream.KeyValueConfig{Bucket: "sized", Storage: jetstream.FileStorage, MaxBytes: 1 << 20}); err != nil {
		t.Errorf("a bucket with a size: %v", err)
	}

	// The max_* fields limit only the site here: Synadia never sees them.
	for _, f := range []string{"max_connections", "max_subscriptions", "max_data", "max_payload"} {
		setField(t, app, pbtypes.DefaultAccountCollectionName, accountID, f, -1)
	}
	accountJWT := reload(t, app, pbtypes.DefaultAccountCollectionName, accountID).GetString("jwt")
	leaf := startLeaf(t, app, accountJWT, accountPub, bobCreds, leafURL)
	site := connects(leaf.ClientURL(), bobCreds, true, "a device logs in at the site")
	crosses(site, hub, "demo.up", true, "site to hub")
	crosses(hub, site, "demo.down", true, "hub to site")

	setField(t, app, pbtypes.DefaultUserCollectionName, alice, "revoke", true)
	connects(natsURL, aliceCreds, false, "a revoked user is refused")
	connects(natsURL, creds(t, app, alice), true, "its new credentials work")
	// SyncAccount reads this list to skip what Synadia already has.
	waitFor(t, "Synadia's account JWT to list the revocation", func() bool { return len(revocations(t, cloud, account)) == 1 })

	setField(t, app, pbtypes.DefaultAccountCollectionName, accountID, "active", false)
	waitFor(t, "the suspension to disconnect", hub.IsClosed)
	connects(natsURL, bobCreds, false, "a suspended account is refused")
	setField(t, app, pbtypes.DefaultAccountCollectionName, accountID, "active", true)
	connects(natsURL, bobCreds, true, "the same credentials work after it is restored")

	setField(t, app, pbtypes.DefaultAccountCollectionName, accountID, "rotate_keys", true)
	connects(natsURL, bobCreds, false, "after a key rotation, the old credentials are refused")
	connects(natsURL, creds(t, app, bob), true, "and the new ones work")

	// Last, because pb-nats does not manage an account any more once it is handed over.
	out, err := runHandover(app, opts, "y")
	if err != nil || !strings.Contains(out, "2 handed over") {
		t.Fatalf("handover: %v\n%s", err, out)
	}
	if out, err = runHandover(app, opts, "y"); err != nil || !strings.Contains(out, "2 already there") || strings.Contains(out, "differs") {
		t.Fatalf("a second handover: %v\n%s", err, out)
	}
	connects(natsURL, creds(t, app, bob), true, "after the handover, the same credentials work")

	for _, id := range []string{alice, bob} {
		if err := app.Delete(reload(t, app, pbtypes.DefaultUserCollectionName, id)); err != nil {
			t.Fatal(err)
		}
	}
	if err := app.Delete(reload(t, app, pbtypes.DefaultAccountCollectionName, accountID)); err != nil {
		t.Fatal(err)
	}
	waitForEmptyQueue(t, app)
	connects(natsURL, bobCreds, false, "a deleted account is refused")
}

func revocations(t *testing.T, cloud SynadiaOptions, account *core.Record) jwt.RevocationList {
	t.Helper()
	base := cloud.BaseURL
	if base == "" {
		base = synadia.DefaultBaseURL
	}
	req := must[*http.Request](t)(http.NewRequest("GET", base+"/api/core/beta/accounts/"+account.GetString("synadia_account_id"), nil))
	req.Header.Set("Authorization", "Bearer "+cloud.APIToken)
	resp := must[*http.Response](t)(http.DefaultClient.Do(req))
	defer resp.Body.Close()
	var body struct{ JWT string }
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	return must[*jwt.AccountClaims](t)(jwt.DecodeAccountClaims(body.JWT)).Revocations
}

// startLeaf runs a site's server from what pb-nats stores: our operator, and the
// account JWT signed by it. Synadia does not give out its own operator JWT.
func startLeaf(t *testing.T, app core.App, accountJWT, accountPub, credsFile, hubURL string) *server.Server {
	t.Helper()
	dir := t.TempDir()
	credsPath := filepath.ToSlash(filepath.Join(dir, "leaf.creds"))
	if err := os.WriteFile(credsPath, []byte(credsFile), 0o600); err != nil {
		t.Fatal(err)
	}
	operators, err := app.FindAllRecords(pbtypes.SystemOperatorCollectionName)
	if err != nil || len(operators) != 1 {
		t.Fatalf("found %d operators: %v", len(operators), err)
	}
	sys := reload(t, app, pbtypes.DefaultAccountCollectionName, operators[0].GetString("system_account_id"))

	conf := filepath.Join(dir, "leaf.conf")
	text := fmt.Sprintf(`
listen: "127.0.0.1:-1"
server_name: smoke-site
operator: %s
system_account: %s
resolver: MEM
resolver_preload: { %s: %s, %s: %s }
leafnodes { remotes: [ { url: %q, credentials: %q, account: %s } ] }
`, operators[0].GetString("jwt"), sys.GetString("public_key"),
		sys.GetString("public_key"), sys.GetString("jwt"), accountPub, accountJWT,
		hubURL, credsPath, accountPub)
	if err := os.WriteFile(conf, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	o := must[*server.Options](t)(server.ProcessConfigFile(conf))
	o.NoSigs, o.NoLog = true, true
	leaf := must[*server.Server](t)(server.NewServer(o))
	leaf.Start()
	t.Cleanup(func() { leaf.Shutdown(); leaf.WaitForShutdown() })
	waitFor(t, "the site to attach to the hub", func() bool { return leaf.NumLeafNodes() == 1 })
	return leaf
}
