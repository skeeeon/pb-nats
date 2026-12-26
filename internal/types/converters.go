// Package types provides consolidated record-to-model converters for PocketBase records.
package types

import (
	"encoding/json"
	"time"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
)

// RecordToUserModel converts a PocketBase user record to a NatsUserRecord.
// Optional encryptionKey decrypts sensitive fields (private_key, seed).
func RecordToUserModel(record *core.Record, encryptionKey ...string) *NatsUserRecord {
	key := getEncryptionKey(encryptionKey)
	user := &NatsUserRecord{
		ID:           record.Id,
		NatsUsername: record.GetString("nats_username"),
		Description:  record.GetString("description"),
		PublicKey:    record.GetString("public_key"),
		PrivateKey:   decryptString(record, "private_key", key),
		Seed:         decryptString(record, "seed", key),
		AccountID:    record.GetString("account_id"),
		RoleID:       record.GetString("role_id"),
		JWT:          record.GetString("jwt"),
		CredsFile:    record.GetString("creds_file"),
		BearerToken:  record.GetBool("bearer_token"),
		DeviceKey:    record.GetBool("device_key"),
		Active:       record.GetBool("active"),
		Regenerate:   record.GetBool("regenerate"),
	}

	// jwt_expires_at is the documented per-user expiry, and it takes precedence
	// over DefaultJWTExpiry — but it never reached the generator, because this
	// converter did not read it. The generator's `user.JWTExpiresAt != nil` branch
	// could not fire, so setting a per-user date silently did nothing and the
	// deployment-wide default always won. The expiry test in the jwt package sets
	// the model field directly, one layer below the gap, so it kept passing.
	//
	// A zero date means "no expiry", not "expired at the epoch", so it has to stay
	// a nil pointer rather than a zero time.
	if expires := record.GetDateTime("jwt_expires_at"); !expires.IsZero() {
		expiresAt := expires.Time()
		user.JWTExpiresAt = &expiresAt
	}

	// Marshal per-user permission JSON fields
	marshalJSONField(record, "publish_permissions", &user.PublishPermissions)
	marshalJSONField(record, "subscribe_permissions", &user.SubscribePermissions)
	marshalJSONField(record, "publish_deny_permissions", &user.PublishDenyPermissions)
	marshalJSONField(record, "subscribe_deny_permissions", &user.SubscribeDenyPermissions)

	return user
}

// RecordToAccountModel converts a PocketBase account record to an AccountRecord.
// Optional encryptionKey decrypts sensitive fields (private_key, seed, signing_keys_private).
func RecordToAccountModel(record *core.Record, encryptionKey ...string) *AccountRecord {
	key := getEncryptionKey(encryptionKey)
	account := &AccountRecord{
		ID:                        record.Id,
		Name:                      record.GetString("name"),
		Description:               record.GetString("description"),
		PublicKey:                 record.GetString("public_key"),
		PrivateKey:                decryptString(record, "private_key", key),
		Seed:                      decryptString(record, "seed", key),
		JWT:                       record.GetString("jwt"),
		Active:                    record.GetBool("active"),
		SynadiaAccountID:          record.GetString("synadia_account_id"),
		SynadiaKeyGroupID:         record.GetString("synadia_key_group_id"),
		MaxConnections:            int64(record.GetInt("max_connections")),
		MaxSubscriptions:          int64(record.GetInt("max_subscriptions")),
		MaxData:                   int64(record.GetInt("max_data")),
		MaxPayload:                int64(record.GetInt("max_payload")),
		MaxJetStreamDiskStorage:   int64(record.GetInt("max_jetstream_disk_storage")),
		MaxJetStreamMemoryStorage: int64(record.GetInt("max_jetstream_memory_storage")),
	}

	// Revocation list (public: only user public keys + timestamps, no secrets)
	marshalJSONField(record, "revocations", &account.Revocations)

	// Parse signing keys from JSON fields (with decryption)
	account.SigningKeys, account.SigningKeysPrivate = decryptSigningKeys(record, key)

	// Fallback: if no signing_keys_private, try old scalar fields (pre-migration)
	if len(account.SigningKeysPrivate) == 0 {
		if pub, priv := signingKeyFromScalarFields(record); priv != nil {
			account.SigningKeys = []SigningKeyPublic{*pub}
			account.SigningKeysPrivate = []SigningKeyPrivate{*priv}
		}
	}

	return account
}

// RecordToOperatorModel converts a PocketBase operator record to a SystemOperatorRecord.
// Optional encryptionKey decrypts sensitive fields (private_key, seed, signing_keys_private).
func RecordToOperatorModel(record *core.Record, encryptionKey ...string) *SystemOperatorRecord {
	key := getEncryptionKey(encryptionKey)
	operator := &SystemOperatorRecord{
		ID:              record.Id,
		Name:            record.GetString("name"),
		PublicKey:       record.GetString("public_key"),
		PrivateKey:      decryptString(record, "private_key", key),
		Seed:            decryptString(record, "seed", key),
		JWT:             record.GetString("jwt"),
		SystemAccountID: record.GetString("system_account_id"),
		Created:         record.GetDateTime("created").Time(),
		Updated:         record.GetDateTime("updated").Time(),
	}

	// Parse signing keys from JSON fields (with decryption)
	operator.SigningKeys, operator.SigningKeysPrivate = decryptSigningKeys(record, key)

	// Fallback: if no signing_keys_private, try old scalar fields (pre-migration)
	if len(operator.SigningKeysPrivate) == 0 {
		if pub, priv := signingKeyFromScalarFields(record); priv != nil {
			operator.SigningKeys = []SigningKeyPublic{*pub}
			operator.SigningKeysPrivate = []SigningKeyPrivate{*priv}
		}
	}

	return operator
}

// RecordToRoleModel converts a PocketBase role record to a RoleRecord.
// Roles contain no sensitive fields, so no encryption handling is needed.
func RecordToRoleModel(record *core.Record) *RoleRecord {
	role := &RoleRecord{
		ID:               record.Id,
		Name:             record.GetString("name"),
		Description:      record.GetString("description"),
		IsDefault:        record.GetBool("is_default"),
		AllowResponse:    record.GetBool("allow_response"),
		AllowResponseMax: record.GetInt("allow_response_max"),
		AllowResponseTTL: record.GetInt("allow_response_ttl"),
		MaxSubscriptions: int64(record.GetInt("max_subscriptions")),
		MaxData:          int64(record.GetInt("max_data")),
		MaxPayload:       int64(record.GetInt("max_payload")),
		Created:          record.GetDateTime("created").Time(),
		Updated:          record.GetDateTime("updated").Time(),
	}

	// Marshal JSON fields from record.Get() which returns the actual data structure
	marshalJSONField(record, "publish_permissions", &role.PublishPermissions)
	marshalJSONField(record, "subscribe_permissions", &role.SubscribePermissions)
	marshalJSONField(record, "publish_deny_permissions", &role.PublishDenyPermissions)
	marshalJSONField(record, "subscribe_deny_permissions", &role.SubscribeDenyPermissions)

	return role
}

// RecordToExportModel converts a PocketBase export record to an AccountExportRecord.
// Exports contain no sensitive fields, so no encryption handling is needed.
func RecordToExportModel(record *core.Record) *AccountExportRecord {
	return &AccountExportRecord{
		ID:                   record.Id,
		AccountID:            record.GetString("account_id"),
		Name:                 record.GetString("name"),
		Subject:              record.GetString("subject"),
		Type:                 record.GetString("type"),
		TokenReq:             record.GetBool("token_req"),
		ResponseType:         record.GetString("response_type"),
		ResponseThreshold:    int64(record.GetInt("response_threshold")),
		AccountTokenPosition: record.GetInt("account_token_position"),
		Advertise:            record.GetBool("advertise"),
		AllowTrace:           record.GetBool("allow_trace"),
		Description:          record.GetString("description"),
		Created:              record.GetDateTime("created").Time(),
		Updated:              record.GetDateTime("updated").Time(),
		AllowedImporters:     ExportAllowedImporters(record),
		Revocations:          ExportRevocations(record),
	}
}

// ExportAllowedImporters reads an export record's allowed_importers. A JSON field
// reads back as types.JSONRaw, never as a []string, so it is decoded from its
// stored JSON rather than type-asserted.
func ExportAllowedImporters(record *core.Record) []string {
	var keys []string
	unmarshalJSONField(record, "allowed_importers", &keys)
	return keys
}

// ExportRevocations reads an export record's revocations, decoded from the stored
// JSON for the same reason.
func ExportRevocations(record *core.Record) map[string]int64 {
	var revs map[string]int64
	unmarshalJSONField(record, "revocations", &revs)
	return revs
}

// unmarshalJSONField decodes a JSON field into target, leaving target at its zero
// value when the field is absent, null or not the expected shape.
func unmarshalJSONField(record *core.Record, field string, target any) {
	var raw json.RawMessage
	marshalJSONField(record, field, &raw)
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, target)
	}
}

// RecordToImportModel converts a PocketBase import record to an AccountImportRecord.
// Imports contain no sensitive fields, so no encryption handling is needed.
func RecordToImportModel(record *core.Record) *AccountImportRecord {
	return &AccountImportRecord{
		ID:           record.Id,
		AccountID:    record.GetString("account_id"),
		Name:         record.GetString("name"),
		Subject:      record.GetString("subject"),
		Account:      record.GetString("account"),
		Token:        record.GetString("token"),
		LocalSubject: record.GetString("local_subject"),
		Type:         record.GetString("type"),
		Share:        record.GetBool("share"),
		AllowTrace:   record.GetBool("allow_trace"),
		Description:  record.GetString("description"),
		Created:      record.GetDateTime("created").Time(),
		Updated:      record.GetDateTime("updated").Time(),
	}
}

// signingKeyFromScalarFields builds signing key entries from old scalar fields (pre-migration fallback).
func signingKeyFromScalarFields(record *core.Record) (*SigningKeyPublic, *SigningKeyPrivate) {
	pubKey := record.GetString("signing_public_key")
	privKey := record.GetString("signing_private_key")
	seed := record.GetString("signing_seed")

	if pubKey == "" || seed == "" {
		return nil, nil
	}

	now := time.Now()
	return &SigningKeyPublic{
		PublicKey: pubKey,
		CreatedAt: now,
	}, &SigningKeyPrivate{
		PublicKey:  pubKey,
		PrivateKey: privKey,
		Seed:       seed,
		CreatedAt:  now,
	}
}

// RecordSigningPublicKeys extracts the set of public signing keys from a record's
// signing_keys field. Works on accounts and operators, and on a record's Original()
// snapshot, which is how callers detect that a key was removed by an update.
// Public signing keys are never encrypted.
func RecordSigningPublicKeys(record *core.Record) map[string]bool {
	keys := map[string]bool{}
	val := record.Get("signing_keys")
	if val == nil {
		return keys
	}
	bytes, err := json.Marshal(val)
	if err != nil {
		return keys
	}
	var parsed []SigningKeyPublic
	if err := json.Unmarshal(bytes, &parsed); err != nil {
		return keys
	}
	for _, k := range parsed {
		if k.PublicKey != "" {
			keys[k.PublicKey] = true
		}
	}
	return keys
}

// marshalJSONField extracts a JSON field from a PocketBase record and marshals it.
func marshalJSONField(record *core.Record, field string, target *json.RawMessage) {
	if val := record.Get(field); val != nil {
		if bytes, err := json.Marshal(val); err == nil {
			*target = bytes
		}
	}
}
