package sync

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/router"
	"github.com/skeeeon/pb-nats/internal/jwt"
	pbtypes "github.com/skeeeon/pb-nats/internal/types"
)

func manySubjects(n int) []string {
	subjects := make([]string, n)
	for i := range subjects {
		subjects[i] = fmt.Sprintf("site-%03d.sensor.*.temperature", i)
	}
	return subjects
}

func newRoleSizeFixture(t *testing.T) *syncFixture {
	t.Helper()
	f := newSyncFixture(t)
	f.sm.setupRoleHooks()
	return f
}

func (f *syncFixture) newRole(t *testing.T, publish any) *core.Record {
	t.Helper()
	roles, err := f.app.FindCollectionByNameOrId(f.options.RoleCollectionName)
	if err != nil {
		t.Fatalf("find roles collection: %v", err)
	}
	role := core.NewRecord(roles)
	role.Set("name", "r")
	role.Set("publish_permissions", publish)
	return role
}

func TestRoleTooLargeIsRefused(t *testing.T) {
	f := newRoleSizeFixture(t)

	// Create: a role that fits, and one that does not.
	if err := f.app.Save(f.newRole(t, manySubjects(20))); err != nil {
		t.Fatalf("a role of 20 subjects was refused: %v", err)
	}
	err := f.app.Save(f.newRole(t, manySubjects(120)))
	if !errors.Is(err, pbtypes.ErrRoleTooLarge) {
		t.Fatalf("create: got %v, want ErrRoleTooLarge", err)
	}
	// A plain error reaches a REST caller as "Failed to update record."
	var apiErr *router.ApiError
	if !errors.As(err, &apiErr) || apiErr.Status != 400 {
		t.Fatalf("the refusal is not a 400 with a message: %v", err)
	}
	if !strings.Contains(strings.ToLower(apiErr.Message), "too large") || !strings.Contains(apiErr.Message, fmt.Sprint(jwt.MaxRoleJWTSize)) {
		t.Errorf("the message does not name the problem and the limit: %q", apiErr.Message)
	}

	// Update: an edit that removes a grant and outgrows the limit must not save
	// at all, or the console shows a grant as gone while it still works.
	role := f.newRole(t, []string{"secret.>"})
	if err := f.app.Save(role); err != nil {
		t.Fatalf("save role: %v", err)
	}
	role, err = f.app.FindRecordById(f.options.RoleCollectionName, role.Id)
	if err != nil {
		t.Fatalf("reload role: %v", err)
	}
	role.Set("publish_permissions", manySubjects(120))
	if err := f.app.Save(role); !errors.Is(err, pbtypes.ErrRoleTooLarge) {
		t.Fatalf("update: got %v, want ErrRoleTooLarge", err)
	}
	stored, err := f.app.FindRecordById(f.options.RoleCollectionName, role.Id)
	if err != nil {
		t.Fatalf("reload role: %v", err)
	}
	if got := stored.GetString("publish_permissions"); !strings.Contains(got, "secret.") {
		t.Errorf("a refused edit changed the role: %s", got)
	}
}

// A role that was over the limit before the check existed can be re-saved and
// trimmed in steps, and cannot grow.
func TestRoleAlreadyTooLargeCanOnlyShrink(t *testing.T) {
	f := newSyncFixture(t)
	role := f.newRole(t, manySubjects(110))
	if err := f.app.Save(role); err != nil { // no hooks yet
		t.Fatalf("save role: %v", err)
	}
	f.sm.setupRoleHooks()

	save := func(set func(*core.Record)) error {
		t.Helper()
		r, err := f.app.FindRecordById(f.options.RoleCollectionName, role.Id)
		if err != nil {
			t.Fatalf("reload role: %v", err)
		}
		set(r)
		return f.app.Save(r)
	}
	if err := save(func(r *core.Record) { r.Set("name", "renamed") }); err != nil {
		t.Errorf("an unrelated edit was refused: %v", err)
	}
	if err := save(func(r *core.Record) { r.Set("publish_permissions", manySubjects(111)) }); !errors.Is(err, pbtypes.ErrRoleTooLarge) {
		t.Errorf("growing: got %v, want ErrRoleTooLarge", err)
	}
	if err := save(func(r *core.Record) { r.Set("publish_permissions", manySubjects(105)) }); err != nil {
		t.Errorf("trimming to a size still over the limit was refused: %v", err)
	}
}

func TestRoleWithUnreadablePermissionsIsRefused(t *testing.T) {
	f := newRoleSizeFixture(t)
	if err := f.app.Save(f.newRole(t, map[string]any{"not": "a list"})); !errors.Is(err, pbtypes.ErrRoleInvalid) {
		t.Errorf("got %v, want ErrRoleInvalid", err)
	}
	if err := f.app.Save(f.newRole(t, nil)); err != nil {
		t.Errorf("a role with no permissions was refused: %v", err)
	}
}
