package db

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

const secretKeyBytes = 32

// Sealer encrypts and decrypts secret parameter values with AES-256-GCM bound to a purpose string.
type Sealer struct {
	aead cipher.AEAD
}

// OpenSealer loads a 32-byte key from keyFile, creating it with mode 0600 on first use.
func OpenSealer(keyFile string) (*Sealer, error) {
	if keyFile == "" {
		return NewEphemeralSealer(), nil
	}
	if err := os.MkdirAll(filepath.Dir(keyFile), 0o755); err != nil {
		return nil, fmt.Errorf("secrets key dir: %w", err)
	}
	key, err := os.ReadFile(keyFile)
	if errors.Is(err, fs.ErrNotExist) {
		key = make([]byte, secretKeyBytes)
		if _, err := rand.Read(key); err != nil {
			return nil, err
		}
		if err := os.WriteFile(keyFile, key, 0o600); err != nil {
			return nil, fmt.Errorf("secrets key: %w", err)
		}
	} else if err != nil {
		return nil, fmt.Errorf("secrets key: %w", err)
	}
	if len(key) != secretKeyBytes {
		return nil, fmt.Errorf("secrets key %s must hold %d bytes", keyFile, secretKeyBytes)
	}
	return newSealerFromKey(key)
}

// NewEphemeralSealer constructs a Sealer backed by a random in-memory key.
func NewEphemeralSealer() *Sealer {
	key := make([]byte, secretKeyBytes)
	if _, err := rand.Read(key); err != nil {
		panic(err)
	}
	s, err := newSealerFromKey(key)
	if err != nil {
		panic(err)
	}
	return s
}

func newSealerFromKey(key []byte) (*Sealer, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Sealer{aead: aead}, nil
}

// Seal encrypts plaintext under purpose as associated data and returns URL-safe base64 ciphertext.
func (s *Sealer) Seal(purpose, plaintext string) (string, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	out := s.aead.Seal(nonce, nonce, []byte(plaintext), []byte(purpose))
	return base64.RawURLEncoding.EncodeToString(out), nil
}

// Open decrypts ciphertext sealed for the same purpose.
func (s *Sealer) Open(purpose, ciphertext string) (string, error) {
	raw, err := base64.RawURLEncoding.DecodeString(ciphertext)
	if err != nil {
		return "", err
	}
	size := s.aead.NonceSize()
	if len(raw) < size {
		return "", errors.New("ciphertext too short")
	}
	plain, err := s.aead.Open(nil, raw[:size], raw[size:], []byte(purpose))
	if err != nil {
		return "", errors.New("secret does not verify")
	}
	return string(plain), nil
}

// PutSlotSecrets upserts sealed secret values and deletes cleared keys for slotID in one transaction.
func (d *DB) PutSlotSecrets(ctx context.Context, slotID string, sealed map[string]string, clear []string, at time.Time) error {
	if len(sealed) == 0 && len(clear) == 0 {
		return nil
	}
	if at.IsZero() {
		at = time.Now()
	}
	ts := stamp(at)
	return d.tx(ctx, func(exec execFn) error {
		for _, key := range clear {
			if err := exec(`DELETE FROM slot_secrets WHERE slot_id = ? AND name = ?`, slotID, key); err != nil {
				return err
			}
		}
		for key, ct := range sealed {
			if err := exec(`INSERT INTO slot_secrets (slot_id, name, ciphertext, updated_at) VALUES (?, ?, ?, ?)
				ON CONFLICT(slot_id, name) DO UPDATE SET ciphertext = excluded.ciphertext, updated_at = excluded.updated_at`,
				slotID, key, ct, ts); err != nil {
				return err
			}
		}
		return nil
	})
}

// SlotSecretKeys returns the sorted secret parameter names stored for slotID.
func (d *DB) SlotSecretKeys(ctx context.Context, slotID string) ([]string, error) {
	return d.strings(ctx, `SELECT name FROM slot_secrets WHERE slot_id = ? ORDER BY name`, slotID)
}

// SlotSecrets returns the sealed ciphertext map keyed by parameter name for slotID.
func (d *DB) SlotSecrets(ctx context.Context, slotID string) (map[string]string, error) {
	return d.stringMap(ctx, `SELECT name, ciphertext FROM slot_secrets WHERE slot_id = ? ORDER BY name`, slotID)
}
