package session

import (
	"context"
	"io"
	"strings"

	"github.com/sachiniyer/agent-factory/log"
)

// Push credentials at clone time for provision_cmd hook sandboxes (#5571):
// the one credential request that runs before its session's callback carrier
// exists. The provisioner asks the daemon through the spec's
// PushCredentialSource seam; the token crosses only the step's stdin into an
// exported variable a value-free helper reads — never argv, a file, logs, or
// the provision record — so nothing on the sandbox's disk holds it and
// revocation stays the daemon's alone.

// provisionCredential fills cloneCredential from the spec's
// PushCredentialSource — the daemon's answer to the ONE credential request
// that runs before its session's callback carrier exists (#5571). A refusal
// degrades to the unauthenticated clone the workspace has always run, never a
// provision failure; the reason goes to the daemon log.
func (w *sandboxWorkspace) provisionCredential() {
	if !w.spec.HookProvision || !w.spec.PushCredentials || w.spec.PushCredentialSource == nil {
		return
	}
	pass, err := w.spec.PushCredentialSource.PushCredentialForProvision(context.Background(), w.spec.CloneURL)
	if err != nil {
		log.WarningLog.Printf("session %q: the provision-time clone credential was refused (%v); the clone runs unauthenticated", w.spec.Title, err)
		return
	}
	w.cloneCredential = pass
}

// credentialedGitScript wraps a remote git script so its git invocations read
// the provision-time credential from their environment: the value crosses only
// this step's stdin into the exported variable the persisted (or -c-carried)
// helper expands — never argv, a file or the provision record. The variable
// and GIT_TERMINAL_PROMPT are exported as their own statements rather than
// prefixing the script — an assignment prefix only binds a simple command, so
// `VAR=0 if …` on a compound script is a syntax error. GIT_TERMINAL_PROMPT=0
// makes an unanswered request fail rather than block on a prompt nothing
// watches.
func (w *sandboxWorkspace) credentialedGitScript(script string) (string, io.Reader) {
	if w.cloneCredential == "" {
		return script, nil
	}
	return "export " + hookCloneCredentialVar + "=$(cat)\nexport GIT_TERMINAL_PROMPT=0\n" + script,
		strings.NewReader(w.cloneCredential)
}

// persistCredentialCommand is gitPersistCredentialCommand for the ordinary
// transports. A credentialed hook provision persists a helper reading its OWN
// provision credential's variable instead, so the restore-branch and seed
// fetches that run before the callback wiring authenticate the same way —
// until reconcilePushCredentials replaces it with the callback helper (or the
// variable's absence makes it inert when no licence remains). The persisted
// helper gets wirePushCredentials' empty reset for the same reason the -c
// flags do: an inherited store helper must never see the provision token.
func (w *sandboxWorkspace) persistCredentialCommand() string {
	if w.cloneCredential != "" {
		if key, _, ok := githubCredentialContext(w.spec.CloneURL); ok {
			ws := shellQuote(w.WorkspacePath())
			return "git -C " + ws + " config --local --add " + shellQuote(key) + " ''" +
				" && git -C " + ws + " config --local --add " + shellQuote(key) + " " +
				shellQuote(envTokenHelper("$"+hookCloneCredentialVar))
		}
	}
	return gitPersistCredentialCommand(w.spec.CloneURL, w.WorkspacePath())
}
