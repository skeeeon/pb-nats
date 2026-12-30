# Changelog

## v0.9.0

### Fixed: a role too large to sign is refused, and no longer ignored

A user JWT had to fit a 5,000-character column. When a role edit made it larger, the role saved, the re-sign of each user failed with only a log line, and the users kept their old JWT. **A grant removed in the same edit went on working**, on new connections too. A new user on such a role was created with no credentials.

- **A save that takes a role's JWT over 4,096 bytes is refused** with a 400 that gives the size and the limit (`ErrRoleTooLarge`). That is about 75 subjects of 30 characters. Use wildcards. A role that is already larger can be saved unchanged or made smaller, but cannot grow.
- **A role that no JWT can be signed from is refused** (`ErrRoleInvalid`), for example when a permission field is not a list.
- **`nats_users.jwt` and `creds_file` are widened** at start, to 60,000 and 62,000 characters, so a user's own permissions fit on top of the role's. If your application imports its own schema for `nats_users`, set the same sizes there, or the import narrows them again.

**On upgrade:** search your log for `Must be no more than 5000 character(s)`. If it is there, save that role again after the upgrade, so its users get the permissions it shows.

## v0.8.0

### Added: `nats handover`, the way out of a hosted install

Synadia Cloud has the accounts of a hosted install, but not their users. `nats handover` imports every active user there, with its secret key. Their credentials keep working, and pb-nats is no longer needed.

- It asks before it sends the keys (`--yes` skips that), and changes nothing in the database. Running it again skips the users that are already there.
- A user with `device_key` cannot be handed over: Synadia requires the secret key.
- If you use a custom user collection name, set the new `CommandOptions.UserCollectionName`.

## v0.7.0

### Added: `rotate_keys` on hosted accounts

With Synadia Cloud, `rotate_keys` was refused with `ErrNotSupportedHosted`. It now replaces the account's signing key, as on your own servers: every credential in the account stops working, and active users get new ones. Use it when a signing key may have leaked.

- The new key is made first. If Synadia does not answer, the save fails and nothing changes.
- The old key is disabled and deleted at Synadia after the save. If Synadia goes away in between, that waits in the queue, and the old key works until then.
- `add_signing_key` and `remove_signing_key` are still refused.

## v0.6.1

### Fixed: seeds and private keys are hidden on installs of any age

Start-up now marks every seed and private key column hidden on `nats_system_operator`, accounts and users.

- **Accounts and users created before April 2026** (before v0.1.0) kept those columns readable. pb-nats hid them only when it created the collection. If your application opened a list or view rule on accounts or users, whoever that rule admits could read the keys.
- **The operator's `private_key` and `seed`** were never hidden, on any install. Its API rules are locked, so only an application that opened one exposed them.

**If either applies to you, treat those keys as leaked and replace them.** An application that hides these fields in its own schema is not affected. Superusers still see the values.

## v0.6.0

### Added: Synadia Cloud as the NATS backend

Set `Options.Synadia` (a system ID and an API token) and pb-nats creates accounts at Synadia Cloud instead of running its own operator over `$SYS`. Users, roles, credentials and device-held keys use the same code in both. See "Hosted NATS" in the README. This replaces pb-synadia.

- **Without the setting nothing changes**, except three new text fields: `synadia_account_id` and `synadia_key_group_id` on accounts (hidden, and refused in a write), and `synadia_account_id` on the publish queue. A host that defines `nats_accounts` in its own schema should add the first two there too.
- **An install cannot switch backends.** pb-nats refuses to start when the stored accounts belong to the other one.
- **Hosted does not support** account exports and imports, signing key changes, or `nats export`. Each is refused with `ErrNotSupportedHosted`.
- **`CommandOptions.Synadia`** must match `Options.Synadia`.

## v0.5.4

### Changed: nats-server 2.15.4

The first release with post-quantum keys and signed delete tombstones, so `TestASuspendedAccountStaysOffTheServer` now covers the v0.5.2 re-issue path: the server refuses an account reactivated in the same second as its delete, and pb-nats re-issues it. A consumer gets 2.15.4 as its minimum version.

## v0.5.3

### Changed: NATS libraries updated

nats-server 2.15.3, nats.go 1.56.0, nkeys 0.5.1 and jwt 2.9.1. A consumer gets these as its minimum versions. pb-nats still makes only Ed25519 keys. nkeys 0.5 and jwt 2.9 can make post-quantum (ML-DSA) keys, but pb-nats does not use them yet. The `go` line is now `1.27.0`, which jwt 2.9 requires.

## v0.5.2

### Fixed: an account the server refuses as superseded is re-issued

From its post-quantum release on (2.15.4, not yet released), nats-server keeps an account delete as a signed tombstone. It refuses any account JWT issued at or before that tombstone, and any JWT older than the one it already holds. Both replies end "it must be re-issued". A JWT's issue time is in whole seconds, so an account reactivated in the same second as its delete was refused forever. Every retry and every boot reconcile resent the stored JWT, which left the account active in the database and missing from NATS. The queue now saves such an account unchanged, so a fresh JWT is signed and sent on the next attempt. A database restored from a backup gets the same refusal, and the same fix.

### Fixed: stopping the publisher waits for a queue run in progress

The terminate hook closes the database right after it stops the publisher. A queue run still in progress then read a closed database and panicked the process. `Stop` now returns only after the queue goroutine and any run the debounce timer started have finished. `TestASuspendedAccountStaysOffTheServer` hit this about one run in three.

## v0.5.1

### Fixed: a signing key that cannot be read is logged

A wrong `EncryptionKey`, or none, cannot decrypt `signing_keys_private`. The list stayed empty and the failure was discarded, so account JWT generation and the publisher failed with nothing in the logs that pointed at the key. Each decrypt or parse failure in the signing key fields is now logged with the field and the record id. What the reader returns is unchanged.

## v0.5.0

### Added: device-held keys

A user created with `device_key: true` holds its own key pair. The device sends only its public key, as `nk -gen user -pubout` prints it, and pb-nats signs a JWT for it. pb-nats never stores the seed, the private key or a `creds_file` for that user, so a stolen database holds no working credential for it. See "Device-Held Keys" in the README.

- **A new bool field, `device_key`, and a partial unique index on `public_key`,** both added to existing users collections on boot. A host that defines `nats_users` in its own schema should add both there too. The index is named `idx_<collection>_public_key`.
- **One guard in the JWT generator covers every path.** A device-key row with no key, or that is inactive, gets no JWT, and that is not an error. So a row waiting for its device can be edited, deactivated and reactivated, and role edits and signing-key changes reissue an enrolled row.
- **`revoke` on a device-key row** revokes the key and empties `public_key` and `jwt`. The device enrolls a new key, and the revoked one is refused.
- **Typed errors,** exported from the root package, for each refused write.

### Changed (breaking): `public_key` on a platform-held key changes only through `revoke`

Before, a REST update could overwrite `public_key` on any user. `revoke` then revoked the overwritten key, not the one in the client's hands. Such a write is now refused with `ErrPublicKeyImmutable`. A create that sets `public_key` without its `seed` is refused with `ErrPublicKeyWithoutSeed`: before, it skipped key generation and left a user with no JWT, ever.


## v0.4.1

### Fixed: a change inside a suspended account no longer puts it back on the server

Setting an account `active: false` removes it from the NATS server. But every user, export and revocation change in that account queued an upsert without checking `active`, and the queue published it, so the suspended account came straight back. A pending delete was also overwritten by a later upsert, because the queue keeps one row per account. In a multi-tenant host, any member of a suspended tenant could undo the suspension by rotating their own credentials.

- **The queue now decides from the account's state when it processes it.** An active account is published. An inactive one is removed, which is a no-op if the server does not hold it. `PublishAccount` refuses an inactive account outright.
- **Startup reconciliation queues inactive accounts too**, so an account that reached the server this way is removed on the first boot after upgrading.
- **The first end-to-end test**: `TestASuspendedAccountStaysOffTheServer` boots pb-nats, starts a nats-server on the config `nats export` writes, and reads the server's resolver directory. It fails on the previous code with exactly this bug.

## v0.3.3

### Added: pb-nats signs activation tokens for exports it grants

An export can now name the accounts that may import it, in a new JSON field `allowed_importers` (a list of account public keys). For a `token_req` export, pb-nats signs the activation token itself. It does this when it builds the JWT of a listed account that imports the export, so nobody signs or pastes a token by hand.

- **The grant is on the export,** which is the NATS model: the exporting account decides who may import. An account that adds its own import of a private export that does not list it gets no token, and nats-server refuses the import.
- **A token is signed only for an exporter in the same database,** and only when the import has no token of its own. A pasted token is left as it is, so an import from an account outside this operator works as before.
- **The token is signed with the exporter's identity key,** not a signing key, so `rotate_keys` does not invalidate the tokens an account has granted. It is scoped to the export's subject and does not expire.
- **Changing an export's list republishes every listed account that imports it,** so each one gains or loses its token.
- **Removing a key revokes it on the export.** pb-nats writes the key and the time into a second new JSON field, `revocations`, and nats-server refuses that importer's earlier tokens. Republishing the importer is not enough on its own, because a leaf node keeps the importer JWT it preloaded. Putting a key back clears its entry.

Both fields are added to existing exports collections on boot. A host that defines `nats_account_exports` in its own schema should add them there too.

## v0.3.2

### Changed: mimetype moves off a version its author retracted

An indirect dependency bump and nothing else: `gabriel-vasile/mimetype` v1.4.15 to v1.4.16, in the library and the examples module. v1.4.15 was retracted by its author for spending quadratic time on specially crafted CDF files (GHSA-jjmc-jx7j-hp68). pb-nats inherits it through PocketBase and imports it nowhere, so nothing in its behaviour changes.

## v0.3.1

### Added: a leaf node listener and a JetStream domain in `nats export`

`nats export` has two new flags. Each has a matching `CommandOptions` field, so a host can set its own default:

| Flag | `CommandOptions` field | Writes |
|---|---|---|
| `--leafnode-port` | `DefaultLeafnodePort` | `leafnodes { port: N }` |
| `--jetstream-domain` | `DefaultJetstreamDomain` | `domain: NAME` inside `jetstream { }` |

Both are off by default, so a host that sets neither gets the same `nats.conf` as before.

A hub needs both before edge servers can join it as leaf nodes. Without the listener a leaf has nothing to connect to. Without the domain a leaf with its own JetStream domain cannot reach the hub's JetStream, because it addresses it as `$JS.<domain>.API`.

## v0.3.0

### Breaking: an empty permission list now grants nothing

Before this release, when a role and a user together had no publish subjects, pb-nats signed the user JWT with `DefaultPublishPermissions` (`>`). When they had no subscribe subjects, it used `DefaultSubscribePermissions` (`>`, `_INBOX.>`). So a role saved with blank lists produced users that could publish and subscribe to everything in their account, for example any device command subject or any KV bucket. The account boundary still held, so other tenants were not exposed.

Setting the options to an empty list did not turn this off, for two reasons:

- `Setup` replaced an empty option with the `>` defaults.
- nats-server treats an empty allow list in a user JWT as **no restriction**. A JWT with an empty list was therefore just as open.

Now, if the role and the user together grant no subjects in a direction, the JWT gets `deny: [">"]` for that direction. nats-server rejects every publish or subscribe in that direction. Publish and subscribe are handled separately. A role with only `subscribe_permissions` gives a subscribe-only user. `allow_response` still works under the deny, so a role with subscribe permissions, no publish permissions and `allow_response: true` is a reply-only service. `_INBOX.>` is not added for you. A role that makes requests must list it.

The `sys` user in the system account is unchanged. It still falls back to `$SYS.>` and `>`, because it is pb-nats' own connection.

**API removals.** These are removed so that code which configured the old fallback fails to compile instead of silently changing behaviour:

- `Options.DefaultPublishPermissions`
- `Options.DefaultSubscribePermissions`
- the package variables `pbnats.DefaultPublishPermissions` and `pbnats.DefaultSubscribePermissions`

If you set them, decide what each affected role should grant and write that into the role (see below).

`pbnats.Version` now reports `0.3.0`. It said `1.3.0`, which matched no release.

### Fixed: role fields missing on older deployments were silently dropped

Two releases added fields to `nats_roles` without a migration:

- **August 2025**: `max_subscriptions` replaced `max_connections`.
- **January 2026**: `publish_deny_permissions`, `subscribe_deny_permissions`, `allow_response`, `allow_response_max` and `allow_response_ttl` were added.

pb-nats only adds role fields when it first creates the collection. PocketBase discards writes to fields a collection does not declare, and it does not report an error. So on a deployment created before either change, writes to these fields appeared to succeed but stored nothing:

- A role's deny lists never reached any JWT.
- `allow_response` always read `false`.

A consumer that defines `nats_roles` in its own schema without these fields had the same problem.

pb-nats now adds any missing role field at startup, and leaves existing fields and their data untouched. Fresh installs and upgrades use the same field list, so a role field added later reaches existing deployments too.

**After upgrading, re-enter what was lost.** pb-nats can add the missing fields, but it cannot recover values that were never stored. If an operator set deny lists or `allow_response` on an affected deployment, those values are gone and must be set again. Saving the role reissues its users' JWTs. Because of the change above, a responder role with no publish permissions needs `allow_response: true` to answer requests.

### Upgrade notes

**1. Upgrade.** Starting the new version changes nothing right away. It does not modify any role or user, and it does not reissue any JWT, so every user keeps the credentials they have. A user gets a JWT under the new rules on the next event that reissues it: a role edit, a user edit, `regenerate`, `revoke`, or reactivation. You can do the steps below before or after upgrading. Do them before the next round of edits.

**2. Find the roles this affects.** A role is affected when its `publish_permissions` or `subscribe_permissions` is empty. Its users lose that direction, except a user whose own list for that direction is not empty, because a per-user list fills an empty role. The usual way to check is to open `nats_roles` in the PocketBase admin UI and look for blank permission lists. Most deployments have only a few roles.

If you have too many roles to scan by eye, this query lists the affected active users. Run it against a copy of `pb_data/data.db` rather than the live file. It is SQLite; adjust the table names if you renamed the collections.

```sql
-- Active users whose next JWT will deny all publishing and/or all subscribing.
-- Empty means NULL, '', 'null' or '[]': every form pb-nats parses as "no subjects".
SELECT u.id, u.nats_username, u.account_id, r.name AS role, r.is_default,
       pub.n = 0 AS loses_publish,
       sub.n = 0 AS loses_subscribe
FROM nats_users u
JOIN nats_roles r ON r.id = u.role_id
JOIN (SELECT u2.id,
             COALESCE(json_array_length(NULLIF(r2.publish_permissions, '')), 0)
           + COALESCE(json_array_length(NULLIF(u2.publish_permissions, '')), 0) AS n
      FROM nats_users u2 JOIN nats_roles r2 ON r2.id = u2.role_id) pub ON pub.id = u.id
JOIN (SELECT u2.id,
             COALESCE(json_array_length(NULLIF(r2.subscribe_permissions, '')), 0)
           + COALESCE(json_array_length(NULLIF(u2.subscribe_permissions, '')), 0) AS n
      FROM nats_users u2 JOIN nats_roles r2 ON r2.id = u2.role_id) sub ON sub.id = u.id
WHERE u.active = 1
  AND u.nats_username != 'sys'   -- the system user keeps full access
  AND (pub.n = 0 OR sub.n = 0);
```

**3. Decide what each affected role should grant, and write it into the role.**

- If the role really needed full access, set `publish_permissions: [">"]` and `subscribe_permissions: [">", "_INBOX.>"]`. Behaviour is then unchanged, and the grant is visible on the role.
- Otherwise, list the subjects the role needs, or leave the list empty to grant nothing.

Saving a role reissues the JWTs of its active users. On the new version, those JWTs follow the new rules.

**4. Revoke where the old grant must stop now.** A JWT minted before the upgrade still carries `>`. NATS keeps accepting it until it expires or its key is revoked, and with `DefaultJWTExpiry: 0` it never expires. A reissue does **not** invalidate it, because `regenerate` keeps the same key pair. For a user who should not have had full access, set `{"revoke": true}`. This rotates the key pair, revokes the old key on the account, and issues new credentials, which must then be redistributed to the client.

**5. Check the result against the server, not just the role.** Connect with an affected user's new credentials. Confirm that a subject outside its grant is rejected with a permissions violation, and that a subject inside its grant still works. A test that only checks the denial also passes against a broken connection.
