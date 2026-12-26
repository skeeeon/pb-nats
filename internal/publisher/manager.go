// Package publisher handles publishing NATS account JWTs to NATS servers
package publisher

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	jwt "github.com/nats-io/jwt/v2"
	"github.com/nats-io/nkeys"
	"github.com/skeeeon/pb-nats/internal/connection"
	"github.com/skeeeon/pb-nats/internal/synadia"
	pbtypes "github.com/skeeeon/pb-nats/internal/types"
	"github.com/skeeeon/pb-nats/internal/utils"
)

// Manager orchestrates reliable publishing of account JWTs to NATS servers.
type Manager struct {
	app         *pocketbase.PocketBase
	options     pbtypes.Options
	logger      *utils.Logger
	connManager *connection.Manager
	synadia     *synadia.Client // set when Synadia Cloud hosts NATS; connManager is then never started
	mu          sync.Mutex      // guards the queue records
	runMu       sync.Mutex      // held for a whole ProcessPublishQueue run; Stop waits on it
	ctx         context.Context
	cancelCtx   context.CancelFunc
	done        chan struct{} // closed when processQueuePeriodically returns
}

// NewManager creates a new account publisher with persistent NATS connection and graceful bootstrap.
func NewManager(app *pocketbase.PocketBase, options pbtypes.Options) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	logger := utils.NewLogger(options.LogToConsole)

	connManager := connection.NewManager(
		options.NATSServerURL,
		options.BackupNATSServerURLs,
		options.ConnectionRetryConfig,
		options.ConnectionTimeouts,
		logger,
	)

	return &Manager{
		app:         app,
		options:     options,
		logger:      logger,
		connManager: connManager,
		synadia:     synadia.New(options.Synadia),
		ctx:         ctx,
		cancelCtx:   cancel,
	}
}

// Start initializes the publisher with graceful bootstrap and begins queue processing.
func (p *Manager) Start() error {
	p.logger.Start("Starting NATS account publisher with graceful bootstrap...")

	if p.synadia != nil {
		p.logger.Info("Synadia Cloud hosts NATS: no $SYS connection")
	} else if err := p.initializeBootstrapConnection(); err != nil {
		p.logger.Warning("NATS connection not available during startup (bootstrap mode): %v", err)
		p.logger.Info("Publisher will continue operating - connection will be established when NATS becomes available")
	}

	// Give up-for-dead account deletions another chance, before the queue processor
	// starts and before cleanup can sweep them away. See ReviveFailedDeletes: a
	// failed delete is the one queue operation nothing else can reconstruct.
	if err := p.ReviveFailedDeletes(); err != nil {
		p.logger.Warning("Failed to revive queued account deletions: %v", err)
	}

	p.done = make(chan struct{})
	go func() {
		defer close(p.done)
		p.processQueuePeriodically()
	}()

	p.logger.Success("NATS account publisher started (bootstrap mode enabled)")
	return nil
}

// Stop gracefully shuts down the publisher and closes NATS connection.
//
// It returns only once no queue processing is running, because the caller (the
// app's terminate hook) closes the database next, and a run still reading the
// queue would dereference a closed connection and panic the process. Cancelling
// the context is not enough: it stops the next tick, not the one in progress, and
// the sync hooks' debounce timer starts runs of its own.
func (p *Manager) Stop() {
	p.logger.Stop("Stopping NATS account publisher...")
	p.cancelCtx()
	if p.done != nil {
		<-p.done
	}
	p.runMu.Lock() // wait out a run the debounce timer started
	p.runMu.Unlock()

	if p.connManager != nil {
		if err := p.connManager.Close(); err != nil {
			p.logger.Warning("Error closing connection manager: %v", err)
		}
	}

	p.logger.Success("NATS account publisher stopped")
}

// PublishAccount publishes an account's JWT to NATS for immediate activation.
func (p *Manager) PublishAccount(account *pbtypes.AccountRecord) error {
	if account == nil {
		return utils.WrapError(fmt.Errorf("account record is nil"), "publish account validation failed")
	}
	if err := p.validateAccount(account); err != nil {
		return utils.WrapErrorf(err, "invalid account %s", account.ID)
	}
	return p.publishAccountJWT(account.JWT, account.NormalizeName())
}

// UpdateCredentials pushes refreshed system user credentials to the connection manager.
// Called when the system user's JWT is regenerated so the persistent NATS connection
// doesn't keep authenticating with a stale JWT.
func (p *Manager) UpdateCredentials(jwt, seed string) error {
	if p.synadia != nil {
		return nil // there is no $SYS connection
	}
	return p.connManager.UpdateCredentials(jwt, seed)
}

// QueueAccountUpdate adds an account operation to the reliable publish queue.
// publicKey, accountName and synadiaAccountID are snapshots stored on the queue record so delete
// operations can be published after the account record is gone; pass empty
// strings for upserts (the account is looked up at processing time).
func (p *Manager) QueueAccountUpdate(accountID, action, publicKey, accountName, synadiaAccountID string) error {
	if err := utils.ValidateRequired(accountID, "account ID"); err != nil {
		return utils.WrapError(err, "queue account update validation failed")
	}
	if action != pbtypes.PublishActionUpsert && action != pbtypes.PublishActionDelete {
		return utils.WrapErrorf(fmt.Errorf("invalid action %q", action), "queue account update validation failed")
	}

	p.mu.Lock()
	defer p.mu.Unlock()

	existingRecords, err := p.app.FindAllRecords(pbtypes.PublishQueueCollectionName,
		dbx.And(
			dbx.HashExp{"account_id": accountID},
			dbx.Or(
				dbx.NewExp("failed_at IS NULL"),
				dbx.HashExp{"failed_at": ""},
			),
		))
	if err != nil {
		return utils.WrapErrorf(err, "failed to check existing queue records for account %s", accountID)
	}

	if len(existingRecords) > 0 {
		record := existingRecords[0]
		record.Set("action", action)
		record.Set("attempts", 0)
		record.Set("message", "")
		if publicKey != "" {
			record.Set("account_public_key", publicKey)
			record.Set("account_name", accountName)
			record.Set("synadia_account_id", synadiaAccountID)
		}

		if err := p.app.Save(record); err != nil {
			return utils.WrapErrorf(err, "failed to update queue record for account %s", accountID)
		}
		p.logger.Info("Updated queue record for account %s: action=%s", accountID, action)
	} else {
		if err := p.createQueueRecord(p.app, accountID, action, publicKey, accountName, synadiaAccountID); err != nil {
			return utils.WrapErrorf(err, "failed to create queue record for account %s", accountID)
		}
		p.logger.Info("Created queue record for account %s: action=%s", accountID, action)
	}

	return nil
}

// QueueHostedDelete queues the delete of an account at Synadia inside the
// transaction that deletes its row, so a crash cannot lose it: once the row is
// gone, this is the only record of the Synadia id.
//
// It adds a row and does not take mu. A queue run holds mu during API calls and
// needs the database's write lock, which this transaction holds.
func (p *Manager) QueueHostedDelete(tx core.App, account *core.Record) error {
	return p.createQueueRecord(tx, account.Id, pbtypes.PublishActionDelete,
		account.GetString("public_key"), account.GetString("name"), account.GetString("synadia_account_id"))
}

// ProcessPublishQueue processes all queued operations with bootstrap awareness and retry logic.
//
// Accounts the server refused as needing a re-issue are re-issued here, after
// the queue lock (mu) is released: re-issuing saves the account, and the sync
// hook that save fires queues the upsert, which takes mu. runMu covers the whole
// run, re-issues included, so Stop cannot let the database close under one.
func (p *Manager) ProcessPublishQueue() error {
	p.runMu.Lock()
	defer p.runMu.Unlock()
	if p.ctx.Err() != nil {
		return nil // stopped (see Stop); the queue is processed at next start
	}

	reissue, err := p.processQueue()
	for _, accountID := range reissue {
		if p.ctx.Err() != nil {
			break // stopping: the database is about to close
		}
		p.reissueAccount(accountID)
	}
	return err
}

// processQueue runs every pending queue record and returns the accounts the
// server told us to re-issue.
func (p *Manager) processQueue() ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	records, err := p.app.FindAllRecords(pbtypes.PublishQueueCollectionName,
		dbx.Or(
			dbx.NewExp("failed_at IS NULL"),
			dbx.HashExp{"failed_at": ""},
		))
	if err != nil {
		return nil, utils.WrapError(err, "failed to retrieve publish queue records")
	}

	if len(records) == 0 {
		return nil, nil
	}

	if p.synadia != nil {
		// Oldest attempt first. A run stops when Synadia does not answer, so this
		// keeps one account it cannot serve from blocking the others.
		sort.SliceStable(records, func(i, j int) bool {
			return records[i].GetDateTime("updated").Before(records[j].GetDateTime("updated"))
		})
	} else if p.connManager.IsBootstrapping() {
		p.logger.Info("Bootstrap mode: %d operations queued, waiting for NATS connection", len(records))
		return nil, nil
	}

	p.logger.Process("Processing %d queued publish operations...", len(records))

	processed := 0
	failed := 0
	var reissue []string

	for _, record := range records {
		if err := p.processQueueRecord(record); err != nil {
			failed++
			p.logger.Warning("Failed to process queue record %s: %v", record.Id, err)
			if mustReissue(err) {
				reissue = append(reissue, record.GetString("account_id"))
			}
			if synadia.IsUnavailable(err) {
				// Each further record would wait for its own timeout, and saves
				// that queue a change wait for this run.
				p.logger.Info("Synadia Cloud is not available, trying again later")
				break
			}
		} else {
			processed++
		}
	}

	if processed > 0 || failed > 0 {
		p.logger.Success("Queue processing complete: %d processed, %d failed", processed, failed)
	}

	return reissue, nil
}

// mustReissue reports whether the server refused an account JWT because a later
// one, or a later delete, is already on record. Resending the same JWT can never
// succeed then: only a JWT issued after it can.
//
// nats-server (from the post-quantum release on) keeps a delete as a signed
// tombstone and refuses any account JWT issued at or before it ("jwt was deleted,
// it must be re-issued"). JWT issue times are whole seconds, so an account
// reactivated in the same second its delete went out is refused, and so is
// every retry and every boot-time reconcile, since they all resend the stored
// JWT. The account would be active here and absent from NATS until someone
// edited it. The same server refuses a JWT older than the one it holds ("jwt is
// older than the stored jwt, it must be re-issued"), which a database restored
// from a backup produces. Both messages end the same way, and so does the fix.
func mustReissue(err error) bool {
	return err != nil && strings.Contains(err.Error(), "must be re-issued")
}

// reissueAccount saves the account unchanged. The account update hook signs a
// fresh JWT on every save, and its after-update hook queues the upsert, so the
// next attempt sends a JWT issued now. Run without p.mu held (see
// ProcessPublishQueue). An account that is gone or inactive is left alone: the
// queue removes it rather than publishing it.
func (p *Manager) reissueAccount(accountID string) {
	account, err := p.app.FindRecordById(p.options.AccountCollectionName, accountID)
	if err != nil || !account.GetBool("active") {
		return
	}
	if err := p.app.Save(account); err != nil {
		p.logger.Warning("Failed to re-issue account %s: %v", account.GetString("name"), err)
		return
	}
	p.logger.Info("Re-issued the JWT for account %s, which NATS refused as superseded", account.GetString("name"))
}

// CleanupFailedRecords removes old failed records to prevent unbounded queue growth.
func (p *Manager) CleanupFailedRecords() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	cutoffTime := time.Now().Add(-p.options.FailedRecordRetentionTime)

	failedRecords, err := p.app.FindAllRecords(pbtypes.PublishQueueCollectionName,
		dbx.And(
			dbx.NewExp("failed_at IS NOT NULL"),
			dbx.NewExp("failed_at != ''"),
			dbx.NewExp("failed_at < {:cutoff}", dbx.Params{"cutoff": cutoffTime.Format(time.RFC3339)}),
		))
	if err != nil {
		return utils.WrapError(err, "failed to find old failed records")
	}

	if len(failedRecords) == 0 {
		return nil
	}

	p.logger.Info("Cleaning up %d old failed queue records", len(failedRecords))

	cleaned := 0
	for _, record := range failedRecords {
		if err := p.app.Delete(record); err != nil {
			p.logger.Warning("Failed to delete old failed record %s: %v", record.Id, err)
		} else {
			cleaned++
		}
	}

	if cleaned > 0 {
		p.logger.Success("Cleanup completed: %d old failed records removed", cleaned)
	}

	return nil
}

// ReviveFailedDeletes clears the permanent-failure mark from queued account
// deletions so a restart retries them.
//
// A queue record that exhausts MaxQueueAttempts is marked failed and never retried.
// For an upsert that is harmless — ReconcileAccounts re-enqueues every active
// account at boot. A delete cannot be reconstructed that way: reconciliation walks
// account records, and the account this operation refers to is already gone, so the
// queue row's public key snapshot is the only surviving record of the intent. Left
// dead, and then swept by CleanupFailedRecords, the account stays live in NATS
// forever — precisely the outcome deleting it was meant to prevent, and with no
// trace left to notice it by.
//
// Startup is the natural retry point: whatever made the request fail ten times in a
// row (a server rejecting the claim, a persistent timeout) has had a whole process
// lifetime to change. Attempts stay capped afterwards, so this is a bounded retry
// per boot rather than an unbounded loop.
func (p *Manager) ReviveFailedDeletes() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	records, err := p.app.FindAllRecords(pbtypes.PublishQueueCollectionName,
		dbx.And(
			dbx.HashExp{"action": pbtypes.PublishActionDelete},
			dbx.NewExp("failed_at IS NOT NULL"),
			dbx.NewExp("failed_at != ''"),
		))
	if err != nil {
		return utils.WrapError(err, "failed to find failed delete records")
	}
	if len(records) == 0 {
		return nil
	}

	revived := 0
	for _, record := range records {
		// Without a public key snapshot there is nothing to send and no way to
		// recover it, since the account row is gone. Leave it for cleanup.
		if record.GetString("account_public_key") == "" {
			continue
		}

		record.Set("failed_at", "")
		record.Set("attempts", 0)
		record.Set("message", "Retrying after restart")
		if err := p.app.Save(record); err != nil {
			p.logger.Warning("Failed to revive delete queue record %s: %v", record.Id, err)
			continue
		}
		revived++
	}

	if revived > 0 {
		p.logger.Info("Revived %d failed account deletion(s) for retry", revived)
	}
	return nil
}

// initializeBootstrapConnection attempts NATS connection in bootstrap mode.
func (p *Manager) initializeBootstrapConnection() error {
	sysUser, err := p.getSystemUser()
	if err != nil {
		return utils.WrapError(err, "failed to get system user for NATS connection")
	}

	p.connManager.StartBootstrap(sysUser.JWT, sysUser.Seed)

	err = p.connManager.Connect(sysUser.JWT, sysUser.Seed)
	if err != nil {
		return fmt.Errorf("NATS server not available yet (this is normal during bootstrap)")
	}

	p.logger.Success("NATS connection established immediately")
	return nil
}

// processQueuePeriodically runs queue processing and cleanup on scheduled intervals.
func (p *Manager) processQueuePeriodically() {
	queueTicker := time.NewTicker(p.options.PublishQueueInterval)
	cleanupTicker := time.NewTicker(p.options.FailedRecordCleanupInterval)
	defer queueTicker.Stop()
	defer cleanupTicker.Stop()

	for {
		select {
		case <-queueTicker.C:
			if err := p.ProcessPublishQueue(); err != nil {
				p.logger.Warning("Queue processing error: %v", err)
			}
		case <-cleanupTicker.C:
			if err := p.CleanupFailedRecords(); err != nil {
				p.logger.Warning("Failed record cleanup error: %v", err)
			}
		case <-p.ctx.Done():
			p.logger.Info("Queue processor shutting down...")
			return
		}
	}
}

// processQueueRecord processes a single queue record with retry logic.
func (p *Manager) processQueueRecord(record *core.Record) error {
	accountID := record.GetString("account_id")
	action := record.GetString("action")
	attempts := record.GetInt("attempts")

	if attempts >= pbtypes.MaxQueueAttempts {
		p.logger.Warning("Marking queue record %s as permanently failed after %d attempts", record.Id, attempts)
		record.Set("failed_at", time.Now())
		record.Set("message", "Exceeded maximum retry attempts")
		if err := p.app.Save(record); err != nil {
			return utils.WrapError(err, "failed to mark queue record as failed")
		}
		return nil
	}

	var processErr error
	var accountLabel string

	switch {
	case p.synadia != nil:
		accountLabel, processErr = p.syncToSynadia(record)
	case action == pbtypes.PublishActionUpsert:
		account, err := p.app.FindRecordById(p.options.AccountCollectionName, accountID)
		if err != nil {
			p.logger.Delete("Account %s not found, removing queue record", accountID)
			return p.app.Delete(record)
		}
		accountRecord := pbtypes.RecordToAccountModel(account, p.options.EncryptionKey)
		accountLabel = accountRecord.Name
		// The account's state at processing time decides, not the action that
		// was queued. Every user, export and revocation change queues an
		// upsert without asking whether the account is active, and a pending
		// delete is merged into a later upsert (one row per account). So an
		// inactive account here must be removed, never published: publishing
		// it would put a suspended account back on the server. Removing an
		// account the server does not hold is a no-op there.
		if !accountRecord.Active {
			action = pbtypes.PublishActionDelete
			processErr = p.removeAccountJWT(accountRecord.PublicKey, accountRecord.Name)
		} else {
			processErr = p.PublishAccount(accountRecord)
		}
	case action == pbtypes.PublishActionDelete:
		// Deletes use the snapshot taken at enqueue time - the account record
		// no longer exists by the time the queue is processed.
		publicKey := record.GetString("account_public_key")
		accountLabel = record.GetString("account_name")
		if accountLabel == "" {
			accountLabel = accountID
		}
		if publicKey == "" {
			// Legacy queue record without a snapshot; the account is already
			// gone, so there is nothing we can send to NATS.
			p.logger.Warning("Delete queue record %s has no account public key snapshot, removing", record.Id)
			return p.app.Delete(record)
		}
		processErr = p.removeAccountJWT(publicKey, accountLabel)
	default:
		processErr = fmt.Errorf("unknown action: %s", action)
	}

	if processErr != nil {
		if strings.Contains(processErr.Error(), "bootstrap mode") {
			record.Set("message", "Waiting for NATS connection (bootstrap mode)")
			if err := p.app.Save(record); err != nil {
				return utils.WrapError(err, "failed to update queue record with bootstrap message")
			}
			return nil
		}

		// An outage does not use up attempts: a revocation given up on would leave
		// the user connected.
		if !synadia.IsUnavailable(processErr) {
			record.Set("attempts", attempts+1)
		}
		record.Set("message", utils.TruncateString(processErr.Error(), 500))
		if err := p.app.Save(record); err != nil {
			return utils.WrapError(err, "failed to update queue record with error")
		}
		return processErr
	}

	p.logger.Success("Successfully processed %s for account %s", action, accountLabel)
	return p.app.Delete(record)
}

// syncToSynadia makes one account at Synadia match its record here. The record's
// state decides, not the queued action: a missing record is a deleted account.
func (p *Manager) syncToSynadia(queued *core.Record) (label string, err error) {
	account, err := p.app.FindRecordById(p.options.AccountCollectionName, queued.GetString("account_id"))
	switch {
	case err == nil:
		model := pbtypes.RecordToAccountModel(account, p.options.EncryptionKey)
		if model.SynadiaAccountID == "" {
			return model.Name, nil // the system account, which exists only here
		}
		revocations, err := model.GetRevocations()
		if err != nil {
			return model.Name, utils.WrapError(err, "failed to read the revocation list")
		}
		return model.Name, p.synadia.SyncAccount(p.ctx, model.SynadiaAccountID, model.SynadiaKeyGroupID, model.Active, revocations)

	case !errors.Is(err, sql.ErrNoRows):
		// Not proof that the record is gone. Deleting at Synadia destroys the
		// tenant's streams, so never guess.
		return "", utils.WrapError(err, "failed to look up the account")

	default:
		label = queued.GetString("account_name")
		id := queued.GetString("synadia_account_id")
		if id == "" {
			return label, nil // a change queued just before the delete; its own row follows
		}
		return label, p.synadia.DeleteAccount(p.ctx, id)
	}
}

// claimsResponse mirrors the NATS server's ServerAPIClaimUpdateResponse, the reply
// envelope for both $SYS.REQ.CLAIMS.UPDATE and $SYS.REQ.CLAIMS.DELETE.
//
// The server reports rejected JWTs in the Error field rather than by failing the
// request, so a reply that arrives successfully still has to be inspected. Note the
// server hardcodes Code to 500 for every failure regardless of cause, so Description
// is the only usable signal.
type claimsResponse struct {
	Data *struct {
		Account string `json:"account,omitempty"`
		Code    int    `json:"code,omitempty"`
		Message string `json:"message,omitempty"`
	} `json:"data,omitempty"`
	Error *struct {
		Account     string `json:"account,omitempty"`
		Code        int    `json:"code"`
		Description string `json:"description,omitempty"`
	} `json:"error,omitempty"`
}

// checkClaimsResponse inspects a claims operation reply and returns an error when
// the server rejected the request. The returned status is the server's own message
// (e.g. "jwt updated", "jwt update skipped" when the server already holds an
// equal-or-newer JWT), suitable for logging.
func checkClaimsResponse(data []byte) (string, error) {
	var resp claimsResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		// An unparseable reply is not proof of failure - older or future servers may
		// answer differently - so surface the raw payload and treat it as success.
		return utils.TruncateString(string(data), 100), nil
	}

	if resp.Error != nil {
		description := resp.Error.Description
		if description == "" {
			description = "unspecified error"
		}
		return "", fmt.Errorf("NATS rejected the claims request: %s", description)
	}

	if resp.Data != nil && resp.Data.Message != "" {
		return resp.Data.Message, nil
	}
	return utils.TruncateString(string(data), 100), nil
}

// publishAccountJWT sends account JWT to NATS via $SYS.REQ.CLAIMS.UPDATE.
func (p *Manager) publishAccountJWT(accountJWT, accountName string) error {
	if err := utils.ValidateRequired(accountJWT, "account JWT"); err != nil {
		return utils.WrapError(err, "publish account JWT validation failed")
	}
	if err := utils.ValidateRequired(accountName, "account name"); err != nil {
		return utils.WrapError(err, "publish account JWT validation failed")
	}

	resp, err := p.connManager.Request("$SYS.REQ.CLAIMS.UPDATE", []byte(accountJWT), p.options.ConnectionTimeouts.RequestTimeout)
	if err != nil {
		if strings.Contains(err.Error(), "bootstrap mode") {
			return fmt.Errorf("NATS connection not available (bootstrap mode) - account %s will be published when connection is established", accountName)
		}
		return utils.WrapErrorf(err, "failed to publish account JWT for %s", accountName)
	}

	status, err := checkClaimsResponse(resp.Data)
	if err != nil {
		return utils.WrapErrorf(err, "failed to publish account JWT for %s", accountName)
	}

	p.logger.Publish("Published account %s to NATS: %s", accountName, status)
	return nil
}

// removeAccountJWT removes account from NATS via $SYS.REQ.CLAIMS.DELETE.
func (p *Manager) removeAccountJWT(accountPublicKey, accountName string) error {
	if err := utils.ValidateRequired(accountPublicKey, "account public key"); err != nil {
		return utils.WrapError(err, "remove account JWT validation failed")
	}
	if err := utils.ValidateRequired(accountName, "account name"); err != nil {
		return utils.WrapError(err, "remove account JWT validation failed")
	}

	operator, err := p.getSystemOperator()
	if err != nil {
		return utils.WrapError(err, "failed to get system operator for account deletion")
	}

	deleteJWT, err := buildAccountDeleteClaim(operator, accountPublicKey)
	if err != nil {
		return utils.WrapErrorf(err, "failed to build deletion claim for %s", accountName)
	}

	resp, err := p.connManager.Request("$SYS.REQ.CLAIMS.DELETE", []byte(deleteJWT), p.options.ConnectionTimeouts.RequestTimeout)
	if err != nil {
		if strings.Contains(err.Error(), "bootstrap mode") {
			return fmt.Errorf("NATS connection not available (bootstrap mode) - account %s deletion will be processed when connection is established", accountName)
		}
		return utils.WrapErrorf(err, "failed to delete account JWT for %s", accountName)
	}

	// Deletes report partial failure through the same envelope
	// ("deleted N accounts, failed for M"), so the reply needs the same check.
	status, err := checkClaimsResponse(resp.Data)
	if err != nil {
		return utils.WrapErrorf(err, "failed to delete account JWT for %s", accountName)
	}

	p.logger.Delete("Removed account %s from NATS: %s", accountName, status)
	return nil
}

// createQueueRecord creates a new queue record for account operation.
func (p *Manager) createQueueRecord(app core.App, accountID, action, publicKey, accountName, synadiaAccountID string) error {
	collection, err := app.FindCollectionByNameOrId(pbtypes.PublishQueueCollectionName)
	if err != nil {
		return utils.WrapError(err, "failed to find publish queue collection")
	}

	record := core.NewRecord(collection)
	record.Set("account_id", accountID)
	record.Set("account_public_key", publicKey)
	record.Set("account_name", accountName)
	record.Set("synadia_account_id", synadiaAccountID)
	record.Set("action", action)
	record.Set("attempts", 0)
	record.Set("message", "")
	record.Set("failed_at", "")

	if err := app.Save(record); err != nil {
		return utils.WrapError(err, "failed to save queue record")
	}

	return nil
}

// validateAccount validates account record for publishing operations.
func (p *Manager) validateAccount(account *pbtypes.AccountRecord) error {
	if err := utils.ValidateRequired(account.ID, "account ID"); err != nil {
		return err
	}
	if err := utils.ValidateRequired(account.Name, "account name"); err != nil {
		return err
	}
	if err := utils.ValidateRequired(account.PublicKey, "account public key"); err != nil {
		return err
	}
	if err := utils.ValidateRequired(account.JWT, "account JWT"); err != nil {
		return err
	}
	// An inactive account is never published. processQueueRecord turns a queued
	// upsert for one into a removal before it gets here, because the sync hooks
	// DO queue upserts for inactive accounts (every user, export and revocation
	// change does, and a later upsert overwrites a pending delete). This check is
	// the backstop for any other caller of PublishAccount.
	if !account.Active {
		return fmt.Errorf("account %s is inactive and must not be published", account.Name)
	}
	if account.NormalizeName() == "" {
		return fmt.Errorf("account %s has invalid name", account.Name)
	}
	return nil
}

// getSystemOperator retrieves system operator record for JWT signing operations.
func (p *Manager) getSystemOperator() (*pbtypes.SystemOperatorRecord, error) {
	records, err := p.app.FindAllRecords(pbtypes.SystemOperatorCollectionName)
	if err != nil {
		return nil, utils.WrapError(err, "failed to find system operator records")
	}
	if len(records) == 0 {
		return nil, utils.WrapError(fmt.Errorf("system operator not found"), "system operator lookup failed")
	}

	record := records[0]
	operator := pbtypes.RecordToOperatorModel(record, p.options.EncryptionKey)

	if err := utils.ValidateRequired(operator.PublicKey, "operator public key"); err != nil {
		return nil, utils.WrapError(err, "invalid system operator")
	}
	// The identity seed is deliberately not required. Nothing the publisher does needs
	// it — account JWTs and the CLAIMS.DELETE claim are both signed with the signing key
	// below — and requiring it would block an operator whose identity key has been taken
	// offline. LatestSigningKey is the real invariant.
	if operator.LatestSigningKey() == nil {
		return nil, utils.WrapError(fmt.Errorf("operator has no signing keys"), "invalid system operator")
	}

	return operator, nil
}

// getSystemUser retrieves system user record for NATS authentication.
func (p *Manager) getSystemUser() (*pbtypes.NatsUserRecord, error) {
	operator, err := p.getSystemOperator()
	if err != nil {
		return nil, utils.WrapError(err, "failed to get system operator for account lookup")
	}

	sysAccountID := operator.SystemAccountID
	if sysAccountID == "" {
		return nil, utils.WrapError(fmt.Errorf("system account ID not set on operator"), "system account lookup failed")
	}

	sysUserRecords, err := p.app.FindAllRecords(p.options.UserCollectionName, dbx.HashExp{"nats_username": "sys", "account_id": sysAccountID})
	if err != nil {
		return nil, utils.WrapError(err, "failed to find system user")
	}
	if len(sysUserRecords) == 0 {
		return nil, utils.WrapError(fmt.Errorf("system user not found"), "system user lookup failed")
	}

	user := pbtypes.RecordToUserModel(sysUserRecords[0], p.options.EncryptionKey)

	if err := utils.ValidateRequired(user.JWT, "system user JWT"); err != nil {
		return nil, utils.WrapError(err, "invalid system user")
	}
	if err := utils.ValidateRequired(user.Seed, "system user seed"); err != nil {
		return nil, utils.WrapError(err, "invalid system user")
	}
	if !user.Active {
		return nil, utils.WrapError(fmt.Errorf("system user is inactive"), "system user validation failed")
	}

	return user, nil
}

// buildAccountDeleteClaim encodes the self-signed claim that $SYS.REQ.CLAIMS.DELETE
// requires in order to withdraw an account from the resolver.
//
// It is signed by the operator's signing key, not its identity key, so that one rule
// holds everywhere: pb-nats signs with LatestSigningKey() and the identity key signs
// nothing but the operator JWT.
//
// The server accepts this claim only when it is self-signed by a trusted operator key —
// nats-server's handleDeleteRequest rejects "not self signed" unless subject equals
// issuer, then "not trusted" unless that issuer is in the operator key set. That set is
// the operator subject plus every signing key, except under strict_signing_key_usage,
// which drops the subject. Making subject and issuer both the signing key is accepted
// either way; signing with the identity key, as this used to, is rejected outright the
// moment strict mode is on.
//
// Extracted from removeAccountJWT so the property above is testable without a NATS
// server: decode the result and check issuer, subject and the accounts payload.
func buildAccountDeleteClaim(operator *pbtypes.SystemOperatorRecord, accountPublicKey string) (string, error) {
	signingKey := operator.LatestSigningKey()
	if signingKey == nil {
		return "", fmt.Errorf("operator has no signing keys")
	}

	claim := jwt.NewGenericClaims(signingKey.PublicKey)
	claim.Data["accounts"] = []string{accountPublicKey}

	operatorKP, err := nkeys.FromSeed([]byte(signingKey.Seed))
	if err != nil {
		return "", fmt.Errorf("failed to create operator signing key pair: %w", err)
	}

	deleteJWT, err := claim.Encode(operatorKP)
	if err != nil {
		return "", fmt.Errorf("failed to encode deletion claim: %w", err)
	}

	return deleteJWT, nil
}
