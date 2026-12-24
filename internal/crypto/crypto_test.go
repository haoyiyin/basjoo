package crypto

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestFernetRoundTripAndCompatibility(t *testing.T) {
	key, err := GenerateFernetKey()
	if err != nil {
		t.Fatal(err)
	}
	if len(key) != 44 {
		t.Fatalf("key length = %d", len(key))
	}
	decoded, err := base64.URLEncoding.DecodeString(key)
	if err != nil || len(decoded) != 32 {
		t.Fatalf("bad key: %v len=%d", err, len(decoded))
	}
	enc := NewEncryptorFromConfig(key, "")
	if enc == nil {
		t.Fatal("nil encryptor")
	}
	for _, plain := range []string{"", "hello", "密钥测试", strings.Repeat("x", 100)} {
		cipher := enc.Encrypt(plain)
		if plain == "" && cipher != "" {
			t.Fatalf("empty encrypted to %q", cipher)
		}
		if plain != "" {
			if !strings.HasPrefix(cipher, "enc:") {
				t.Fatalf("missing marker: %q", cipher)
			}
			if enc.Encrypt(cipher) != cipher {
				t.Fatal("encrypt not idempotent")
			}
		}
		got, err := enc.Decrypt(cipher)
		if err != nil || got != plain {
			t.Fatalf("roundtrip %q: got %q err %v", plain, got, err)
		}
	}
	plain := enc.Encrypt("secret")
	// Plaintext without marker is returned unchanged.
	if got, err := enc.Decrypt("plain-text"); err != nil || got != "plain-text" {
		t.Fatalf("plain decrypt: %q %v", got, err)
	}
	// Tampering is rejected by HMAC constant-time check.
	payload, _ := base64.URLEncoding.DecodeString(strings.TrimPrefix(plain, "enc:"))
	payload[len(payload)-1] ^= 0xff
	tampered := "enc:" + base64.URLEncoding.EncodeToString(payload)
	if _, err := enc.Decrypt(tampered); !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("tamper error = %v", err)
	}
}

func TestFernetTokenLayoutAndPasswordDerivation(t *testing.T) {
	// A 44-char key uses its decoded bytes directly.
	raw := make([]byte, 32)
	for i := range raw {
		raw[i] = byte(i)
	}
	key := base64.URLEncoding.EncodeToString(raw)
	enc, err := NewEncryptor(key)
	if err != nil {
		t.Fatal(err)
	}
	if string(enc.signingKey) != string(raw[:16]) || string(enc.encryptionKey) != string(raw[16:]) {
		t.Fatal("key split does not match Fernet signing/encryption halves")
	}
	cipher := enc.Encrypt("payload")
	token, err := base64.URLEncoding.DecodeString(strings.TrimPrefix(cipher, EncryptionMarker))
	if err != nil {
		t.Fatal(err)
	}
	if token[0] != 0x80 {
		t.Fatalf("version = %#x", token[0])
	}
	if len(token) != 1+8+16+16+32 {
		t.Fatalf("token length = %d", len(token))
	}
	ts := int64(0)
	for _, b := range token[1:9] {
		ts = ts<<8 | int64(b)
	}
	if delta := time.Now().Unix() - ts; delta < -5 || delta > 5 {
		t.Fatalf("timestamp off by %d", delta)
	}

	// Non-fernet password derives via PBKDF2-HMAC-SHA256 with salt=sha256(key)[:16].
	passwordEnc, err := NewEncryptor("my-password")
	if err != nil {
		t.Fatal(err)
	}
	if string(passwordEnc.signingKey) == "" || string(passwordEnc.encryptionKey) == string(raw[16:]) {
		t.Fatal("password derivation failed")
	}
	// Deterministic across instances.
	passwordEnc2, _ := NewEncryptor("my-password")
	if string(passwordEnc.signingKey) != string(passwordEnc2.signingKey) ||
		string(passwordEnc.encryptionKey) != string(passwordEnc2.encryptionKey) {
		t.Fatal("password derivation not deterministic")
	}
	got, err := passwordEnc.Decrypt(passwordEnc.Encrypt("pw"))
	if err != nil || got != "pw" {
		t.Fatalf("password roundtrip: %q %v", got, err)
	}
}

func TestFernetConfigFileBootstrap(t *testing.T) {
	dir := t.TempDir()
	keyFile := filepath.Join(dir, ".encryption_key")
	enc := NewEncryptorFromConfig("", keyFile)
	if enc == nil {
		t.Fatal("expected key file to be generated")
	}
	info, err := os.Stat(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %o", info.Mode().Perm())
	}
	// Reload uses the same key.
	enc2 := NewEncryptorFromConfig("", keyFile)
	got, err := enc2.Decrypt(enc.Encrypt("persist"))
	if err != nil || got != "persist" {
		t.Fatalf("reload decrypt: %q %v", got, err)
	}
	// Unwritable/no key returns nil and falls back to plaintext.
	var nilEnc *Encryptor
	if nilEnc.Encrypt("x") != "x" {
		t.Fatal("nil encryptor should return plaintext")
	}
}

func TestMaskAPIKey(t *testing.T) {
	if got := MaskAPIKey("sk-1234567890abcdef"); got != "sk-***cdef" {
		t.Fatalf("mask = %q", got)
	}
	if MaskAPIKey("short") != "" || MaskAPIKey("") != "" {
		t.Fatal("short keys should mask to empty")
	}
}

func TestPasswordHashing(t *testing.T) {
	hash, err := HashPassword("testpassword123")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hash, "$2b$") {
		t.Fatalf("hash prefix = %q", hash[:4])
	}
	// Go's bcrypt verifies the 2b hash produced here (and Python passlib's).
	if !VerifyPassword("testpassword123", hash) {
		t.Fatal("verify failed")
	}
	if VerifyPassword("wrong", hash) {
		t.Fatal("wrong password accepted")
	}
	// 72-byte truncation matches Python.
	long := strings.Repeat("a", 100)
	longHash, err := HashPassword(long)
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword(long, longHash) || !VerifyPassword(strings.Repeat("a", 72), longHash) {
		t.Fatal("72-byte truncation failed")
	}
	// Unicode password.
	unicodeHash, err := HashPassword("密码测试123")
	if err != nil {
		t.Fatal(err)
	}
	if !VerifyPassword("密码测试123", unicodeHash) {
		t.Fatal("unicode verify failed")
	}
}

func TestJWTAndHMAC(t *testing.T) {
	secret := "jwt-secret"
	token, err := CreateAccessToken(42, secret, 10)
	if err != nil {
		t.Fatal(err)
	}
	adminID, err := ParseAccessToken(token, secret)
	if err != nil || adminID != 42 {
		t.Fatalf("parse = %d, %v", adminID, err)
	}
	if _, err := ParseAccessToken(token, "other-secret"); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("wrong secret error = %v", err)
	}
	if _, err := ParseAccessToken("not-a-token", secret); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("malformed error = %v", err)
	}

	expiredClaims := jwt.MapClaims{
		"sub": "7",
		"exp": jwt.NewNumericDate(time.Now().Add(-time.Hour)),
	}
	expired := jwt.NewWithClaims(jwt.SigningMethodHS256, expiredClaims)
	expiredStr, _ := expired.SignedString([]byte(secret))
	if _, err := ParseAccessToken(expiredStr, secret); !errors.Is(err, ErrTokenExpired) {
		t.Fatalf("expired error = %v", err)
	}

	sig := ComputeHMACSHA256Hex(secret, "message")
	if len(sig) != 64 {
		t.Fatalf("sig length = %d", len(sig))
	}
	if !VerifyHMACSHA256Hex(secret, "message", sig) {
		t.Fatal("valid HMAC rejected")
	}
	if VerifyHMACSHA256Hex(secret, "message", strings.Repeat("0", 64)) {
		t.Fatal("invalid HMAC accepted")
	}
}
