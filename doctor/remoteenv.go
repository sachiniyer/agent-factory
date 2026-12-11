package doctor

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/remoteenv"
)

// The operator's injected off-box environment (#8236). Doctor's job here is
// the same as every other property-7 surface: report the NAMES and which
// source supplies each — "environment" or "file" — never a value. Silent
// when nothing is configured, so a local-only box sees no new output.
//
// One honesty caveat the detail wording carries: the values a create
// resolves live in the DAEMON's environment, which is not necessarily this
// process's — `af doctor` runs as a foreground CLI. A name reported "not
// resolvable" here may still resolve at create when the daemon's own
// environment holds it, so a missing name is a WARN with that caveat, not a
// FAIL.

// checkRemoteEnv reports the configured injection set and where each name
// resolves.
func checkRemoteEnv(report *Report, cfg *config.Config) {
	if cfg == nil {
		return
	}
	re := cfg.RemoteEnv
	var hostNames, hostNameList []string
	for name, h := range cfg.Hosts {
		if len(h.RemoteEnv) > 0 {
			hostNames = append(hostNames, name)
			hostNameList = append(hostNameList, h.RemoteEnv...)
		}
	}
	sort.Strings(hostNames)
	if !config.RemoteEnvConfigured(re) && len(hostNames) == 0 {
		return
	}
	// The per-host sets resolve through the same merge a create runs
	// (#8236): a name configured only on a host still travels, so it must
	// be counted and source-checked here too — otherwise a host-only
	// configuration would read healthy while its names go unresolved.
	names, err := remoteenv.MergeNames(re.Names, hostNameList)
	if err != nil {
		report.Fail(sectionRemote, "remote_env", "a remote_env names list is invalid: "+err.Error(),
			"fix the names — `af config get remote_env` and `af config get hosts.<name>.remote_env` show the stored values")
		return
	}
	// The env file's posture is checked whenever the table names one — and it
	// is a FAIL, not a warn: an unsafe file is exactly the state a create
	// would refuse for. ReadEnvFile opens once with O_NOFOLLOW and validates
	// the opened descriptor's fstat, so doctor inspects the same inode it
	// parses — never a path state a concurrent symlink swap raced past (the
	// single guarded open, #8236 security review). A *remoteenv.PostureError
	// means the file af was pointed at is not safe to hold secrets (a
	// symlink, a foreign owner, a group/world-readable mode, or one the
	// daemon cannot read); any other error is a parse failure of an accepted
	// file. The two get distinct remediations so the operator knows whether
	// to fix the file or its situation.
	fileValues := map[string]string(nil)
	if path := config.ExpandTilde(strings.TrimSpace(re.File)); path != "" {
		values, err := remoteenv.ReadEnvFile(path)
		var posture *remoteenv.PostureError
		switch {
		case err == nil:
			fileValues = values
		case errors.As(err, &posture):
			report.Fail(sectionRemote, "remote_env file", err.Error(),
				"chmod 600 the file and make sure it is a regular file owned by the daemon's user, not a symlink")
		default:
			report.Fail(sectionRemote, "remote_env file", err.Error(),
				"fix the file — every line must be NAME=value or a comment")
		}
	}
	if len(names) == 0 {
		// Only a file is configured — no names anywhere: say what supplies
		// the values and stop. Any name on a host leaf joined `names` above.
		report.Pass(sectionRemote, "remote_env",
			fmt.Sprintf("env file %s configured (values are looked up by name per session)", config.ExpandTilde(re.File)))
		return
	}
	envSet := make(map[string]struct{})
	for _, entry := range os.Environ() {
		if name, _, ok := strings.Cut(entry, "="); ok {
			envSet[name] = struct{}{}
		}
	}
	var envSrc, fileSrc, missing, dangerous []string
	for _, name := range names {
		if _, ok := envSet[name]; ok {
			envSrc = append(envSrc, name)
		} else if _, ok := fileValues[name]; ok {
			fileSrc = append(fileSrc, name)
		} else {
			missing = append(missing, name)
		}
		if reason, ok := remoteenv.DangerousInjectedNames[name]; ok {
			dangerous = append(dangerous, name+" ("+reason+")")
		}
	}
	if len(dangerous) > 0 {
		// A WARN, not a refusal: these names steer credentials or code
		// loading for everything repository code can reach in the session,
		// but each is also a legitimate value on a host the operator trusts
		// (#8236 credential review). Names only — never a value.
		report.Warn(sectionRemote, "remote_env dangerous names",
			strings.Join(dangerous, " · "),
			"drop the name unless the sandbox/host is fully trusted — anything repository code runs there inherits it", false)
	}
	summary := fmt.Sprintf("%d name(s)", len(names))
	var sources []string
	if len(envSrc) > 0 {
		sources = append(sources, "environment: "+strings.Join(envSrc, ", "))
	}
	if len(fileSrc) > 0 {
		sources = append(sources, "file: "+strings.Join(fileSrc, ", "))
	}
	if len(sources) > 0 {
		summary += " — " + strings.Join(sources, " · ")
	}
	if len(hostNames) > 0 {
		summary += " · per-host sets on: " + strings.Join(hostNames, ", ")
	}
	if len(missing) > 0 {
		report.Warn(sectionRemote, "remote_env", summary+
			fmt.Sprintf(" · not resolvable here: %s — the values a create resolves live in the daemon's environment, which this check cannot see", strings.Join(missing, ", ")),
			"export the names to the daemon or add KEY=value lines to the env file", false)
		return
	}
	report.Pass(sectionRemote, "remote_env", summary)
}
