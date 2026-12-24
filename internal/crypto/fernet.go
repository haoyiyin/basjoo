// Package crypto provides Fernet-compatible symmetric encryption, password
// hashing and JWT helpers matching the Python backend.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/crypto/pbkdf2"
)

// EncryptionMarker prefixes encrypted values stored in the database.
const EncryptionMarker = "enc:"

var (
	ErrInvalidToken          = errors.New("invalid fernet token")
	ErrInvalidPadding        = errors.New("invalid PKCS7 padding")
	ErrInvalidKey            = errors.New("invalid encryption key")
	ErrEncryptionUnavailable = errors.New("encryption key unavailable")
)

const fernetVersion byte = 0x80

// Encryptor encrypts/decrypts values using the Fernet token format.
type Encryptor struct {
	signingKey    []byte
	encryptionKey []byte
}

func newEncryptorFromRawKey(rawKey string) (*Encryptor, error) {
	if rawKey == "" {
		return nil, ErrInvalidKey
	}

	keyBytes := []byte(rawKey)
	if len(rawKey) == 44 {
		if decoded, err := base64.URLEncoding.DecodeString(rawKey); err == nil && len(decoded) == 32 {
			keyBytes = decoded
		} else {
			keyBytes = deriveKey(rawKey)
		}
	} else {
		keyBytes = deriveKey(rawKey)
	}

	if len(keyBytes) != 32 {
		return nil, ErrInvalidKey
	}
	return &Encryptor{
		signingKey:    append([]byte(nil), keyBytes[:16]...),
		encryptionKey: append([]byte(nil), keyBytes[16:]...),
	}, nil
}

func deriveKey(password string) []byte {
	digest := sha256.Sum256([]byte(password))
	salt := digest[:16]
	return pbkdf2.Key([]byte(password), salt, 100000, 32, sha256.New)
}

// NewEncryptorFromConfig resolves a key from key or keyFile (generating and
// persisting one when needed). It returns nil when no encryption is available.
func NewEncryptorFromConfig(key, keyFile string) *Encryptor {
	resolved := strings.TrimSpace(key)
	if resolved == "" {
		resolved = loadKeyFromFile(keyFile)
	}
	if resolved == "" {
		if keyFile == "" {
			return nil
		}
		generated, err := GenerateFernetKey()
		if err != nil {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(keyFile), 0o755); err != nil {
			return nil
		}
		if err := os.WriteFile(keyFile, []byte(generated), 0o600); err != nil {
			return nil
		}
		if err := os.Chmod(keyFile, 0o600); err != nil {
			return nil
		}
		resolved = generated
	}
	enc, err := newEncryptorFromRawKey(resolved)
	if err != nil {
		return nil
	}
	return enc
}

func loadKeyFromFile(keyFile string) string {
	if keyFile == "" {
		return ""
	}
	data, err := os.ReadFile(keyFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// GenerateFernetKey returns a fresh 32-byte URL-safe base64 key (44 chars).
func GenerateFernetKey() (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return base64.URLEncoding.EncodeToString(buf), nil
}

// NewEncryptor builds an encryptor directly from a raw key/password.
func NewEncryptor(key string) (*Encryptor, error) {
	return newEncryptorFromRawKey(key)
}

// Encrypt encrypts plaintext and prefixes it with "enc:". Empty strings and
// already-encrypted values are returned unchanged. A nil Encryptor returns the
// plaintext unchanged (matching the Python plaintext fallback).
func (e *Encryptor) Encrypt(plaintext string) string {
	if plaintext == "" {
		return plaintext
	}
	if strings.HasPrefix(plaintext, EncryptionMarker) {
		return plaintext
	}
	if e == nil {
		return plaintext
	}

	iv := make([]byte, aes.BlockSize)
	if _, err := rand.Read(iv); err != nil {
		return plaintext
	}
	block, err := aes.NewCipher(e.encryptionKey)
	if err != nil {
		return plaintext
	}
	padded := pkcs7Pad([]byte(plaintext), aes.BlockSize)
	ciphertext := make([]byte, len(padded))
	cipher.NewCBCEncrypter(block, iv).CryptBlocks(ciphertext, padded)

	header := make([]byte, 1+8+len(iv)+len(ciphertext))
	header[0] = fernetVersion
	binary.BigEndian.PutUint64(header[1:9], uint64(time.Now().Unix()))
	copy(header[9:9+len(iv)], iv)
	copy(header[9+len(iv):], ciphertext)

	mac := hmac.New(sha256.New, e.signingKey)
	mac.Write(header)
	token := append(header, mac.Sum(nil)...)
	return EncryptionMarker + base64.URLEncoding.EncodeToString(token)
}

// Decrypt decrypts an "enc:"-prefixed value. Values without the marker are
// returned unchanged.
func (e *Encryptor) Decrypt(ciphertext string) (string, error) {
	if ciphertext == "" {
		return ciphertext, nil
	}
	if !strings.HasPrefix(ciphertext, EncryptionMarker) {
		return ciphertext, nil
	}
	payload := ciphertext[len(EncryptionMarker):]
	if e == nil {
		return payload, nil
	}

	token, err := base64.URLEncoding.DecodeString(payload)
	if err != nil {
		// Tolerate unpadded tokens as well.
		token, err = base64.RawURLEncoding.DecodeString(payload)
		if err != nil {
			return "", ErrInvalidToken
		}
	}
	// version(1) + timestamp(8) + iv(16) + at least one AES block(16) + hmac(32)
	if len(token) < 1+8+16+16+32 {
		return "", ErrInvalidToken
	}
	body := token[:len(token)-32]
	signature := token[len(token)-32:]

	mac := hmac.New(sha256.New, e.signingKey)
	mac.Write(body)
	expected := mac.Sum(nil)
	if !hmac.Equal(signature, expected) {
		return "", ErrInvalidToken
	}
	if body[0] != fernetVersion {
		return "", ErrInvalidToken
	}

	iv := body[9:25]
	encrypted := body[25:]
	if len(encrypted) == 0 || len(encrypted)%aes.BlockSize != 0 {
		return "", ErrInvalidToken
	}
	block, err := aes.NewCipher(e.encryptionKey)
	if err != nil {
		return "", ErrInvalidToken
	}
	plaintext := make([]byte, len(encrypted))
	cipher.NewCBCDecrypter(block, iv).CryptBlocks(plaintext, encrypted)
	unpadded, err := pkcs7Unpad(plaintext, aes.BlockSize)
	if err != nil {
		return "", err
	}
	return string(unpadded), nil
}

// IsEncrypted reports whether value carries the encryption marker.
func IsEncrypted(value string) bool {
	return strings.HasPrefix(value, EncryptionMarker)
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padding := blockSize - (len(data) % blockSize)
	out := make([]byte, len(data)+padding)
	copy(out, data)
	for i := len(data); i < len(out); i++ {
		out[i] = byte(padding)
	}
	return out
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, ErrInvalidPadding
	}
	padding := int(data[len(data)-1])
	if padding < 1 || padding > blockSize || padding > len(data) {
		return nil, ErrInvalidPadding
	}
	for _, b := range data[len(data)-padding:] {
		if int(b) != padding {
			return nil, ErrInvalidPadding
		}
	}
	return data[:len(data)-padding], nil
}

// MaskAPIKey hides the middle of a key for API responses. Keys shorter than 8
// characters are not masked (empty string is returned, matching Python None).
func MaskAPIKey(key string) string {
	if len(key) < 8 {
		return ""
	}
	return fmt.Sprintf("%s***%s", key[:3], key[len(key)-4:])
}
