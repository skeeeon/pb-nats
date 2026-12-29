package sync

import (
	"context"
	"errors"
	"fmt"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/skeeeon/pb-nats/internal/synadia"
	pbtypes "github.com/skeeeon/pb-nats/internal/types"
	"github.com/skeeeon/pb-nats/internal/utils"
)

// Hosted NATS: Synadia Cloud owns the operator and the accounts. Everything about
// users is the same code as self-operated. This file is what differs for accounts:
// how one is created, and what hosted refuses.

// setupSynadiaFieldHooks guards the two Synadia ids on an account, in BOTH
// flavors. They are the library's own. A consumer's API rules may let a tenant
// edit its account, and an id pointing at another account would suspend or delete
// that one. On a self-operated install, any value there stops the next start
// (see checkBackend in the root package).
func (sm *Manager) setupSynadiaFieldHooks() {
	sm.app.OnRecordCreate(sm.options.AccountCollectionName).BindFunc(func(e *core.RecordEvent) error {
		e.Record.Set("synadia_account_id", "")
		e.Record.Set("synadia_key_group_id", "")
		return e.Next()
	})

	sm.app.OnRecordUpdate(sm.options.AccountCollectionName).BindFunc(func(e *core.RecordEvent) error {
		// The stored row, not Original(): that is blank on a record being saved a
		// second time by its create hook.
		stored, err := e.App.FindRecordById(e.Record.Collection(), e.Record.Id)
		if err != nil {
			return utils.WrapError(err, "failed to read the stored account")
		}
		for _, field := range []string{"synadia_account_id", "synadia_key_group_id"} {
			if e.Record.GetString(field) != stored.GetString(field) {
				return refuse(pbtypes.ErrSynadiaIDImmutable)
			}
		}
		return e.Next()
	})
}

// setupHostedHooks registers what is different when Synadia owns the accounts.
func (sm *Manager) setupHostedHooks() {
	accounts := sm.options.AccountCollectionName

	// The account is made at Synadia first, so a refusal (a full plan) stops the
	// save and its message reaches the caller. The Execute hook runs after
	// validation, so an invalid record never makes an account.
	sm.app.OnRecordCreateExecute(accounts).BindFunc(func(e *core.RecordEvent) error {
		// Background: RecordEvent has no context from PocketBase 0.43 on. The
		// client has its own timeout.
		if err := sm.createHostedAccount(context.Background(), e.Record); err != nil {
			err = utils.WrapErrorf(err, "failed to create account %q at Synadia Cloud", e.Record.GetString("name"))
			sm.logger.Warning("%v", err)
			return refuse(err)
		}
		return e.Next()
	})

	// Runs for a failed save and for a transaction that is rolled back later.
	sm.app.OnRecordAfterCreateError(accounts).BindFunc(func(e *core.RecordErrorEvent) error {
		return errors.Join(e.Next(), sm.dropUnsavedAccount(e.Record))
	})

	sm.app.OnRecordAfterCreateSuccess(accounts).BindFunc(func(e *core.RecordEvent) error {
		sm.unsavedAccounts.Delete(e.Record.GetString("synadia_account_id"))
		// Even an account created inactive: its key is enabled at Synadia until the
		// queue disables it.
		sm.scheduleSync(e.Record.Id, pbtypes.PublishActionUpsert)
		return e.Next()
	})

	// The after-delete hook queues this too, but only once a queue run in progress
	// ends, which can take a while. Deleting twice is harmless.
	sm.app.OnRecordDeleteExecute(accounts).BindFunc(func(e *core.RecordEvent) error {
		if e.Record.GetString("synadia_account_id") == "" ||
			!sm.shouldHandleEvent(accounts, pbtypes.EventTypeAccountDelete) {
			return e.Next()
		}
		app := e.App
		defer func() { e.App = app }()
		return app.RunInTransaction(func(tx core.App) error {
			e.App = tx
			if err := sm.publisher.QueueHostedDelete(tx, e.Record); err != nil {
				return err
			}
			return e.Next()
		})
	})

	sm.app.OnRecordUpdate(accounts).BindFunc(func(e *core.RecordEvent) error {
		if e.Record.GetBool("add_signing_key") || e.Record.GetString("remove_signing_key") != "" {
			return refuse(fmt.Errorf("adding or removing an account signing key: %w", pbtypes.ErrNotSupportedHosted))
		}
		return e.Next()
	})

	refuseLink := func(e *core.RecordEvent) error {
		return refuse(fmt.Errorf("account exports and imports: %w", pbtypes.ErrNotSupportedHosted))
	}
	links := []string{sm.options.ExportCollectionName, sm.options.ImportCollectionName}
	sm.app.OnRecordCreate(links...).BindFunc(refuseLink)
	sm.app.OnRecordUpdate(links...).BindFunc(refuseLink)
}

// createHostedAccount makes the account and its signing key at Synadia, and fills
// the record. From there on it looks like any other account, except that there is
// no account seed: Synadia keeps it.
func (sm *Manager) createHostedAccount(ctx context.Context, record *core.Record) error {
	id, publicKey, err := sm.synadia.CreateAccount(ctx, record.GetString("name"))
	if synadia.IsUnclear(err) {
		// Names are not unique at Synadia, so do not look for it and delete it.
		return fmt.Errorf("the account may exist at Synadia all the same. Look in the Synadia console, and delete it there before you try again: %w", err)
	}
	if err != nil {
		return err
	}
	// From here a failure must delete the account again. See dropUnsavedAccount.
	sm.unsavedAccounts.Store(id, struct{}{})
	record.Set("synadia_account_id", id)
	record.Set("public_key", publicKey)
	record.Set("private_key", "")
	record.Set("seed", "")

	if err := sm.useNewHostedKey(ctx, record); err != nil {
		return err
	}

	// Signed by our own operator and never sent to Synadia. A leaf node trusts our
	// operator, so this copy is what makes edge sites work.
	return sm.generateAccountJWT(record)
}

// useNewHostedKey makes a signing key at Synadia and makes it the record's only one.
// On a rotation the old key works until the queue deletes it (SyncAccount), which
// happens only after the record is saved. So a failed save changes nothing.
func (sm *Manager) useNewHostedKey(ctx context.Context, record *core.Record) error {
	groupID, seed, err := sm.synadia.CreateSigningKey(ctx, record.GetString("synadia_account_id"))
	if err != nil {
		return err
	}
	record.Set("synadia_key_group_id", groupID)

	keyPair, err := sm.nkeyManager.KeyPairFromSeed(seed)
	if err != nil {
		return fmt.Errorf("Synadia returned a signing key that is not a valid seed")
	}
	signingPublic, err := keyPair.PublicKey()
	if err != nil {
		return utils.WrapError(err, "failed to read the signing key")
	}
	return sm.setSigningKey(record, signingPublic, seed)
}

// dropUnsavedAccount deletes an account made at Synadia whose record was not
// saved, so it does not use up a place in the plan. Only ids this process created
// are in unsavedAccounts, so a record can never name some other account here.
func (sm *Manager) dropUnsavedAccount(record *core.Record) error {
	id := record.GetString("synadia_account_id")
	if _, ours := sm.unsavedAccounts.LoadAndDelete(id); !ours {
		return nil
	}
	// A context of its own: the request that failed may have been cancelled.
	if err := sm.synadia.DeleteAccount(context.Background(), id); err != nil {
		return fmt.Errorf("account %q (%s) was created at Synadia Cloud but not saved here, and deleting it failed. Delete it in the Synadia console: %w",
			record.GetString("name"), id, err)
	}
	return nil
}
