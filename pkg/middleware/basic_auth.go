package middleware

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"

	"golang.org/x/crypto/bcrypt"
)

func init() {
	RegisterYAML(TypeBasicAuth, PhaseAuthenticate, func() *BasicAuth { return &BasicAuth{} })
}

const basicAuthRowDelimiter = "\n"

type BasicAuth struct {
	File string `yaml:"file"`

	encodedAuthRows []string
	// verified maps a user to the SHA-256 of the last password that passed
	// bcrypt, so that bcrypt does not run on every request. It holds at most one
	// entry per user, and a config reload builds a new, empty one.
	verified sync.Map // map[string][32]byte
	logger   *slog.Logger
}

func (ba *BasicAuth) Init(ctx context.Context) error {
	ba.logger = LoggerFromContext(ctx)
	data, err := os.ReadFile(ba.File)
	if err != nil {
		return fmt.Errorf("failed to open file with basic auth credentials: %w", err)
	}

	ba.encodedAuthRows = strings.Split(string(data), basicAuthRowDelimiter)

	return nil
}

func (ba *BasicAuth) Exec(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, passwd, ok := r.BasicAuth()
		if !ok {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		if authorized := ba.compareAuthValue(user, passwd); !authorized {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func (ba *BasicAuth) Close() error { return nil }

func (ba *BasicAuth) compareAuthValue(user string, passwd string) bool {
	sum := sha256.Sum256([]byte(passwd))
	if v, ok := ba.verified.Load(user); ok {
		cached := v.([32]byte)
		if subtle.ConstantTimeCompare(cached[:], sum[:]) == 1 {
			return true
		}
	}

	for _, authRow := range ba.encodedAuthRows {
		authRowSplit := strings.Split(authRow, ":")
		if len(authRowSplit) != 2 {
			continue
		}

		rowUser := authRowSplit[0]
		rowPasswdHash := authRowSplit[1]
		if subtle.ConstantTimeCompare([]byte(user), []byte(rowUser)) == 1 && bcrypt.CompareHashAndPassword([]byte(rowPasswdHash), []byte(passwd)) == nil {
			ba.verified.Store(user, sum)
			return true
		}
	}

	return false
}
