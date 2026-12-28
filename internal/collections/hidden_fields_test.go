package collections

import (
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	pbtypes "github.com/skeeeon/pb-nats/internal/types"
)

// TestSecretsAreHidden runs start-up on a fresh install and on one whose collections
// predate hidden keys, and asserts on what the API would serialize. pb-nats itself must
// still read the values.
func TestSecretsAreHidden(t *testing.T) {
	secrets := []string{"private_key", "seed", "signing_private_key", "signing_seed", "signing_keys_private"}

	for _, old := range []bool{false, true} {
		name := "fresh install"
		if old {
			name = "old install"
		}
		t.Run(name, func(t *testing.T) {
			app := newTestApp(t)
			options := testOptions()
			cm := NewManager(app, options)
			if err := cm.InitializeCollections(); err != nil {
				t.Fatalf("InitializeCollections: %v", err)
			}
			collections := []string{pbtypes.SystemOperatorCollectionName, options.AccountCollectionName, options.UserCollectionName}

			if old {
				for _, name := range collections {
					c, err := app.FindCollectionByNameOrId(name)
					if err != nil {
						t.Fatal(err)
					}
					if name != options.UserCollectionName {
						c.Fields.Add(&core.TextField{Name: "signing_private_key"}, &core.TextField{Name: "signing_seed"})
					}
					for _, s := range secrets {
						if f := c.Fields.GetByName(s); f != nil {
							f.SetHidden(false)
						}
					}
					if err := app.Save(c); err != nil {
						t.Fatal(err)
					}
				}
				// Every start runs this.
				if err := cm.InitializeCollections(); err != nil {
					t.Fatalf("InitializeCollections on the old shape: %v", err)
				}
			}

			for _, name := range collections {
				c, err := app.FindCollectionByNameOrId(name)
				if err != nil {
					t.Fatal(err)
				}
				rec := core.NewRecord(c)
				rec.Set("public_key", "PUBLIC")
				found := 0
				for _, s := range secrets {
					if c.Fields.GetByName(s) == nil {
						continue
					}
					found++
					rec.Set(s, `"SECRET"`)
					if rec.GetString(s) == "" {
						t.Errorf("%s.%s: pb-nats cannot read it", name, s)
					}
				}
				if found < 2 {
					t.Fatalf("%s has %d secret fields, so this test checks nothing", name, found)
				}
				public := rec.PublicExport()
				for _, s := range secrets {
					if _, shown := public[s]; shown {
						t.Errorf("%s.%s is in the API response", name, s)
					}
				}
				if public["public_key"] != "PUBLIC" {
					t.Errorf("%s.public_key left the API response", name)
				}
			}
		})
	}
}
