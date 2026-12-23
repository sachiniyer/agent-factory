package doctor

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/pushcred"
)

// The push token source (#8655): which token a project's sandboxes are lent
// when push credentials are on. A project resolves to its own personal
// [hook_credentials] source when it names one, else the global source, else
// the daemon box's own GitHub login — a checked-in config can't name one, so
// these two layers are the whole rule.
//
// Doctor shows which source applies, never a token. It doesn't print a
// command's text either: this output goes into bug reports, and a command can
// carry anything its author typed. A token file whose posture the daemon
// would refuse (missing, a symlink, not the daemon user's, readable by group
// or others) is a warning here, because every request the daemon answers from
// it would be refused.

// describePushTokenSource names a source without its secret-bearing parts:
// the file's path, or only the fact that a command is set.
func describePushTokenSource(setting, value string) string {
	if setting == config.PushTokenFileSetting {
		return fmt.Sprintf("the file %s (%s)", value, setting)
	}
	return fmt.Sprintf("a command (%s; its text is not shown)", setting)
}

// reportPushTokenSources reports the global source and every registered
// project's own, and checks each token file's posture.
func reportPushTokenSources(report *Report, cfg *config.Config) {
	if cfg == nil {
		return
	}
	globalSetting, globalValue, globalOK := cfg.HookCredentials.PushTokenSource()
	type named struct{ name, setting, value string }
	var projectSources []named
	projects, err := config.ListProjects()
	if err != nil {
		if globalOK || cfg.HookCredentials.Push {
			report.Warn(sectionRemote, "push token source", fmt.Sprintf("could not list projects to check their push token sources: %v", err),
				"fix the project registry under the AF home, then rerun `af doctor`", false)
		}
	}
	// A personal config that does not load is reported once, as a config
	// problem. It withholds push credentials only while push or a source is
	// set somewhere, so only then does it fail doctor (#8671).
	type unloadable struct {
		p   config.Project
		err error
	}
	var broken []unloadable
	pushAnywhere := globalOK || cfg.HookCredentials.Push
	for _, p := range projects {
		personal, err := config.LoadProjectConfig(p.ID)
		if err != nil {
			broken = append(broken, unloadable{p, err})
			continue
		}
		if personal == nil {
			continue
		}
		pushAnywhere = pushAnywhere || personal.HookCredentials.Push
		if setting, value, ok := personal.HookCredentials.PushTokenSource(); ok {
			projectSources = append(projectSources, named{name: p.Root, setting: setting, value: value})
			pushAnywhere = true
		}
	}
	for _, b := range broken {
		path, _ := config.ProjectConfigTomlPath(b.p.ID)
		detail := fmt.Sprintf("the project's personal config does not load: %v", b.err)
		if pushAnywhere {
			detail = fmt.Sprintf("the project's personal config does not load, so af can't tell which push token source it names, and push credentials are withheld while any source is configured: %v", b.err)
		}
		report.Warn(sectionConfig, "project config "+b.p.Root, detail, "fix "+path+", then rerun `af doctor`", pushAnywhere)
	}
	if !globalOK && len(projectSources) == 0 {
		if cfg.HookCredentials.Push {
			report.Info(sectionRemote, "push token source", "none: sandboxes with push credentials are lent the daemon box's own GitHub login; name a repository-scoped token with hook_credentials.push_token_file or push_token_command")
		}
		return
	}
	lendsNothing := ""
	if !cfg.HookCredentials.Push {
		lendsNothing = " · a source alone lends nothing: push credentials stay off until hook_credentials.push is on, globally or for the project"
	}
	if globalOK {
		report.Info(sectionRemote, "push token source",
			"global: "+describePushTokenSource(globalSetting, globalValue)+", for every project that names none of its own"+lendsNothing)
		checkPushTokenFile(report, "push token source", globalSetting, globalValue)
	}
	for _, p := range projectSources {
		name := "push token source " + p.name
		report.Info(sectionRemote, name, "project: "+describePushTokenSource(p.setting, p.value)+", in place of any global source"+lendsNothing)
		checkPushTokenFile(report, name, p.setting, p.value)
	}
}

// checkPushTokenFile warns on a token file the daemon would refuse to read.
func checkPushTokenFile(report *Report, name, setting, path string) {
	if setting != config.PushTokenFileSetting {
		return
	}
	reason, detail := pushcred.TokenFilePosture(path)
	if reason == "" {
		return
	}
	remediation := "make it a regular file owned by the daemon's user, then `chmod 600 " + path + "`"
	if reason == pushcred.ReasonFileMissing {
		remediation = "write the token to " + path + " (mode 0600), or point " + setting + " at the file that holds it"
	}
	report.Warn(sectionRemote, name, fmt.Sprintf("%s: %s (%s); every push credential it should answer is refused until this is fixed", setting, reason, detail),
		remediation, true)
}
