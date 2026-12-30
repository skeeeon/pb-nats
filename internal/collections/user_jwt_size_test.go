package collections

import (
	"fmt"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/skeeeon/pb-nats/internal/jwt"
	"github.com/skeeeon/pb-nats/internal/nkey"
	pbtypes "github.com/skeeeon/pb-nats/internal/types"
)

// TestLargestUserJWTFits signs a user whose role is at the limit and whose own
// four permission fields are full, and checks that both columns hold the result.
// Short subjects ending in ">" are the worst ordinary case, because the claims
// write ">" as six characters.
func TestLargestUserJWTFits(t *testing.T) {
	nm := nkey.NewManager()
	gen := jwt.NewGenerator(nm, pbtypes.Options{})

	fill := func(prefix string, fits func(raw []byte) bool) []byte {
		var subjects []string
		raw := []byte("[]")
		for i := 0; ; i++ {
			subjects = append(subjects, fmt.Sprintf("%s%d.>", prefix, i))
			// Unescaped, as a client may send it, so more subjects fit.
			next := []byte(`["` + strings.Join(subjects, `","`) + `"]`)
			if !fits(next) {
				return raw
			}
			raw = next
		}
	}
	role := &pbtypes.RoleRecord{}
	role.PublishPermissions = fill("r", func(raw []byte) bool {
		size, err := gen.RoleJWTSize(&pbtypes.RoleRecord{PublishPermissions: raw})
		if err != nil {
			t.Fatal(err)
		}
		return size <= jwt.MaxRoleJWTSize
	})
	under5000 := func(raw []byte) bool { return len(raw) <= 5000 }

	_, pub, signingSeed, signingPub, err := nm.GenerateAccountKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	account := &pbtypes.AccountRecord{PublicKey: pub}
	signPub, signPriv := pbtypes.NewSigningKeyPair(signingPub, "", signingSeed)
	account.SigningKeys = []pbtypes.SigningKeyPublic{signPub}
	account.SigningKeysPrivate = []pbtypes.SigningKeyPrivate{signPriv}

	userSeed, userPub, err := nm.GenerateUserKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	user := &pbtypes.NatsUserRecord{
		NatsUsername: "u", PublicKey: userPub, Seed: userSeed,
		PublishPermissions: fill("a", under5000), SubscribePermissions: fill("b", under5000),
		PublishDenyPermissions: fill("c", under5000), SubscribeDenyPermissions: fill("d", under5000),
	}
	user.JWT, err = gen.GenerateUserJWT(user, account, role)
	if err != nil {
		t.Fatal(err)
	}
	creds, err := gen.GenerateCredsFile(user)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("largest user JWT %d, creds file %d", len(user.JWT), len(creds))
	if len(user.JWT) > userJWTMaxLength || len(creds) > userCredsMaxLength {
		t.Errorf("JWT %d (max %d), creds %d (max %d)", len(user.JWT), userJWTMaxLength, len(creds), userCredsMaxLength)
	}
}

// An install from before v0.9.0 has the narrow columns.
func TestUserJWTFieldsAreWidened(t *testing.T) {
	app, opts := newBoundaryFixture(t, "")
	max := func(name string) int {
		c, err := app.FindCollectionByNameOrId(opts.UserCollectionName)
		if err != nil {
			t.Fatal(err)
		}
		return c.Fields.GetByName(name).(*core.TextField).Max
	}
	c, err := app.FindCollectionByNameOrId(opts.UserCollectionName)
	if err != nil {
		t.Fatal(err)
	}
	c.Fields.GetByName("jwt").(*core.TextField).Max = 5000
	c.Fields.GetByName("creds_file").(*core.TextField).Max = 10000
	if err := app.Save(c); err != nil {
		t.Fatal(err)
	}
	if err := NewManager(app, opts).InitializeCollections(); err != nil {
		t.Fatalf("InitializeCollections: %v", err)
	}
	if max("jwt") != userJWTMaxLength || max("creds_file") != userCredsMaxLength {
		t.Errorf("jwt %d, creds_file %d after start", max("jwt"), max("creds_file"))
	}
}
