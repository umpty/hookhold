package web_test

import (
	"net/http"
	"testing"

	"github.com/umpty/hookhold/internal/assert"
)

func TestNoticesADamagedPassword(t *testing.T) {
	t.Parallel()

	for _, stored := range []string{"x", "argon2id-19456-2-1$!$!", "argon2id-19456-2-1$AAAA$!", "argon2id-19456-2-1$AAAA$AAAA"} {
		site := signedIn(t)
		assert.OK(t, site.SetPassword(t.Context(), stored))
		contains(t, site.post(t, "/login", passwordName, phrase), http.StatusInternalServerError, "That did not work")
	}
}
