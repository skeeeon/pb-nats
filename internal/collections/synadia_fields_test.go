package collections

import (
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"

	pbtypes "github.com/skeeeon/pb-nats/internal/types"
)

// An install from before hosted NATS gets the new fields, and they hold a value:
// PocketBase drops a write to a field the collection does not declare, silently.
func TestEnsureSynadiaFieldsOnExistingCollections(t *testing.T) {
	app := newTestApp(t)
	cm := NewManager(app, testOptions())
	if err := cm.InitializeCollections(); err != nil {
		t.Fatal(err)
	}
	want := map[string]map[string]any{
		pbtypes.DefaultAccountCollectionName: {"name": "a", "synadia_account_id": "x", "synadia_key_group_id": "y"},
		pbtypes.PublishQueueCollectionName:   {"account_id": "a", "action": "delete", "synadia_account_id": "x"},
	}
	for name := range want {
		c, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			t.Fatal(err)
		}
		c.Fields.RemoveByName("synadia_account_id")
		c.Fields.RemoveByName("synadia_key_group_id")
		if err := app.Save(c); err != nil {
			t.Fatal(err)
		}
	}

	if err := cm.InitializeCollections(); err != nil {
		t.Fatal(err)
	}
	for name, values := range want {
		c, err := app.FindCollectionByNameOrId(name)
		if err != nil {
			t.Fatal(err)
		}
		rec := core.NewRecord(c)
		rec.Load(values)
		if err := app.Save(rec); err != nil {
			t.Fatal(err)
		}
		stored, err := app.FindRecordById(name, rec.Id)
		if err != nil {
			t.Fatal(err)
		}
		for field, value := range values {
			if got := stored.GetString(field); got != value {
				t.Errorf("%s.%s = %q after a reload, want %q", name, field, got, value)
			}
		}
	}
}
