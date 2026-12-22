package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/pushcred"
)

// The configured token source for lent push credentials (#8655).
//
// Every credential this daemon lends a sandbox — the provision-time clone (and
// the restore, re-provision and seed-adopt fetches that ride it), and the
// `git push` and `gh` the live session asks for over its callback — gets its
// token from pushTokenFor, and nowhere else. It resolves the session's own
// project config AT THE REQUEST, so setting, rotating, changing or removing a
// source reaches the very next request without a restart:
//
//   - a source resolves (hook_credentials.push_token_file or
//     push_token_command, the project's winning whole over the global one):
//     ONLY that source is read. Any failure to read it refuses the request with
//     a text naming the setting and the reason; the daemon's own login is never
//     consulted, so a token it cached earlier can't be served either.
//   - no source resolves: the daemon box's own login, exactly as before.
//   - the project config can't be resolved (or the row names no checkout):
//     the daemon's login is lent only while NO layer af can see names a source
//     (config.PushTokenSourceConfiguredAnywhere); otherwise the request is
//     refused, because the narrow source the operator named may be this
//     session's.
//
// The source is resolved again after the read, and an answer is given only if
// it is still the source that was read: a request racing a config edit is
// refused rather than answered with what the edit replaced.
//
// It applies to every placement that lends push credentials — a provision_cmd
// hook sandbox, a listed host, the sandbox.ssh target — because the operator
// who names a narrow source for a project reasonably expects every sandbox of
// that project to carry only it.

// pushTokenSourceRead reads a configured source. A var so a test can count or
// fail reads without a file or a command.
var pushTokenSourceRead = pushcred.ReadToken

// pushConfiguredAnywhere answers config.PushTokenSourceConfiguredAnywhere; a
// var so a test can place a source without a registry.
var pushConfiguredAnywhere = config.PushTokenSourceConfiguredAnywhere

const (
	refusePushSourceUnresolved = "push credentials are withheld: a push token source (hook_credentials.push_token_file or push_token_command) is configured on the daemon box, and af could not read this session's project config to learn which source applies; it never falls back to the daemon's own GitHub login. `af doctor` in the project says why its config does not load"
	refusePushSourceChanged    = "push credentials are withheld: the project's push token source changed while this request was being answered; try again"
	refusePushSourceFmt        = "push credentials are withheld: %s could not be used (%s); the operator fixes it on the daemon box (`af doctor` shows the source), and af never falls back to the daemon's own GitHub login"
)

// tokenSourceRefusal is a sandbox refusal that is also an ErrTokenSource, so
// the provisioner can tell "the operator's named source failed" — which fails
// the provision — from the refusals that degrade it to an unauthenticated
// clone. Its text is the registered refusal's, unchanged.
type tokenSourceRefusal struct{ refusal error }

func (e tokenSourceRefusal) Error() string { return e.refusal.Error() }
func (e tokenSourceRefusal) Unwrap() []error {
	return []error{e.refusal, pushcred.ErrTokenSource}
}

func refuseTokenSource(text string) error {
	return tokenSourceRefusal{refusal: sandboxRefusal(text)}
}

// configuredPushSource is the source a project resolves to; zero when none.
type configuredPushSource struct {
	src pushcred.TokenSource
	set bool
}

func (c configuredPushSource) same(o configuredPushSource) bool {
	return c.set == o.set && c.src == o.src
}

// pushSourceFor resolves which source a request for the project at root uses.
// err is the refusal for a project that can't be resolved while a source is
// configured somewhere.
func (m *Manager) pushSourceFor(ctx context.Context, owner, root string) (configuredPushSource, error) {
	var resolved *config.ResolvedConfig
	var resolveErr error
	if strings.TrimSpace(root) == "" {
		resolveErr = errors.New("the session row names no checkout")
	} else {
		resolved, _, resolveErr = resolvePushProjectConfig(ctx, root)
	}
	if resolveErr != nil || resolved == nil {
		if pushConfiguredAnywhere(ctx, m.Config()) {
			m.info().Printf("push credential: withheld from session %s: a push token source is configured and its project config could not be resolved: %v", owner, resolveErr)
			return configuredPushSource{}, refuseTokenSource(refusePushSourceUnresolved)
		}
		return configuredPushSource{}, nil
	}
	setting, value, ok := resolved.HookCredentials.PushTokenSource()
	if !ok {
		return configuredPushSource{}, nil
	}
	src := pushcred.TokenSource{Setting: setting}
	if setting == config.PushTokenFileSetting {
		src.File = value
	} else {
		src.Command = value
	}
	return configuredPushSource{src: src, set: true}, nil
}

// pushTokenFor is the ONE place a lent push token comes from; see the file
// comment for the rules.
func (m *Manager) pushTokenFor(ctx context.Context, owner, root string, origin pushcred.Origin) (string, error) {
	source, err := m.pushSourceFor(ctx, owner, root)
	if err != nil {
		return "", err
	}
	var token string
	if source.set {
		token, err = pushTokenSourceRead(ctx, source.src)
		if err != nil {
			var tse *pushcred.TokenSourceError
			if errors.As(err, &tse) {
				m.info().Printf("push credential: withheld from session %s: %s: %s (%s)", owner, tse.Setting, tse.Reason, tse.Detail)
				return "", refuseTokenSource(fmt.Sprintf(refusePushSourceFmt, tse.Setting, tse.Reason))
			}
			// Not a classified failure: still a refusal of the named source,
			// with no text from the error (it might carry anything).
			m.info().Printf("push credential: withheld from session %s: %s could not be read", owner, source.src.Setting)
			return "", refuseTokenSource(fmt.Sprintf(refusePushSourceFmt, source.src.Setting, pushcred.ReasonFileUnreadable))
		}
	} else {
		token, err = m.pushCreds.token(ctx, origin)
		if errors.Is(err, pushcred.ErrNoLogin) {
			return "", sandboxRefusal(refusePushNoLogin)
		}
		if err != nil {
			return "", err
		}
	}
	again, err := m.pushSourceFor(ctx, owner, root)
	if err != nil {
		return "", err
	}
	if !again.same(source) {
		m.info().Printf("push credential: withheld from session %s: its project's push token source changed during the request", owner)
		return "", refuseTokenSource(refusePushSourceChanged)
	}
	return token, nil
}
