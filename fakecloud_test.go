package pbnats

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nkeys"
)

// fakeCloud is a real operator-mode nats-server behind the few Synadia endpoints
// pb-nats calls. Whether a user can connect is the server's decision. How the API
// itself behaves, only a live run can check: TestSynadiaLive.
type fakeCloud struct {
	t        *testing.T
	ns       *server.Server
	api      *httptest.Server
	operator nkeys.KeyPair

	mu       sync.Mutex
	accounts map[string]*fakeAccount // by id; deleted ones are removed
	nextID   int
	calls    map[string]int // successful calls, by pattern

	// Switches a test flips with set().
	fail map[string]int // pattern -> status to answer; "*" is every call

	hold     chan struct{} // when set, callGetGroup waits until it is closed
	loseMake bool          // create the account, but answer 504
}

type fakeAccount struct {
	id, name string
	token    string
	key      string // the signing key's public half
	disabled bool
	claims   *jwt.AccountClaims
}

func must[T any](t *testing.T) func(T, error) T {
	return func(v T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func newFakeCloud(t *testing.T) *fakeCloud {
	key, str := must[nkeys.KeyPair](t), must[string](t)
	f := &fakeCloud{
		t: t, operator: key(nkeys.CreateOperator()),
		accounts: map[string]*fakeAccount{}, calls: map[string]int{}, fail: map[string]int{},
	}

	sysPub := str(key(nkeys.CreateAccount()).PublicKey())
	op := jwt.NewOperatorClaims(str(f.operator.PublicKey()))
	op.SystemAccount = sysPub

	conf := filepath.Join(t.TempDir(), "hub.conf")
	text := fmt.Sprintf(`
listen: "127.0.0.1:-1"
websocket { listen: "127.0.0.1:-1", no_tls: true }
leafnodes { listen: "127.0.0.1:-1" }
jetstream { store_dir: %q }
operator: %s
system_account: %s
resolver: MEM
resolver_preload: { %s: %s }
`, filepath.ToSlash(t.TempDir()), str(op.Encode(f.operator)), sysPub, sysPub, str(jwt.NewAccountClaims(sysPub).Encode(f.operator)))
	if err := os.WriteFile(conf, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := must[*server.Options](t)(server.ProcessConfigFile(conf))
	opts.NoSigs, opts.NoLog = true, true
	f.ns = must[*server.Server](t)(server.NewServer(opts))
	f.ns.Start()
	t.Cleanup(func() { f.ns.Shutdown(); f.ns.WaitForShutdown() })
	if !f.ns.ReadyForConnections(10 * time.Second) {
		t.Fatal("hub did not start")
	}

	f.api = httptest.NewServer(f.routes())
	t.Cleanup(f.api.Close)
	return f
}

// set makes calls matching pattern answer with status, or work again with 0.
func (f *fakeCloud) set(pattern string, status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.fail[pattern] = status
}

func (f *fakeCloud) count(pattern string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[pattern]
}

func (f *fakeCloud) names() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	names := []string{}
	for _, a := range f.accounts {
		names = append(names, a.name)
	}
	return names
}

// push signs the account and gives it to the server, as Synadia's sync would.
func (f *fakeCloud) push(a *fakeAccount) error {
	a.claims.SigningKeys = jwt.SigningKeys{}
	if a.key != "" && !a.disabled {
		a.claims.SigningKeys.Add(a.key)
	}
	token, err := a.claims.Encode(f.operator)
	if err != nil {
		return err
	}
	a.token = token
	if err := f.ns.AccountResolver().Store(a.claims.Subject, token); err != nil {
		return err
	}
	acc, err := f.ns.LookupAccount(a.claims.Subject)
	if err != nil {
		return err
	}
	signed, err := jwt.DecodeAccountClaims(token)
	if err != nil {
		return err
	}
	f.ns.UpdateAccountClaims(acc, signed)
	return nil
}

const (
	callGetSystem  = "GET /systems/{id}"
	callCreate     = "POST /systems/{id}/accounts"
	callGet        = "GET /accounts/{id}"
	callDelete     = "DELETE /accounts/{id}"
	callCreateKey  = "POST /accounts/{id}/account-sk-groups"
	callGetGroup   = "GET /account-sk-groups/{id}"
	callPatchGroup = "PATCH /account-sk-groups/{id}"
	callRevoke     = "PUT /accounts/{id}/nats-user-revocations/{pub}"
)

func (f *fakeCloud) routes() http.Handler {
	mux := http.NewServeMux()
	// The key group of account "acc1" is "sk-acc1". Creating an account has none yet.
	handle := func(pattern string, fn func(r *http.Request, a *fakeAccount) (int, any, error)) {
		method, path, _ := strings.Cut(pattern, " ")
		mux.HandleFunc(method+" /api/core/beta"+path, func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			hold := f.hold
			f.mu.Unlock()
			if hold != nil && pattern == callGetGroup {
				<-hold
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			status := f.fail[pattern]
			if status == 0 {
				status = f.fail["*"]
			}
			if status != 0 {
				http.Error(w, "the plan allows no more accounts", status)
				return
			}
			if r.Header.Get("Authorization") != "Bearer test-token" {
				http.Error(w, "no token", http.StatusUnauthorized)
				return
			}
			account := f.accounts[strings.TrimPrefix(r.PathValue("id"), "sk-")]
			if account == nil && !strings.Contains(path, "/systems/") {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			code, body, err := fn(r, account)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			f.calls[pattern]++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(code)
			if body != nil {
				_ = json.NewEncoder(w).Encode(body)
			}
		})
	}
	view := func(a *fakeAccount) map[string]any {
		return map[string]any{"id": a.id, "name": a.name, "account_public_key": a.claims.Subject, "jwt": a.token}
	}
	group := func(a *fakeAccount) map[string]any {
		return map[string]any{"id": "sk-" + a.id, "disabled": a.disabled}
	}

	handle(callGetSystem, func(r *http.Request, _ *fakeAccount) (int, any, error) {
		return 200, map[string]any{"id": r.PathValue("id")}, nil
	})
	handle(callCreate, func(r *http.Request, _ *fakeAccount) (int, any, error) {
		var req struct{ Name string }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return 0, nil, err
		}
		kp, err := nkeys.CreateAccount()
		if err != nil {
			return 0, nil, err
		}
		pub, err := kp.PublicKey()
		if err != nil {
			return 0, nil, err
		}
		f.nextID++
		a := &fakeAccount{id: fmt.Sprintf("acc%d", f.nextID), name: req.Name, claims: jwt.NewAccountClaims(pub)}
		// As on Synadia: limits per replica count, and a size required on every stream.
		a.claims.Limits.JetStreamTieredLimits = jwt.JetStreamTieredLimits{
			"R1": {DiskStorage: 1 << 30, Streams: 5, Consumer: 50, MaxBytesRequired: true},
		}
		f.accounts[a.id] = a
		if f.loseMake {
			return 504, nil, f.push(a)
		}
		return 201, view(a), f.push(a)
	})
	handle(callGet, func(_ *http.Request, a *fakeAccount) (int, any, error) { return 200, view(a), nil })
	handle(callDelete, func(_ *http.Request, a *fakeAccount) (int, any, error) {
		delete(f.accounts, a.id)
		a.key = ""
		return 204, nil, f.push(a)
	})
	handle(callCreateKey, func(_ *http.Request, a *fakeAccount) (int, any, error) {
		kp, err := nkeys.CreateAccount()
		if err != nil {
			return 0, nil, err
		}
		seed, err := kp.Seed()
		if err != nil {
			return 0, nil, err
		}
		if a.key, err = kp.PublicKey(); err != nil {
			return 0, nil, err
		}
		body := group(a)
		body["seed"] = string(seed)
		return 201, body, f.push(a)
	})
	handle(callGetGroup, func(_ *http.Request, a *fakeAccount) (int, any, error) { return 200, group(a), nil })
	handle(callPatchGroup, func(r *http.Request, a *fakeAccount) (int, any, error) {
		var req struct{ Disabled bool }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return 0, nil, err
		}
		a.disabled = req.Disabled
		return 200, group(a), f.push(a)
	})
	handle(callRevoke, func(r *http.Request, a *fakeAccount) (int, any, error) {
		var req struct{ Before int64 }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			return 0, nil, err
		}
		a.claims.RevokeAt(r.PathValue("pub"), time.Unix(req.Before, 0))
		return 200, map[string]any{"account_id": a.id, "before": req.Before}, f.push(a)
	})
	return mux
}
