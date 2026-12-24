package crypto

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/crypto/bcrypt"
)

var (
	ErrTokenExpired = errors.New("token has expired")
	ErrTokenInvalid = errors.New("invalid token")
)

func truncatePassword(password string) string {
	bytes := []byte(password)
	if len(bytes) > 72 {
		bytes = bytes[:72]
	}
	if !utf8.Valid(bytes) {
		bytes = []byte(strings.ToValidUTF8(string(bytes), ""))
	}
	return string(bytes)
}

// HashPassword hashes a password with bcrypt after the same 72-byte UTF-8
// truncation the Python AuthService applies. The version prefix is "$2b$" to
// match passlib's output; Go's bcrypt verifies both 2a and 2b hashes.
func HashPassword(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(truncatePassword(password)), bcrypt.DefaultCost)
	if err != nil {
		return "", err
	}
	result := string(hash)
	if strings.HasPrefix(result, "$2a$") {
		result = "$2b$" + result[4:]
	}
	return result, nil
}

// VerifyPassword verifies a plaintext password against a stored bcrypt hash.
func VerifyPassword(plain, hashed string) bool {
	if hashed == "" {
		return false
	}
	if err := bcrypt.CompareHashAndPassword([]byte(hashed), []byte(truncatePassword(plain))); err != nil {
		return false
	}
	return true
}

// CreateAccessToken signs an HS256 JWT with a numeric `sub` claim (stored as a
// string, matching jose) and an expiry `exp`.
func CreateAccessToken(adminID int64, secretKey string, expireMinutes int) (string, error) {
	if expireMinutes <= 0 {
		expireMinutes = 1440
	}
	claims := jwt.MapClaims{
		"sub": strconv.FormatInt(adminID, 10),
		"exp": jwt.NewNumericDate(time.Now().Add(time.Duration(expireMinutes) * time.Minute)),
	}
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	return token.SignedString([]byte(secretKey))
}

// ParseAccessToken validates the token and returns the admin id from `sub`.
func ParseAccessToken(tokenStr, secretKey string) (int64, error) {
	if tokenStr == "" {
		return 0, ErrTokenInvalid
	}
	parsed, err := jwt.Parse(tokenStr, func(token *jwt.Token) (any, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("%w: unexpected signing method", ErrTokenInvalid)
		}
		if token.Method.Alg() != "HS256" {
			return nil, fmt.Errorf("%w: unexpected algorithm", ErrTokenInvalid)
		}
		return []byte(secretKey), nil
	}, jwt.WithValidMethods([]string{"HS256"}))
	if err != nil {
		if errors.Is(err, jwt.ErrTokenExpired) {
			return 0, ErrTokenExpired
		}
		return 0, ErrTokenInvalid
	}
	if !parsed.Valid {
		return 0, ErrTokenInvalid
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return 0, ErrTokenInvalid
	}
	sub, ok := claims["sub"].(string)
	if !ok || sub == "" {
		return 0, ErrTokenInvalid
	}
	adminID, err := strconv.ParseInt(sub, 10, 64)
	if err != nil {
		return 0, ErrTokenInvalid
	}
	return adminID, nil
}

// ComputeHMACSHA256Hex returns the lowercase hex HMAC-SHA256 of message.
func ComputeHMACSHA256Hex(secret, message string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}

// VerifyHMACSHA256Hex checks a hex signature in constant time.
func VerifyHMACSHA256Hex(secret, message, sig string) bool {
	expected := ComputeHMACSHA256Hex(secret, message)
	return hmac.Equal([]byte(sig), []byte(expected))
}
