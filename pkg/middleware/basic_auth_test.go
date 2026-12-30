package middleware

import (
	"context"
	"os"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func TestBasicAuthVerificationCache(t *testing.T) {
	hash, err := bcrypt.GenerateFromPassword([]byte("pw"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	file := t.TempDir() + "/auth"
	if err := os.WriteFile(file, append([]byte("u:"), hash...), 0o600); err != nil {
		t.Fatal(err)
	}
	ba := &BasicAuth{File: file}
	if err := ba.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Twice each: the second call runs with a warm cache.
	for range 2 {
		if !ba.compareAuthValue("u", "pw") {
			t.Error("right password rejected")
		}
		if ba.compareAuthValue("u", "bad") || ba.compareAuthValue("x", "pw") {
			t.Error("wrong credentials accepted")
		}
	}
}
