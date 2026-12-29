package pbnats

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"ganigeorgiev.com/pocketbase/dbx"
	"ganigeorgiev.com/pocketbase/pocketbase"
	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"github.com/spf13/cobra"

	"github.com/skeeeon/pb-nats/internal/synadia"
	pbtypes "github.com/skeeeon/pb-nats/internal/types"
)

// createHandoverCommand is the way out of a hosted install: it registers the users at
// Synadia Cloud, which until then knows only their accounts. Tested live on 2026-12-28:
// an imported user keeps its key and permissions, and its credentials keep working.
func createHandoverCommand(app *pocketbase.PocketBase, opts CommandOptions) *cobra.Command {
	var yes bool
	cmd := &cobra.Command{
		Use:   "handover",
		Short: "Hand the NATS users over to Synadia Cloud, to stop managing them here",
		Long: `Hand the NATS users over to Synadia Cloud, to stop managing them here.

Synadia Cloud already has the accounts, but not their users. This command imports every
active user there, with its secret key. Existing credentials keep working. Nothing changes
in this database, and running the command again skips the users that are already there.

It cannot hand over a user whose device holds the secret key itself.

Stop this application first, and leave it stopped afterwards: a change made here would no
longer reach the user at Synadia Cloud. Do not delete the accounts here. That deletes them
at Synadia Cloud too, with their streams.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cloud := synadia.New(opts.Synadia)
			if cloud == nil {
				return errors.New("nats handover is only for an install on Synadia Cloud: the Synadia system ID and API token are not set")
			}
			cmd.SilenceUsage = true
			// PocketBase has normally done this already, and a second time would start a
			// second publisher.
			if !app.IsBootstrapped() {
				if err := app.Bootstrap(); err != nil {
					return fmt.Errorf("failed to bootstrap app: %w", err)
				}
			}
			h := &handover{app: app, opts: opts, cloud: cloud, out: cmd.OutOrStdout()}
			if h.opts.AccountCollectionName == "" {
				h.opts.AccountCollectionName = DefaultAccountCollectionName
			}
			if h.opts.UserCollectionName == "" {
				h.opts.UserCollectionName = DefaultUserCollectionName
			}
			if !yes {
				fmt.Fprint(h.out, "This sends the secret key of every active NATS user to Synadia Cloud. Continue? [y/N] ")
				answer, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
				if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
					return errors.New("stopped, nothing was sent")
				}
			}
			return h.run(cmd.Context())
		},
	}
	cmd.Flags().BoolVar(&yes, "yes", false, "Do not ask before sending the keys")
	return cmd
}

type handover struct {
	app   core.App
	opts  CommandOptions
	cloud *synadia.Client
	out   io.Writer

	moved, already, left, failed int
}

func (h *handover) say(format string, args ...any) { fmt.Fprintf(h.out, format+"\n", args...) }

func (h *handover) run(ctx context.Context) error {
	accounts, err := h.app.FindAllRecords(h.opts.AccountCollectionName)
	if err != nil {
		return fmt.Errorf("failed to read accounts: %w", err)
	}
	for _, record := range accounts {
		account := pbtypes.RecordToAccountModel(record, h.opts.EncryptionKey)
		if account.SynadiaAccountID == "" {
			continue // the system account, which exists only here
		}
		h.say("\n%s", account.Name)
		if err := h.account(ctx, account); err != nil {
			if synadia.IsUnavailable(err) {
				return fmt.Errorf("stopped at account %q, run the command again to continue: %w", account.Name, err)
			}
			h.failed++
			h.say("  FAILED: %v", err)
		}
	}
	h.say("\n%d handed over, %d already there, %d left out, %d failed", h.moved, h.already, h.left, h.failed)
	if h.failed > 0 {
		return errors.New("not everything was handed over, see FAILED above")
	}
	return nil
}

func (h *handover) account(ctx context.Context, account *pbtypes.AccountRecord) error {
	// A revocation or suspension can still be waiting in the queue, and nothing would
	// send it once this application is gone.
	revocations, err := account.GetRevocations()
	if err != nil {
		return err
	}
	if err := h.cloud.SyncAccount(ctx, account.SynadiaAccountID, account.SynadiaKeyGroupID, account.Active, revocations); err != nil {
		return err
	}
	if !account.Active {
		h.left++
		h.say("  left out: the account is suspended. To hand over its users, reactivate it first")
		return nil
	}

	there, err := h.cloud.ListUsers(ctx, account.SynadiaAccountID)
	if err != nil {
		return err
	}
	users, err := h.app.FindAllRecords(h.opts.UserCollectionName, dbx.HashExp{"account_id": account.ID})
	if err != nil {
		return fmt.Errorf("failed to read users: %w", err)
	}
	for _, record := range users {
		user := pbtypes.RecordToUserModel(record, h.opts.EncryptionKey)
		held, isThere := there[user.PublicKey]
		switch {
		case isThere && held == user.JWT:
			h.already++
		case isThere:
			h.already++
			h.say("  %s: already there, but it differs from the user here. Compare its permissions", user.NatsUsername)
		case !user.Active:
			h.left++
			h.say("  %s: left out, it is not active", user.NatsUsername)
		case user.DeviceKey:
			h.left++
			h.say("  %s: left out, its device holds the secret key. Make a new user for it at Synadia Cloud", user.NatsUsername)
		case user.JWT == "" || user.Seed == "":
			h.failed++
			h.say("  %s: FAILED: it has no JWT or no secret key here", user.NatsUsername)
		default:
			if err := h.cloud.ImportUser(ctx, user.JWT, user.Seed); synadia.IsUnavailable(err) {
				return err
			} else if err != nil {
				h.failed++
				h.say("  %s: FAILED: %v", user.NatsUsername, err)
				continue
			}
			h.moved++
			h.say("  %s: handed over", user.NatsUsername)
		}
	}
	return nil
}
