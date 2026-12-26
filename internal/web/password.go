package web

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"sync"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

const (
	shortest     = 15
	longest      = 256
	distinct     = 5
	hashMemory   = 19 << 10
	hashTime     = 2
	hashLanes    = 1
	hashLength   = 32
	saltLength   = 16
	hashParts    = 3
	hashIdentity = "argon2id-19456-2-1"
)

// The reasons to refuse a password.
var (
	ErrShort  = errors.New("at least 15 characters")
	ErrLong   = errors.New("at most 256 characters")
	ErrCommon = errors.New("too easy to guess")
)

var errHash = errors.New("the stored password is damaged")

// CheckPassword tells whether a password is good enough.
func CheckPassword(password string) error {
	count := utf8.RuneCountInString(password)

	switch {
	case count < shortest:
		return ErrShort
	case count > longest:
		return ErrLong
	}

	lower := strings.ToLower(password)
	seen := map[rune]bool{}

	for _, letter := range lower {
		seen[letter] = true
	}

	for _, known := range common() {
		lower = strings.ReplaceAll(lower, known, "")
	}

	if len(seen) < distinct || strings.Trim(lower, "0123456789!?.-_ ") == "" {
		return ErrCommon
	}

	return nil
}

// common holds what long passwords are most often made of. A password of nothing else is refused. The longer ones come first.
func common() []string {
	return []string{
		"correcthorsebatterystaple", "correct horse battery staple", "correct-horse-battery-staple",
		"password", "passwort", "passw0rd", "wachtwoord", "contrasena", "motdepasse", "qwertyuiop",
		"asdfghjkl", "zxcvbnm", "qwerty", "azerty", "qwertz", "1q2w3e4r5t6y7u8i9o0p", "1qaz2wsx3edc4rfv5tgb", "1q2w3e4r", "1qaz2wsx",
		"abcdefghijklmnopqrstuvwxyz", "abcdefghijklmnop", "abcdefgh", "iloveyou", "letmein", "welcome", "administrator", "admin",
		"changeme", "secret", "hookhold", "webhook", "dragon", "monkey", "sunshine", "princess", "football", "baseball", "superman",
		"trustno1",
	}
}

// HashPassword returns what is stored instead of the password.
func HashPassword(password string) string {
	salt := make([]byte, saltLength)

	_, _ = rand.Read(salt)
	hash := argon2.IDKey([]byte(password), salt, hashTime, hashMemory, hashLanes, hashLength)

	return hashIdentity + "$" + base64.RawStdEncoding.EncodeToString(salt) + "$" + base64.RawStdEncoding.EncodeToString(hash)
}

func matches(stored, password string) (bool, error) {
	parts := strings.Split(stored, "$")
	if len(parts) != hashParts || parts[0] != hashIdentity {
		return false, errHash
	}

	salt, err := base64.RawStdEncoding.DecodeString(parts[1])
	if err != nil {
		return false, fmt.Errorf("%w: %w", errHash, err)
	}

	hash, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil || len(hash) != hashLength {
		return false, errHash
	}

	got := argon2.IDKey([]byte(password), salt, hashTime, hashMemory, hashLanes, hashLength)

	return subtle.ConstantTimeCompare(got, hash) == 1, nil
}

// signIn tells whether the password is right. The turn lets only one be checked at a time, because each takes much memory.
func (w *Web) signIn(ctx context.Context, turn *sync.Mutex, password string) (bool, error) {
	stored, err := w.store.Password(ctx)
	if err != nil || stored == "" || utf8.RuneCountInString(password) > longest {
		return false, err //nolint:wrapcheck // the storage says what it was doing
	}

	turn.Lock()
	defer turn.Unlock()

	return matches(stored, password)
}
