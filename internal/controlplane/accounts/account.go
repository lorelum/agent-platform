// Package accounts owns local platform accounts and credential validity.
package accounts

import (
	"fmt"
	"github.com/lorelum/agent-platform/internal/controlplane/support/apperr"
	"golang.org/x/crypto/bcrypt"
	"regexp"
)

type User struct {
	ID                 string `json:"id"`
	Username           string `json:"username"`
	Admin              bool   `json:"admin"`
	Enabled            bool   `json:"enabled"`
	MustChangePassword bool   `json:"mustChangePassword"`
	PasswordHash       string `json:"-"`
	Revision           int64  `json:"-"`
}

// PasswordIssue is returned only by create/reset, never by account reads.
type PasswordIssue struct {
	User              User   `json:"user"`
	TemporaryPassword string `json:"temporaryPassword"`
}

// Credential is retained only in the current process's opaque session store.
type Credential struct {
	UserID   string
	Revision int64
}

var usernamePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

func ValidateUsername(name string) error {
	if !usernamePattern.MatchString(name) {
		return fmt.Errorf("username must be 1-64 ASCII letters, digits, dot, underscore or hyphen, starting with a letter or digit: %w", apperr.ErrInvalid)
	}
	return nil
}
func hashPassword(password string, cost int) (string, error) {
	if len(password) < 12 || len(password) > 72 {
		return "", fmt.Errorf("password must be 12-72 bytes: %w", apperr.ErrInvalid)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), cost)
	if err != nil {
		return "", fmt.Errorf("hash password: %w", err)
	}
	return string(hash), nil
}
