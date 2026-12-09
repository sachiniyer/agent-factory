package mail

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateAddress(t *testing.T) {
	// A sendable `to`: a group, or a concrete deliverable recipient.
	valid := []string{
		"worker",
		"my session title",   // spaces are fine in titles
		"feature/branch-123", // punctuation too
		"séssion-♞",          // unicode titles are legal in af
		"root",
		"human",
		"@dispatched",
		"@idle",
		"@program:claude",
		"@program:devin-2_x",
	}
	for _, a := range valid {
		assert.NoError(t, ValidateAddress(a), "to %q", a)
	}

	invalid := []string{
		"",
		"   ",
		"two\nlines",
		"ctrl\tchar", // control characters are forbidden in titles
		"ctrl\x00char",
		"@bogus",
		"@program:",
		"@program:bad name",
		"@idle extra",
		"task:",
		"task:bad.id",
		"task:../escape",
		// Sender-only concrete addresses can never be a `to`: nothing reads
		// their mail.
		"task:abc123",
		"daemon",
	}
	for _, a := range invalid {
		assert.ErrorIs(t, ValidateAddress(a), ErrInvalidAddress, "to %q must be refused", a)
	}
}

func TestValidateConcreteAddress(t *testing.T) {
	// Senders: all five concrete forms, including the sender-only ones.
	for _, a := range []string{"worker", "root", "human", "task:abc123", "daemon", "my session"} {
		assert.NoError(t, ValidateConcreteAddress(a), "sender %q", a)
	}
	// Groups are never concrete; malformed addresses refuse.
	for _, a := range []string{"@idle", "@dispatched", "@program:claude", "", "  ", "a\nb", "task:"} {
		assert.ErrorIs(t, ValidateConcreteAddress(a), ErrInvalidAddress, "sender %q must be refused", a)
	}
}

func TestValidateRecipient(t *testing.T) {
	// Stored recipients: session titles plus the two reserved deliverable
	// names. task:<id> and daemon are sender-only — mail stored to them
	// could never be handled.
	for _, a := range []string{"worker", "root", "human", "my session"} {
		assert.NoError(t, ValidateRecipient(a), "recipient %q", a)
	}
	for _, a := range []string{"task:abc", "daemon", "@idle", "@dispatched", "@program:claude", "", "  ", "a\nb"} {
		assert.ErrorIs(t, ValidateRecipient(a), ErrInvalidAddress, "recipient %q must be refused", a)
	}
}

func TestIsGroup(t *testing.T) {
	assert.True(t, IsGroup("@idle"))
	assert.True(t, IsGroup("@program:claude"))
	assert.False(t, IsGroup("worker"))
	assert.False(t, IsGroup("task:abc"))
	assert.False(t, IsGroup("daemon"))
}
