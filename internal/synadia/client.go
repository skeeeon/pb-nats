// Package synadia is the hosted backend: Synadia Cloud owns the operator and the
// accounts, and pb-nats keeps signing the users.
//
// This is the only package that imports the Synadia SDK. Their API is marked
// beta, so a change on their side should end here.
package synadia

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/nats-io/jwt/v2"
	"github.com/synadia-io/control-plane-sdk-go/syncp"

	pbtypes "github.com/skeeeon/pb-nats/internal/types"
	"github.com/skeeeon/pb-nats/internal/utils"
)

// DefaultBaseURL is Synadia Cloud's control plane. The SDK has no default.
const DefaultBaseURL = "https://cloud.synadia.com"

// requestTimeout bounds one API call. An account create waits on it, and so does
// every save that queues a change while the queue is being processed.
const requestTimeout = 10 * time.Second

// signingKeyGroup starts the name of every key group pb-nats makes. An account uses one
// at a time; a rotation replaces the group.
const signingKeyGroup = "pb-nats"

// Client talks to the Synadia control plane.
type Client struct {
	api  *syncp.APIClient
	opts pbtypes.SynadiaOptions
}

// New returns nil when the options are not set, which means NATS is self-operated.
func New(opts pbtypes.SynadiaOptions) *Client {
	if !opts.Enabled() {
		return nil
	}
	if opts.BaseURL == "" {
		opts.BaseURL = DefaultBaseURL
	}
	opts.BaseURL = strings.TrimRight(opts.BaseURL, "/")
	cfg := syncp.NewConfiguration()
	cfg.HTTPClient = &http.Client{Timeout: requestTimeout}
	return &Client{api: syncp.NewAPIClient(cfg), opts: opts}
}

func (c *Client) ctx(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, syncp.ContextServerVariables, map[string]string{"baseUrl": c.opts.BaseURL})
	return context.WithValue(ctx, syncp.ContextAccessToken, c.opts.APIToken)
}

// Check reports whether the API answers and the token can read the system.
func (c *Client) Check(ctx context.Context) error {
	_, _, err := c.api.SystemAPI.GetSystem(c.ctx(ctx), c.opts.SystemID).Execute()
	return apiError(err)
}

// CreateAccount creates an account. Synadia makes its key pair and keeps the seed.
func (c *Client) CreateAccount(ctx context.Context, name string) (id, publicKey string, err error) {
	resp, _, err := c.api.SystemAPI.CreateAccount(c.ctx(ctx), c.opts.SystemID).
		AccountCreateRequest(syncp.AccountCreateRequest{Name: name}).Execute()
	if err != nil {
		return "", "", apiError(err)
	}
	if resp == nil || resp.Id == "" || resp.AccountPublicKey == "" {
		return "", "", errUnreadable
	}
	return resp.Id, resp.AccountPublicKey, nil
}

// CreateSigningKey makes the key that pb-nats signs users with. Synadia generates
// it and returns the seed this once: it ignores a seed sent to it. The group has
// no scope, because pb-nats writes the permissions into each user.
func (c *Client) CreateSigningKey(ctx context.Context, accountID string) (groupID, seed string, err error) {
	resp, _, err := c.api.AccountAPI.CreateAccountSkGroup(c.ctx(ctx), accountID).
		SigningKeyGroupCreateRequest(syncp.SigningKeyGroupCreateRequest{
			// Unique, because a rotation makes the new group while the old one still exists.
			Name:         fmt.Sprintf("%s-%d", signingKeyGroup, time.Now().UnixNano()),
			Programmatic: true,
		}).
		Execute()
	if err != nil {
		return "", "", apiError(err)
	}
	if resp == nil || resp.Id == "" || resp.Seed == nil || *resp.Seed == "" {
		return "", "", errors.New("Synadia returned a signing key without its seed")
	}
	return resp.Id, *resp.Seed, nil
}

// SyncAccount makes Synadia match the account's state here. It sends only what
// differs, so it is safe to repeat.
//
// An inactive account has its signing key disabled, which disconnects every user.
// Enabling the key makes the same credentials work again. Revocations go first,
// so that a user revoked during a suspension is not let back in by the enable.
//
// Last, it deletes the groups that a rotation replaced, which cuts off everyone who
// still uses the old key.
func (c *Client) SyncAccount(ctx context.Context, accountID, groupID string, active bool, revocations map[string]int64) error {
	ctx = c.ctx(ctx)

	if active && len(revocations) > 0 {
		account, _, err := c.api.AccountAPI.GetAccount(ctx, accountID).Execute()
		if err != nil {
			return apiError(err)
		}
		if account == nil {
			return errUnreadable
		}
		// A JWT we cannot read counts as holding no revocations, so all are sent.
		var held jwt.RevocationList
		if claims, err := jwt.DecodeAccountClaims(account.Jwt); err == nil {
			held = claims.Revocations
		}
		for user, before := range revocations {
			if held[user] >= before {
				continue
			}
			_, _, err := c.api.AccountAPI.CreateOrUpdateNatsUserRevocation(ctx, accountID, user).
				NatsUserRevocationRequest(syncp.NatsUserRevocationRequest{Before: before}).Execute()
			if err != nil {
				return fmt.Errorf("revoke user %s: %w", utils.TruncateString(user, 20), apiError(err))
			}
		}
	}

	// Asked of the group itself, not the account JWT, which can lag a change.
	group, _, err := c.api.SigKeyGroupAPI.GetAccountSkGroup(ctx, groupID).Execute()
	if err != nil {
		return apiError(err)
	}
	if group == nil {
		return errUnreadable
	}
	disabled := !active
	if group.Disabled != disabled {
		if err := c.setGroupDisabled(ctx, groupID, disabled); err != nil {
			return err
		}
	}
	return c.deleteReplacedGroups(ctx, accountID, group)
}

func (c *Client) setGroupDisabled(ctx context.Context, groupID string, disabled bool) error {
	_, _, err := c.api.SigKeyGroupAPI.UpdateAccountSkGroup(ctx, groupID).
		SigningKeyGroupUpdateRequest(syncp.SigningKeyGroupUpdateRequest{Disabled: &disabled}).Execute()
	return apiError(err)
}

// deleteReplacedGroups deletes the key groups pb-nats made before the current one.
//
// Only older ones. A newer group belongs to a rotation whose save has not finished, and
// deleting it would leave the account without a key. If that save failed, nobody has the
// seed, and the next rotation makes the group an old one.
func (c *Client) deleteReplacedGroups(ctx context.Context, accountID string, current *syncp.SigningKeyGroupViewResponse) error {
	list, _, err := c.api.AccountAPI.ListAccountSkGroup(ctx, accountID).Execute()
	if err != nil {
		return apiError(err)
	}
	if list == nil {
		return errUnreadable
	}
	for _, group := range list.Items {
		if group.Id == current.Id || !group.Programmatic ||
			!strings.HasPrefix(group.Name, signingKeyGroup) || !group.Created.Before(current.Created) {
			continue
		}
		// Disabling is what cuts off the old key. Synadia refuses to delete an enabled group.
		if !group.Disabled {
			if err := c.setGroupDisabled(ctx, group.Id, true); err != nil && !isNotFound(err) {
				return fmt.Errorf("disable the replaced signing key: %w", err)
			}
		}
		_, err := c.api.SigKeyGroupAPI.DeleteAccountSkGroup(ctx, group.Id).Execute()
		if err := apiError(err); err != nil && !isNotFound(err) {
			return fmt.Errorf("delete the replaced signing key: %w", err)
		}
	}
	return nil
}

// ListUsers returns the JWT of every user that Synadia knows in the account, by public
// key. The users pb-nats signs are not among them until ImportUser has sent them.
func (c *Client) ListUsers(ctx context.Context, accountID string) (map[string]string, error) {
	list, _, err := c.api.AccountAPI.ListUsers(c.ctx(ctx), accountID).Execute()
	if err != nil {
		return nil, apiError(err)
	}
	if list == nil {
		return nil, errUnreadable
	}
	users := make(map[string]string, len(list.Items))
	for _, user := range list.Items {
		users[user.UserPublicKey] = user.Jwt
	}
	return users, nil
}

// ImportUser gives Synadia a user that pb-nats signed, with its secret key. The JWT names
// the account and signing key it belongs to. Synadia refuses a user without its seed.
func (c *Client) ImportUser(ctx context.Context, token, seed string) error {
	_, _, err := c.api.SystemAPI.ImportUser(c.ctx(ctx), c.opts.SystemID).
		SystemUserImportRequest(syncp.SystemUserImportRequest{Jwt: &token, Seed: &seed}).Execute()
	return apiError(err)
}

// DeleteAccount deletes the account AND its streams. An account that is already
// gone is not an error.
func (c *Client) DeleteAccount(ctx context.Context, accountID string) error {
	_, err := c.api.AccountAPI.DeleteAccount(c.ctx(ctx), accountID).Execute()
	if err := apiError(err); err != nil && !isNotFound(err) {
		return err
	}
	return nil
}

func isNotFound(err error) bool {
	var refused *Error
	return errors.As(err, &refused) && refused.Status == http.StatusNotFound
}

// Error is an answer from Synadia that was not a success.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string {
	return fmt.Sprintf("Synadia Cloud answered %d: %s", e.Status, e.Message)
}

// IsUnavailable reports whether to wait and try again rather than give up: no
// answer, a rate limit, a fault at Synadia, or a token it does not accept, which
// needs a new token and not a different request.
func IsUnavailable(err error) bool {
	if errors.Is(err, errNoAnswer) {
		return true
	}
	var e *Error
	return errors.As(err, &e) &&
		(e.Status == http.StatusUnauthorized || e.Status == http.StatusTooManyRequests || e.Status >= 500)
}

// IsUnclear reports whether a request that failed may still have been carried out.
func IsUnclear(err error) bool {
	var dial *net.OpError
	if errors.As(err, &dial) && dial.Op == "dial" {
		return false // never connected, so never sent
	}
	var e *Error
	return errors.Is(err, errNoAnswer) || errors.Is(err, errUnreadable) ||
		(errors.As(err, &e) && e.Status >= 500)
}

var (
	errNoAnswer   = errors.New("no answer from Synadia Cloud")
	errUnreadable = errors.New("Synadia Cloud accepted the request, but its answer could not be read")
)

// apiError adds the response body, where Synadia says what was wrong.
//
// Only for a refusal. The SDK returns the same error type when it cannot decode a
// successful response, and that body can hold a seed.
func apiError(err error) error {
	if err == nil {
		return nil
	}
	var apiErr *syncp.GenericOpenAPIError
	if !errors.As(err, &apiErr) || apiErr.Code() == 0 {
		return fmt.Errorf("%w: %w", errNoAnswer, err)
	}
	if apiErr.Code() < 300 {
		return errUnreadable
	}
	message := strings.TrimSpace(string(apiErr.Body()))
	if message == "" {
		message = http.StatusText(apiErr.Code())
	}
	return &Error{Status: apiErr.Code(), Message: utils.TruncateString(message, 300)}
}
