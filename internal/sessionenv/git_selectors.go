package sessionenv

// GitTransportSelectorPairs are the precedence pairs af's OWN in-container
// git consults for its SSH transport and askpass programs (#8002): git
// runs GIT_SSH_COMMAND before GIT_SSH and GIT_ASKPASS before SSH_ASKPASS.
// Two mechanisms read this one table so they cannot drift: the
// provisioning preamble (session/backend_docker_env.go's
// trustPathUnpinnedScript) and the agent-server's scoped git env
// (session/git/worktree_git.go's afGitScopedEnvironment). In both, a
// member the operator forwarded with a host value is the claim; a claimed
// pair drops its unclaimed members so no image value can outrank the
// claim, and a pair with no claim at all takes GitSelectorDefault's
// values.
var GitTransportSelectorPairs = [][2]string{
	{"GIT_SSH_COMMAND", "GIT_SSH"},
	{"GIT_ASKPASS", "SSH_ASKPASS"},
}

// GitSelectorDefault returns the value af pins for an unclaimed selector
// name — the same defaults the credential-mount boundary re-asserts after
// run_args: a working ssh for the transport, and a program that fails
// every call for the askpass slots (git then falls back to the tty prompt
// exactly as it does for an unset askpass, and no repository-supplied
// binary ever answers).
func GitSelectorDefault(name string) (string, bool) {
	switch name {
	case "GIT_SSH_COMMAND", "GIT_SSH":
		return "ssh", true
	case "GIT_ASKPASS", "SSH_ASKPASS":
		return "/bin/false", true
	}
	return "", false
}

// GitSelectorScopedName reports whether name is a transport/askpass
// selector af's own git scopes (the pair members) or tunes those
// selectors: GIT_SSH_VARIANT picks the argument grammar of whichever ssh
// program runs, so an image value under af's pinned ssh would pass the
// wrong flags to it — dropped unclaimed like the pair members.
func GitSelectorScopedName(name string) bool {
	if name == "GIT_SSH_VARIANT" {
		return true
	}
	for _, pair := range GitTransportSelectorPairs {
		if name == pair[0] || name == pair[1] {
			return true
		}
	}
	return false
}
