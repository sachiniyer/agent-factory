package api

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/apiproto"
	"github.com/sachiniyer/agent-factory/daemon"
)

// A reparent refusal exits 2 however it arrives (#8899): the envelope's
// mail_refusal code under a sandbox credential (the scrub keeps it), the
// echoed refusal text a sandbox now reads, a lead in a local daemon's text,
// or a bad flag combination caught before the request. A transport failure
// stays 1.
func TestReparentExitCode(t *testing.T) {
	code := func(err error) int { return refusalExitCode(err, reparentRefusalLeads) }
	assert.Equal(t, 2, code(&apiclient.MailOutcomeError{Code: apiproto.ErrorCodeMailRefusal, Message: "the request was not accepted"}))
	assert.Equal(t, 2, code(fmt.Errorf("reparent: %w", &apiclient.MailOutcomeError{
		Code: apiproto.ErrorCodeMailRefusal, Message: daemon.ReparentMissLead + `: "typo" — no session answers to it here.`})))
	for _, lead := range reparentRefusalLeads {
		assert.Equal(t, 2, code(errors.New(lead+": x")), lead)
	}
	assert.Equal(t, 2, code(createUsage("pass exactly one of --to <parent> or --top")))
	assert.Equal(t, 1, code(errors.New("dial unix /x: connect: no such file or directory")))
}
