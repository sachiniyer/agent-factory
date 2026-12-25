package doctor

import (
	"fmt"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/daemon"
)

// Per-host readiness (#5571 W2.3). For each host of the operator's global
// `hosts` list, doctor asks the DAEMON to probe it (daemon.CheckHost) — the same
// probe a create runs, which also refreshes the readiness cache the pickers
// read. Doctor does not dial the host itself: the daemon owns the ssh posture
// and the cache.
//
// Silent when no host is listed, so a local-only box sees no new output. An
// unreachable host or an unanswerable daemon is a WARN that says so, never a
// pass: "could not check" is not "ready".

// checkListedHosts reports each listed host's probe result.
func checkListedHosts(ctx *scanContext, report *Report, cfg *config.Config, health daemon.HealthStatus) {
	reportHookCredentialOptIn(report, cfg)
	reportPushTokenSources(report, cfg)
	if cfg == nil || len(cfg.Hosts) == 0 {
		return
	}
	if health.PingErr != nil {
		report.Warn(sectionRemote, "hosts", fmt.Sprintf("%d listed host(s) were not probed: the daemon is not answering (%v)", len(cfg.Hosts), health.PingErr),
			"start the daemon (run `af`, or `af daemon install` to keep it supervised), then rerun `af doctor`", false)
		report.markIncomplete("hosts")
		return
	}
	probe := ctx.opts.checkHosts
	if probe == nil {
		probe = daemon.CheckHost
	}
	resp, err := probe(daemon.CheckHostRequest{})
	if err != nil {
		report.Warn(sectionRemote, "hosts", fmt.Sprintf("listed hosts were not probed: %v", err),
			"if the daemon predates host checks, run `af daemon restart`, then rerun `af doctor`", false)
		report.markIncomplete("hosts")
		return
	}
	for _, h := range resp.Hosts {
		name := "host " + h.Name
		switch {
		case !h.Probed:
			// Another probe held the host's guard, so this run established nothing.
			// That is unknown, never a pass or a bare note, and a cached block is
			// surfaced rather than hidden behind it.
			report.Warn(sectionRemote, name, "unknown: a probe was already running, so this run did not check it"+cachedHostState(h.Readiness),
				"rerun `af doctor` once the running check finishes", false)
			report.markIncomplete("hosts")
		case !h.Reachable:
			detail := "could not be probed"
			if h.Error != "" {
				detail += ": " + h.Error
			}
			report.Warn(sectionRemote, name, detail,
				fmt.Sprintf("check that `ssh` to %q works non-interactively (keys, host-key trust, network), then rerun `af doctor`", h.Name), false)
			report.markIncomplete("hosts")
		case len(h.Problems) > 0:
			report.Warn(sectionRemote, name, "cannot run a session: "+strings.Join(h.Problems, "; "),
				"install what is missing on the host, then rerun `af doctor`", true)
		case !h.Complete:
			report.Warn(sectionRemote, name, "unknown: the host answered but not with a recognisable git, tmux and gh report"+cachedHostState(h.Readiness),
				fmt.Sprintf("check that a non-interactive `ssh` to %q prints no banner or extra output for a plain command, then rerun `af doctor`", h.Name), false)
			report.markIncomplete("hosts")
		default:
			detail := "ready (git, tmux and gh answered)"
			if len(h.Warnings) > 0 {
				detail = "ready · " + strings.Join(h.Warnings, "; ")
			}
			report.Pass(sectionRemote, name, detail)
		}
		reportPushCredentialBlockers(report, name, h.PushCredentialBlockers)
	}
	reportPushCredentialBlockers(report, "sandbox.ssh target", resp.SandboxPushCredentialBlockers)
}

// reportHookCredentialOptIn shows the global [hook_credentials] opt-in and its
// scope (#5571): while it is on, a provision_cmd hook sandbox in a licensed
// project carries the session's registered account in a per-session synced
// scope — synced in at provision, kept in step with the registry while the
// session lives, removed at teardown — or is lent the daemon's GitHub
// authority for that session's own origin (push). A personal project value
// narrows or widens each per project (`af config get --project <path>
// hook_credentials.<leaf>`).
func reportHookCredentialOptIn(report *Report, cfg *config.Config) {
	if cfg == nil {
		return
	}
	if cfg.HookCredentials.Agent {
		report.Info(sectionRemote, "hook_credentials.agent",
			"on: provision_cmd hook sandboxes in a licensed project carry the session's account in a per-session synced scope (refreshes write back to the registry; the scope is removed at teardown); a project may override it (`af config get --project <path> hook_credentials.agent`)")
	}
	if cfg.HookCredentials.Push {
		report.Info(sectionRemote, "hook_credentials.push",
			"on: provision_cmd hook sandboxes in a licensed project are lent a GitHub token for the session's own origin (the provision-time clone, git push, gh) — the project's push token source when one is set, else the daemon's GitHub login; a project may override it (`af config get --project <path> hook_credentials.push`)")
	}
}

// reportPushCredentialBlockers names each session that keeps a push-licensed
// target from getting push credentials (#5571 W7.8): while it runs there, no
// session on that machine is answered.
func reportPushCredentialBlockers(report *Report, target string, blockers []string) {
	for _, b := range blockers {
		report.Warn(sectionRemote, target+" push credentials", "withheld: "+b,
			"remove that session (`af sessions kill <id>`), then rerun `af doctor`", false)
	}
}

// cachedHostState words the daemon's cached verdict for an unknown probe, so a
// stale "blocked" is visible next to the "unknown".
func cachedHostState(readiness string) string {
	if readiness == "" {
		return ""
	}
	return "; cached state: " + readiness
}
