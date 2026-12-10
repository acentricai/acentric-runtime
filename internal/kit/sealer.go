package kit

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
)

const sealVersionV1 byte = 1

// Sealer provides authenticated encryption at rest for sensitive runtime values.
type Sealer interface {
	Seal(plaintext []byte) ([]byte, error)
	Open(ciphertext []byte) ([]byte, error)
}

// SealedSecretRecord stores one sealed secret or environment variable at rest.
type SealedSecretRecord struct {
	Name        string
	SealedValue []byte
	UpdatedAt   int64
}

// AESGCMSealer encrypts values with AES-256-GCM using a fresh 12-byte random nonce per call.
// Wire format: [1-byte version=1][12-byte nonce][ciphertext || 16-byte GCM tag].
type AESGCMSealer struct {
	aead cipher.AEAD
}

// NewAESGCMSealer constructs a Sealer from a 32-byte (256-bit) master key.
func NewAESGCMSealer(key []byte) (*AESGCMSealer, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("sealer key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("init aes cipher: %w", err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("init gcm: %w", err)
	}
	return &AESGCMSealer{aead: aead}, nil
}

// Seal encrypts plaintext with a fresh random nonce and authenticates the envelope version.
func (s *AESGCMSealer) Seal(plaintext []byte) ([]byte, error) {
	nonceSize := s.aead.NonceSize()
	out := make([]byte, 1+nonceSize, 1+nonceSize+len(plaintext)+s.aead.Overhead())
	out[0] = sealVersionV1
	if _, err := io.ReadFull(rand.Reader, out[1:1+nonceSize]); err != nil {
		return nil, fmt.Errorf("generate nonce: %w", err)
	}
	out = s.aead.Seal(out, out[1:1+nonceSize], plaintext, out[:1])
	return out, nil
}

var errAuthFailed = errors.New("ciphertext authentication failed")

// Open verifies authenticity and decrypts a sealed payload.
func (s *AESGCMSealer) Open(ciphertext []byte) ([]byte, error) {
	nonceSize := s.aead.NonceSize()
	if len(ciphertext) < 1+nonceSize+s.aead.Overhead() {
		return nil, errors.New("ciphertext too short")
	}
	if ciphertext[0] != sealVersionV1 {
		return nil, fmt.Errorf("unsupported seal version %d", ciphertext[0])
	}
	nonce := ciphertext[1 : 1+nonceSize]
	sealed := ciphertext[1+nonceSize:]
	plaintext, err := s.aead.Open(nil, nonce, sealed, ciphertext[:1])
	if err != nil {
		return nil, errAuthFailed
	}
	return plaintext, nil
}

// MultiKeySealer encrypts new values with the current key while transparently
// decrypting legacy ciphertexts sealed under any rotated old keys ([SRV-027]).
type MultiKeySealer struct {
	current *AESGCMSealer
	old     []*AESGCMSealer
}

// NewMultiKeySealer constructs a Sealer with currentKey for Seal/Open and optional oldKeys for Open fallback.
func NewMultiKeySealer(currentKey []byte, oldKeys ...[]byte) (*MultiKeySealer, error) {
	cur, err := NewAESGCMSealer(currentKey)
	if err != nil {
		return nil, fmt.Errorf("current sealer key: %w", err)
	}
	olds := make([]*AESGCMSealer, 0, len(oldKeys))
	for i, k := range oldKeys {
		s, err := NewAESGCMSealer(k)
		if err != nil {
			return nil, fmt.Errorf("old sealer key[%d]: %w", i, err)
		}
		olds = append(olds, s)
	}
	return &MultiKeySealer{current: cur, old: olds}, nil
}

func (m *MultiKeySealer) Seal(plaintext []byte) ([]byte, error) {
	return m.current.Seal(plaintext)
}

func (m *MultiKeySealer) Open(ciphertext []byte) ([]byte, error) {
	pt, err := m.current.Open(ciphertext)
	if err == nil {
		return pt, nil
	}
	// Fail fast on structural errors (truncated payload, unsupported version) without retrying old keys.
	if !errors.Is(err, errAuthFailed) {
		return nil, err
	}
	for _, s := range m.old {
		if pt, err := s.Open(ciphertext); err == nil {
			return pt, nil
		}
	}
	return nil, errAuthFailed
}

// NoKeySealer is what a server started without ACENTRIC_SECRET_KEY seals with: nothing. It keeps
// no secret, and refuses each as unavailable ([SRV-012]).
type NoKeySealer struct{}

func (NoKeySealer) Seal([]byte) ([]byte, error) { return nil, ErrNoSecretKey }
func (NoKeySealer) Open([]byte) ([]byte, error) { return nil, ErrNoSecretKey }
