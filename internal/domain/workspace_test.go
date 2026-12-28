package domain

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPersonalWorkspaceName(t *testing.T) {
	const email = "user@example.com"
	for _, tc := range []struct{ locale, name, want string }{
		{"en", " Alice ", "Alice's Workspace"},
		{"ru", " Алексей ", "Пространство — Алексей"},
		{"en", " ", "My Workspace"},
		{"ru", "", "Моё пространство"},
		{"en", " USER@example.com ", "My Workspace"},
		{"ru", "User@example.com", "Моё пространство"},
		{"en", strings.Repeat("Я", 101), strings.Repeat("Я", 100)},
		{"ru", strings.Repeat("Я", 101), "Пространство — " + strings.Repeat("Я", 85)},
	} {
		assert.Equal(t, tc.want, PersonalWorkspaceName(tc.name, email, tc.locale))
	}
}
