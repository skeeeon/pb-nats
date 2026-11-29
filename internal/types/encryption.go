package types

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"ganigeorgiev.com/pocketbase/pocketbase/core"
	"ganigeorgiev.com/pocketbase/pocketbase/tools/security"
)

const encryptedPrefix = "enc::"

// EncryptField encrypts a plaintext string value using AES-256-GCM.
// Returns the encrypted value with an "enc::" prefix.
// Passes through empty strings without encrypting.
// If key is empty, returns plaintext unchanged.
func EncryptField(plaintext, key string) (string, error) {
	if key == "" || plaintext == "" {
		return plaintext, nil
	}

	encrypted, err := security.Encrypt([]byte(plaintext), key)
	if err != nil {
		return "", fmt.Errorf("failed to encrypt field: %w", err)
	}

	return encryptedPrefix + encrypted, nil
}

// DecryptField decrypts a stored value if it has the "enc::" prefix.
// Returns plaintext as-is if no prefix (backward compatibility).
// If key is empty, returns the stored value unchanged.
func DecryptField(stored, key string) (string, error) {
	if key == "" || stored == "" || !strings.HasPrefix(stored, encryptedPrefix) {
		return stored, nil
	}

	ciphertext := strings.TrimPrefix(stored, encryptedPrefix)
	decrypted, err := security.Decrypt(ciphertext, key)
	if err != nil {
		return "", fmt.Errorf("failed to decrypt field: %w", err)
	}

	return string(decrypted), nil
}

// EncryptAndSet encrypts a value and sets it on the record.
// If key is empty, sets the plaintext value directly.
func EncryptAndSet(record *core.Record, field, value, key string) error {
	encrypted, err := EncryptField(value, key)
	if err != nil {
		return fmt.Errorf("failed to encrypt %s: %w", field, err)
	}
	record.Set(field, encrypted)
	return nil
}

// EncryptJSONAndSet encrypts a JSON blob as a single string and sets it on the record.
// If key is empty, sets the raw JSON directly.
//
// Note: when encryption is enabled, the JSON field stores an "enc::"-prefixed string
// instead of a JSON array. Readers must handle both shapes (see decryptSigningKeys).
func EncryptJSONAndSet(record *core.Record, field string, jsonData json.RawMessage, key string) error {
	if key == "" {
		record.Set(field, jsonData)
		return nil
	}

	encrypted, err := EncryptField(string(jsonData), key)
	if err != nil {
		return fmt.Errorf("failed to encrypt %s: %w", field, err)
	}
	record.Set(field, encrypted)
	return nil
}

// decryptString reads a string field from a record and decrypts it if needed.
// A decryption failure (e.g. wrong encryption key) returns an empty string so
// downstream required-field validation fails with a clear message, instead of
// passing ciphertext into cryptographic operations.
func decryptString(record *core.Record, field, key string) string {
	val := record.GetString(field)
	if key == "" || val == "" {
		return val
	}
	decrypted, err := DecryptField(val, key)
	if err != nil {
		log.Printf("pb-nats: failed to decrypt field %q on record %s (wrong encryption key?): %v", field, record.Id, err)
		return ""
	}
	return decrypted
}

// decryptSigningKeys reads and decrypts the signing_keys_private field from a record.
// Returns the decrypted public and private signing key arrays.
func decryptSigningKeys(record *core.Record, key string) ([]SigningKeyPublic, []SigningKeyPrivate) {
	var pub []SigningKeyPublic
	var priv []SigningKeyPrivate

	// Every failure below leaves a key list empty, and an empty private list is
	// fatal (see below). Each failure is logged, so the logs show the cause and
	// not only the symptom.
	fail := func(field string, err error) {
		log.Printf("pb-nats: failed to read %s on record %s (wrong encryption key?): %v", field, record.Id, err)
	}

	// Public signing keys are never encrypted
	if val := record.Get("signing_keys"); val != nil {
		if bytes, err := json.Marshal(val); err != nil {
			fail("signing_keys", err)
		} else if err := json.Unmarshal(bytes, &pub); err != nil {
			fail("signing_keys", err)
		}
	}

	// Private signing keys may be encrypted as a single string blob.
	//
	// The shape is decided by the *stored JSON*, not by the Go type. A JSON field
	// always reads back as types.JSONRaw — never a Go string, even for the value
	// EncryptJSONAndSet just wrote — so type-switching on `string` here matched
	// nothing and every encrypted deployment silently parsed zero signing keys.
	// That is fatal rather than cosmetic: the operator's key list drives
	// LatestSigningKey, so account JWT generation and the publisher both fail.
	//
	// Unmarshalling into a string is the discriminator that works for both: a blob
	// written by EncryptJSONAndSet is a JSON string, an unencrypted key list is a
	// JSON array.
	if val := record.Get("signing_keys_private"); val != nil {
		raw, err := json.Marshal(val)
		if err != nil {
			fail("signing_keys_private", err)
			return pub, priv
		}
		var blob string
		if err := json.Unmarshal(raw, &blob); err == nil {
			// JSON string: an "enc::" blob, or plaintext JSON that was stored
			// as a string. DecryptField passes unprefixed values through, so
			// a blob read with no key configured fails in the Unmarshal.
			decrypted, err := DecryptField(blob, key)
			if err != nil {
				fail("signing_keys_private", err)
			} else if decrypted != "" {
				if err := json.Unmarshal([]byte(decrypted), &priv); err != nil {
					fail("signing_keys_private", err)
				}
			}
		} else if err := json.Unmarshal(raw, &priv); err != nil {
			// JSON array: unencrypted key list.
			fail("signing_keys_private", err)
		}
	}

	return pub, priv
}

// getEncryptionKey extracts the encryption key from a variadic parameter.
func getEncryptionKey(keys []string) string {
	if len(keys) > 0 {
		return keys[0]
	}
	return ""
}
