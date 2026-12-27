package commands

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/sachiniyer/agent-factory/session"
)

// This file generates the installable per-agent plugin artifacts committed to
// the repo (#2172): the Codex plugin and its marketplace, the Claude Code
// plugin and its marketplace, and the portable skill directories for gemini and
// amp. Every one of them carries the SAME af usage guidance —
// session.AfPluginUsageReference, the plugin-framed rendering of the canonical
// afUsageReference — so a user who installs the plugin for their agent gets
// exactly what af injects into the agents it launches itself, and no copy can
// drift from the source.
//
// It lives in commands/ rather than session/ for one reason: the generator is
// wired into `af gen-docs`, which walks the live Cobra tree, and session/
// deliberately imports nothing but config/log. commands/ may import session to
// read the text; session/ may not import the command tree.
//
// Everything under plugins/ and both marketplace files are OUTPUT. Hand-edits
// are reverted by the next `scripts/gen-docs.sh` and fail the CI drift gate
// (.github/workflows/docs.yml) and TestGeneratedPluginsAreCommitted.

const (
	// pluginVersionSeed breaks the version/content cycle while deriving the real
	// manifest version. Hash the complete tree rendered with this fixed seed,
	// then render once more with the content-derived version (#2179 review).
	pluginVersionSeed = "0.0.0"

	// Major 3 sorts after the unordered 2.<hash>.<hash> scheme shipped by #2243.
	pluginVersionMajor = 3

	// agentFactoryModule is the ownership proof writeAgentPlugins requires before
	// its first write or prune. A random directory containing any go.mod is not an
	// af checkout and must never become a destructive target (#2179 review).
	agentFactoryModule = "github.com/sachiniyer/agent-factory"

	// pluginsDir is the committed output root for the per-agent plugins,
	// relative to the repo root.
	pluginsDir = "plugins"

	// pluginLicense mirrors LICENSE.md.
	pluginLicense = "AGPL-3.0"

	// pluginCategory is the marketplace display bucket both Codex and the
	// generated README use.
	pluginCategory = "Developer Tools"
)

// pluginReleaseDigests is an append-only release ledger. Its length is the
// monotonic SemVer minor: a seeded payload/path/mode change must append the new
// digest, which advances ordering automatically. pluginContentVersion refuses
// to generate when the final entry does not match, so the ordinary fix for a
// changed payload cannot update its identity without also moving forward.
var pluginReleaseDigests = []string{
	"951d1d7a412f6c4a28b9498c7b16bda79ff6fad12c5b40963b6cf68f637fcf91", // 3.1
	"d5bf3050bea0bcdbcd41e436738b56d2dd4e25e82b508a751e3c2d1435473f09", // 3.2
	"fb450d6ee2a3cf923ace4ef7dd693b5d9790bb52ec33328bc242fea910f0be95", // 3.3 — instance/session/tab/pane model + dispatched-parent escalation + tightened web-tab guidance (#2473)
	"62b9f2661f7c23f7c5d53dbd7e3ed3a5b3339396663299419b356f9e63f07407", // 3.4 — remove the tmux-command guard hook; agents run unrestricted (#2175 precedent)
	"a2b54cb9209becd766678828fd09ff7bd597b683802305850bcb40cefe61b9e7", // 3.5 — add the missing devin to the --program enum in the af usage reference (#2410 drift)
	"1f781373e8d7964be4288de32c946098896b6fe3567dba73925fedc2fab995c1", // 3.6 — teach agents the canonical --kind shell parity path (#2619)
	"19f6ea8788b212bd41fb90f66947b82b1fc4dd17887c9ddc1780e20fb178938b", // 3.7 — teach agents to rebind a task with update --project-path (parity: task.edit.project-path)
	"db64cd98b4631f1781a1635595ac68a83e2db52a721e5ea0c6287519696ff675", // 3.8 — drop the nine-tab limit from the tab guidance; agents were being told not to create a tenth (#3023)
	"eb82ea0bd7020c61fc0affb73decaf448c95464f979494445758bf5bd4a62caa", // 3.9 — name the per-kind remote tab boundary after external web tabs became admissible (#3062)
	"3b2dcc3fde22b1d9c63f9c00110f810531b04b70e7d4ff302d7ac82b586e16ea", // 3.10 — require HTTPS for directly framed off-box web tabs (#3062)
	"828a01a7b3f3e3e14bdbe4dc864067040c4f260251d029dad422e65f5ce24e7e", // 3.11 — advertise bounded daemon-side session listing (#3362)
	"264d561342f5d009e7ce52826ced4c640ee55227e1a43367e96c2a681ef7192b", // 3.12 — idle awaits input; deletion respects resource ownership (#4057)
	"e25deafc97b6ced4c97d6b6d4c1c3396bc06c58e69b2bc06c3fc123602bf114c", // 3.13 — deletion labels and work-loss disclosure (#4033)
	"d3fc6b5bf86c271996caf9391ac9be5a62787451dc949c84ee503909ace268e4", // 3.14 — account-aware handoff and explicit ambiguous-delivery retry (#4018)
	"a7f642df5fed58f13fe5f0504e26695541183caafe32671e721b3d14f43f2865", // 3.15 — forbid bypassing Git's live-worktree branch guard (#4092)
	"ae2b7057ea8fc398586676ae3dc4e34240e9a24c9e4f4ab8569c62a7bb41a768", // 3.16 — root-agent config forms and adopted-session remediation (#4087)
	"3a9901060da8792f1540a636f7bc853acda06dcd0f54fa60abf03fbf1b9515ec", // 3.17 — retry-limit --delivered: the mark-delivered exit for ambiguous handoff delivery (#4429)
	"77fa36ac207b2370db0c505c9503930610bed63e52af1d4601b7ac1d6405418f", // 3.18 — task verbs accept <id-or-name>; name resolution and ambiguity rules (#4676)
	"afd97508371edfb2165341fd2d902be3dd24a948c579baae10c9a3c6732286ba", // 3.19 — document af sessions prune for old archived sessions (#5136)
	"514bf82ab28f806a7b0756dbc915cedc8a994291ad0cb958e97df93b53b3f54b", // 3.20 — prune reclaims only af-owned worktrees; provider transcripts are never touched (#5136)
	"acae86681aa0448958ad9e9cd4a6c7ffe06e59c5e6331aad52d6606e125daa3a", // 3.21 — prune ships its strictly read-only dry run first; no --apply yet (#5136)
	"8d6e2863cbfc360a858b43c07376b0c7fa82dd6ecb9dc917dec21c39d505ff96", // 3.22 — prune's dry-run claim narrows to "af writes nothing" (#5136)
	"787978c996f9632b42e5bfd4dfc78a2adabcbd0b81c77f122e83154ec38edea1", // 3.23 — shared scope rule names both cross-project opt-ins (#5136)
	"c0820d9b3cef409f0807375d581bac487a74ca66f96be761d307c9598215dba6", // 3.24 — Codex SessionStart preflight reports a present-but-unexecutable af instead of aborting silently (no stdout/stderr) before any echo
	"338d85ab38d72bffdb161020f6110f118965535f33266c90564cbd5273bbee0e", // 3.25 — Codex preflight capture: run af version to completion and take the first line via parameter expansion, so a real (non-zero) af version failure is reported as broken instead of masked by || true
	"9f9af14485acb7d9f3c385d2bce7d4d56fb4fd190ddc9b8dcd297c8ae65b89b4", // 3.26 — Codex preflight: bound the af version capture with a 10s timeout so a hanging/flooding wrapper cannot stall SessionStart, and exit 0 on the broken-CLI branch so Codex surfaces the reinstall report instead of discarding it on a non-zero exit
	"e8e2c27752e1ef7b6bd6580f31de8a9a91a417ed61a7ee3b8e00af10e9c94a70", // 3.27 — Codex SessionStart af probe: child bash for exported-function wrappers, timeout --kill-after (#5648)
	"5f477942a9e0dea27318416fa1a3ea33f29a9b7d23eac3ba5f2ec24b45eb6c12", // 3.28 — web tabs on remote sessions: loopback targets are served from the workspace through the agent-server port relay (W5.3)
	"93d42e1fcb58d3da90594df0c172da0e175a822309db0d730612ef038ec45916", // 3.29 — VS Code tabs on remote sessions open the editor on the session host (W5.4)
	"38f6a650cdda3eea952c88c4552daa11466b963310f6970fbecdfe2766876654", // 3.30 — sessions attention --self: ask the user for attention
	"40515e6a69fc6a11fdd64459be3050f56568e09264b89f2ef94f7c684bcc150a", // 3.31 — af backlog: list, show and add for every agent (#6284)
	"38f6a650cdda3eea952c88c4552daa11466b963310f6970fbecdfe2766876654", // 3.32 — remove the Backlog feature's agent guidance (#6662); the seeded payload reverts byte-for-byte to the 3.30 tree, so this digest repeats 3.30 by design — a non-adjacent repeat is a revert, not a no-op bump
	"4da67dedc71dc3737ada87d5d720c90b7d2f9306e63c4572e3282e6731da124c", // 3.33 — af sessions prune --apply in the agent usage reference (#6727)
	"41dc5104bd1db20dac0d12c41586969ccee1931118d1c4c0ea5c2a1ea3b1e63d", // 3.34 — shell/process tabs work on remote sessions when the agent-server advertises tab-api; fix the stale local-session claim in the plugin skills (#6760)
	"64076051f2a30463f44496225385672ab56b47aa24f86c1963d37266dccd4bc3", // 3.35 — af reset warning names the real scope: every worktree and branch af created for its sessions, not all linked ones (#7758)
	"c0028a4cd17b2e9360f0bb996a3a784e0d18474505c065b86d03be112f08f5e9", // 3.36 — remove the root agent; "root" is an ordinary session title (#8247)
	"b42953200d4e6c9825bede926496fea2cc63042cfb3f068b5051efb91ffb2837", // 3.37 — af ask: carry the questions sessions asked to the user, never answer for them (#8448)
	"36c8f9e2c9dc7bd34c293a767421690960089a0d9ae0cb0bc553becbeef43131", // 3.38 — af tasks --deliver mail: a task's prompt arrives as af mail (#8235)
	"6d7d9330310c95f6bd41ab29fd12995bc6318e2f19f7efae1be2fd46a34c0578", // 3.39 — watch commands re-run on every daemon start; print only new events (#8274)
	"ff017d12b3a288d433e1b880e9066c5a3ecbcab68c9e87a8031ed46c0085f0a9", // 3.40 — af sessions handoff --backend hook: move a local session to a sandbox (#8656)
	"95fa36b5477db11aa3bfd82345507b2814b7f8607983d62013b7a78bf80a3bd2", // 3.41 — handoff --backend hook carries a claude or codex conversation (#8656)
	"1e33a6e9f3118269cbeb0aa31a1c77012cddda49dd818c239f78573094c4178a", // 3.42 — af sessions watch never reports idle when no daemon is running (#6976)
	"f2b359b2e61e1dd514263f1cb082bc18a375f8377ae09e0c4db4ef29c81d3fbd", // 3.43 — handoff --backend local (#8656)
	"2a3b51726952c5011b00b54135ab4997c8fed5a8fa1a3a58352aa7c415cfe66c", // 3.44 — targeted tasks default to af mail for claude and codex targets that can call back; --deliver prompt is the way back (#8235)
	"4714a5945b01a058ea216ba76c8e72d1d1df6575e9a7628c859728f5645f710e", // 3.45 — the mail default reaches only existing targets; a missing target is created with the prompt (#8685 review)
	"b0da4d3548b5dadb8246b573ac6011ee3542a3efcc1326857f4a414da1f5d42b", // 3.46 — the mail default is for existing claude sessions on this machine; codex and off-box targets stay typed (#8685 item 2)
	"d418b331f1149c6f116107c46cf822f2542281f77467883a953af4774f764e61", // 3.47 — direct agent mail wakes an idle claude recipient; af mail send --no-wake opts out (#8235)
	"15a9b514ceda914d9f184858960963b8e569dc10b0aea88a552da3e95c0d02ba", // 3.48 — the mail default and the wake reach claude sessions in sandboxes whose agent-server reports its input box (#8235)
	"5a136615d6db7251a4ccaf9f2a88031b83deb3851a236e59d765130cba7b7a18", // 3.49 — af sessions reparent moves a session in the session tree (#8899)
}

// pluginGenBanner marks a generated Markdown/shell artifact. Like genBanner it
// carries no version or timestamp, so regenerating an unchanged tree is
// byte-identical — the property the drift gate depends on. JSON manifests get no
// banner: they have no comment syntax, and both Codex and Claude Code validate
// the manifest against a closed field set, so an invented "_generated" key is a
// real risk for no gain.
const pluginGenBanner = "Generated by `af gen-docs --plugin-root` — DO NOT EDIT. " +
	"Regenerate with scripts/gen-docs.sh."

// pluginFile is one generated artifact, addressed relative to the repo root.
type pluginFile struct {
	path    string // slash-separated, relative to the repo root
	content string
	mode    os.FileMode
}

// pluginAgent is one agent's packaging of the af skill. Adding an agent is a
// new entry in pluginAgents: name it, say how a user installs it, and return
// the files. The skill text itself is never per-agent — afSkillMarkdown is
// shared, so a new agent cannot introduce a fifth copy of the usage guidance.
type pluginAgent struct {
	// name is the agent as af names it elsewhere (config program names).
	name string
	// packaging is one line for the generated README: how a user installs it.
	packaging string
	// install is the copy-pasteable install command(s) for the README, or ""
	// when the packaging is a plain copy documented in packaging.
	install string
	// files returns every artifact this agent owns, repo-root-relative.
	files func(version string) []pluginFile
}

// pluginAgents is the agent table. Codex and Claude Code have verified plugin
// manifests and marketplace formats, so they get real, installable plugins.
// gemini and amp get the portable skill directory — the exact shape their CLIs
// discover, and for gemini the exact shape `gemini skills install` consumes —
// but NO invented manifest: neither has a plugin/extension packaging for af
// that was verified against the tool, and guessing a schema we cannot check is
// how a "supported" install path silently stops working. See
// docs/agent-plugins.md for the packaging follow-ups.
var pluginAgents = []pluginAgent{
	{
		name:      "codex",
		packaging: "Codex plugin, served from this repo's marketplace (`.agents/plugins/marketplace.json`).",
		install: "codex plugin marketplace add sachiniyer/agent-factory\n" +
			"codex plugin add " + session.AfSkillName + "@" + session.AfSkillName,
		files: codexPluginFiles,
	},
	{
		name:      "claude",
		packaging: "Claude Code plugin, served from this repo's marketplace (`.claude-plugin/marketplace.json`).",
		install: "claude plugin marketplace add sachiniyer/agent-factory\n" +
			"claude plugin install " + session.AfSkillName + "@" + session.AfSkillName,
		files: claudePluginFiles,
	},
	{
		name: "gemini",
		packaging: "Skill directory. `gemini skills install` reads it straight out of the repo; " +
			"an installable Gemini CLI *extension* is not shipped yet (packaging unverified).",
		install: "gemini skills install https://github.com/sachiniyer/agent-factory --path " +
			pluginsDir + "/gemini/" + session.AfSkillName,
		files: geminiSkillFiles,
	},
	{
		name: "amp",
		packaging: "Skill directory copied from a clone into Amp's documented `.agents/skills/` project directory. " +
			"Amp has no skill-install command or marketplace.",
		install: "git clone https://github.com/sachiniyer/agent-factory\n" +
			"mkdir -p .agents/skills\n" +
			"cp -R agent-factory/" + pluginsDir + "/amp/" + session.AfSkillName + " .agents/skills/",
		files: ampSkillFiles,
	},
}

// afSkillMarkdown is the SKILL.md every agent's plugin carries: name +
// description frontmatter (the only fields codex, claude, gemini and amp all
// require) over the plugin-framed af usage reference.
//
// The body is session.AfPluginUsageReference, never afUsageReference: the
// canonical text opens with "You are running inside Agent Factory (af)", which
// is false for someone who installed this plugin into an agent af did not
// launch. session/systemprompt.go swaps the framing and keeps the body shared;
// TestGeneratedSkillIsReframed locks that the false opening never ships here.
func afSkillMarkdown() string {
	return "---\n" +
		"name: " + session.AfSkillName + "\n" +
		"description: " + session.AfSkillDescription + "\n" +
		"---\n" +
		"<!-- " + pluginGenBanner + " -->\n" +
		"\n" +
		session.AfPluginUsageReference + "\n"
}

// pluginAuthor is the shared author/owner block.
type pluginAuthor struct {
	Name string `json:"name"`
	URL  string `json:"url,omitempty"`
}

func afPluginAuthor() pluginAuthor {
	return pluginAuthor{Name: session.AfPluginAuthorName, URL: session.AfPluginHomepage}
}

// pluginKeywords are the discovery tags every manifest carries.
func pluginKeywords() []string {
	return []string{"agents", "worktrees", "tmux", "automation", "sessions"}
}

// ---------------------------------------------------------------- codex

// codexManifest is `.codex-plugin/plugin.json`. Field set and path conventions
// are from the Codex plugin manifest reference (verified against codex-cli
// 0.144.6, which installs this manifest as written): relative component paths
// begin with "./", only plugin.json belongs in .codex-plugin/, and skills/,
// hooks/ and assets/ sit at the plugin root.
type codexManifest struct {
	Name        string         `json:"name"`
	Version     string         `json:"version"`
	Description string         `json:"description"`
	Author      pluginAuthor   `json:"author"`
	Homepage    string         `json:"homepage"`
	Repository  string         `json:"repository"`
	License     string         `json:"license"`
	Keywords    []string       `json:"keywords"`
	Skills      string         `json:"skills"`
	Hooks       string         `json:"hooks"`
	Interface   codexInterface `json:"interface"`
}

// codexInterface is the manifest's presentation block. defaultPrompt is capped
// at three entries of at most 128 characters by Codex; entries past the third
// are dropped and longer ones truncated, so keep them short.
type codexInterface struct {
	DisplayName      string   `json:"displayName"`
	ShortDescription string   `json:"shortDescription"`
	LongDescription  string   `json:"longDescription"`
	DeveloperName    string   `json:"developerName"`
	Category         string   `json:"category"`
	WebsiteURL       string   `json:"websiteURL"`
	DefaultPrompt    []string `json:"defaultPrompt"`
}

// codexMarketplace is `.agents/plugins/marketplace.json` — the repo-scoped
// catalog a user adds with `codex plugin marketplace add sachiniyer/agent-factory`.
type codexMarketplace struct {
	Name      string                    `json:"name"`
	Interface codexMarketplaceInterface `json:"interface"`
	Plugins   []codexMarketplacePlugin  `json:"plugins"`
}

type codexMarketplaceInterface struct {
	DisplayName string `json:"displayName"`
}

type codexMarketplacePlugin struct {
	Name     string                 `json:"name"`
	Source   codexMarketplaceSource `json:"source"`
	Policy   codexMarketplacePolicy `json:"policy"`
	Category string                 `json:"category"`
}

// codexMarketplaceSource uses the "local" source kind: the plugin lives in the
// same repo as the marketplace, and Codex resolves the path against the
// marketplace root (the directory holding .agents/). The path must begin with
// "./" and stay inside that root.
type codexMarketplaceSource struct {
	Source string `json:"source"`
	Path   string `json:"path"`
}

type codexMarketplacePolicy struct {
	Installation   string `json:"installation"`
	Authentication string `json:"authentication"`
}

// codexPluginRoot is the Codex plugin's root, relative to the repo root. The
// leaf is the plugin name because Codex's marketplace convention is that the
// directory, the manifest `name`, and the marketplace entry `name` all match.
const codexPluginRoot = pluginsDir + "/codex/" + session.AfSkillName

func codexPluginFiles(version string) []pluginFile {
	manifest := codexManifest{
		Name:        session.AfSkillName,
		Version:     version,
		Description: session.AfPluginDescription,
		Author:      afPluginAuthor(),
		Homepage:    session.AfPluginHomepage,
		Repository:  session.AfPluginHomepage,
		License:     pluginLicense,
		Keywords:    pluginKeywords(),
		Skills:      "./skills/",
		Hooks:       "./hooks/hooks.json",
		Interface: codexInterface{
			DisplayName:      "Agent Factory",
			ShortDescription: "Run and schedule coding agents in isolated git worktrees",
			LongDescription: "Agent Factory (af) runs each AI coding agent in its own git worktree " +
				"and tmux session. This plugin teaches Codex to drive the af CLI — create and " +
				"prompt sessions, watch and preview their output, and schedule recurring tasks — " +
				"and checks at session start whether af is installed. It does not install af.",
			DeveloperName: session.AfPluginAuthorName,
			Category:      pluginCategory,
			WebsiteURL:    session.AfPluginHomepage,
			DefaultPrompt: []string{
				"Start an af session that fixes the failing test in this repo.",
				"List my af sessions and preview the one that looks stuck.",
				"Schedule an af task to triage new issues every morning.",
			},
		},
	}

	marketplace := codexMarketplace{
		Name:      session.AfSkillName,
		Interface: codexMarketplaceInterface{DisplayName: "Agent Factory"},
		Plugins: []codexMarketplacePlugin{{
			Name:     session.AfSkillName,
			Source:   codexMarketplaceSource{Source: "local", Path: "./" + codexPluginRoot},
			Policy:   codexMarketplacePolicy{Installation: "AVAILABLE", Authentication: "ON_INSTALL"},
			Category: pluginCategory,
		}},
	}

	return []pluginFile{
		{path: codexPluginRoot + "/.codex-plugin/plugin.json", content: mustJSON(manifest)},
		{path: codexPluginRoot + "/skills/" + session.AfSkillName + "/SKILL.md", content: afSkillMarkdown()},
		{path: codexPluginRoot + "/hooks/hooks.json", content: mustJSON(codexHooks())},
		{path: codexPluginRoot + "/hooks/af-preflight.sh", content: afPreflightHook(), mode: 0o755},
		{path: ".agents/plugins/marketplace.json", content: mustJSON(marketplace)},
	}
}

// codexHooks declares the plugin's optional lifecycle hooks. Codex does not
// trust plugin hooks until the user reviews and accepts their exact definition.
func codexHooks() map[string]any {
	return map[string]any{
		"hooks": map[string]any{
			"SessionStart": []any{
				map[string]any{
					"hooks": []any{
						map[string]any{
							"type":          "command",
							"command":       `bash "${PLUGIN_ROOT}/hooks/af-preflight.sh"`,
							"statusMessage": "Checking for the af CLI",
						},
					},
				},
			},
		},
	}
}

// afPreflightHook reports whether af is on PATH, and nothing else.
//
// It deliberately does NOT download or install anything. A plugin hook runs as
// the user. Af verifies release checksums, but those checksums are unsigned and
// arrive through the same release channel as the archive, so they protect
// against corruption rather than a compromised publisher or channel.
// Fetch-and-execute from inside an agent session remains the wrong shape at any
// convenience — see #2172 and #2174. Detect and instruct.
//
// The hook has three branches, so it reports in every state: af missing → print
// the install command; af healthy → print its version; af on PATH but failing
// to exec (corrupt/wrong-architecture binary, missing shebang interpreter, or a
// wrapper that emits a line then exits non-zero) → print the reinstall command.
// All three branches exit 0: this is an informational SessionStart hook, and
// Codex surfaces a hook's stdout to the session only on a zero exit — a non-zero
// exit makes Codex record "hook exited with code N" and discard the stdout, so
// the broken-CLI branch's reinstall guidance would never reach the session.
// Reporting the broken state (the whole point of this hook) requires the zero
// exit; the report text itself names the broken state, so the model still learns
// af is unusable without a non-zero exit hiding it.
//
// set -e is intentionally absent: the version capture runs under pipefail, and
// a present-but-unexecutable af makes it exit non-zero. With set -e the
// assignment would abort the script before the report echo, and the 2>/dev/null
// on the capture would also swallow bash's own exec-failure diagnostic —
// leaving the hook with no stdout, no stderr, and only an opaque non-zero exit,
// which is not a report. The capture sits inside an elif condition, so a failing
// capture just falls through to the else branch instead.
//
// The whole `af version` output is captured into a variable first, then the
// first line is selected with a parameter expansion rather than piping into
// `head -n 1`: `af version` then runs to completion (no `head` to send it
// SIGPIPE under pipefail), so its real exit status decides the branch, and a
// wrapper that prints a version-looking line then exits non-zero is reported as
// broken instead of masked as healthy by a `|| true`.
//
// The capture is wall-clock bounded so a wrapper that hangs or floods output
// cannot stall session startup for the 600s Codex applies when a hook declares
// no timeout: af_version_bounded wraps `af version` in `timeout -k 2s 10s`
// (SIGKILL after a 2s grace, so a wrapper that traps TERM still dies) where
// timeout(1) is available (Linux, macOS-with-coreutils), and falls back to the
// unbounded capture where it is missing rather than misreport a healthy af as
// broken. The probe runs through a child `bash -c` because timeout(1) can only
// exec a file: a child bash inherits an exported `af` shell function (`export
// -f`), so function wrappers and file commands take the same branch. A timeout (exit 124) or any non-zero exit is a failure that routes to
// the broken branch.
func afPreflightHook() string {
	return "#!/usr/bin/env bash\n" +
		"# " + pluginGenBanner + "\n" +
		"#\n" +
		"# Report whether the af CLI is on PATH. Read-only on purpose: this hook never\n" +
		"# downloads or installs anything (see docs/agent-plugins.md).\n" +
		"set -uo pipefail\n" +
		"\n" +
		"# af_version_bounded runs `af version` with a short wall-clock bound so a\n" +
		"# wrapper that hangs or floods output cannot stall SessionStart for the 600s\n" +
		"# Codex applies when a hook declares no timeout. timeout(1) is on Linux and\n" +
		"# macOS-with-coreutils; where it is missing the probe falls back to the\n" +
		"# unbounded capture (the prior behavior) rather than misreport a healthy af\n" +
		"# as broken. The whole `af version` output is captured into a variable first\n" +
		"# (no head in the pipe), so af version runs to completion and its real exit\n" +
		"# status — not a masked pipeline — decides the branch; a timeout (exit 124)\n" +
		"# or a wrapper that prints a version-looking line then exits non-zero is\n" +
		"# reported as broken, not masked as healthy by a || true.\n" +
		"af_version_bounded() {\n" +
		"\tif command -v timeout >/dev/null 2>&1; then\n" +
		"\t\ttimeout -k 2s 10s bash -c 'af version' 2>/dev/null\n" +
		"\telse\n" +
		"\t\taf version 2>/dev/null\n" +
		"\tfi\n" +
		"}\n" +
		"\n" +
		"if ! command -v af >/dev/null 2>&1; then\n" +
		"\techo \"af is not installed. Install it with:\"\n" +
		"\techo \"  " + session.AfInstallCommand + "\"\n" +
		"\telif af_out=$(af_version_bounded) && [ -n \"$af_out\" ]; then\n" +
		"\t# `af version` can print a second \"an upgrade is available\" line; the\n" +
		"\t# hook only wants the version itself, so keep only the first line.\n" +
		"\tversion=${af_out%%$'\\n'*}\n" +
		"\techo \"${version} is available.\"\n" +
		"else\n" +
		"\techo \"af is on PATH but failed to execute. Reinstall it with:\"\n" +
		"\techo \"  " + session.AfInstallCommand + "\"\n" +
		"fi\n"
}

// ---------------------------------------------------------------- claude

// claudeManifest is `.claude-plugin/plugin.json`. Verified against the claude
// CLI's own marketplace/install path (see docs/agent-plugins.md); it is the
// same identity af writes into the runtime plugin dir it hands its own claude
// sessions (session/plugin.go), plus the version/URLs a marketplace listing
// needs.
type claudeManifest struct {
	Name        string       `json:"name"`
	Description string       `json:"description"`
	Version     string       `json:"version"`
	Author      pluginAuthor `json:"author"`
	Homepage    string       `json:"homepage"`
	Repository  string       `json:"repository"`
	License     string       `json:"license"`
	Keywords    []string     `json:"keywords"`
}

// claudeMarketplace is `.claude-plugin/marketplace.json`, the catalog a user
// adds with `claude plugin marketplace add sachiniyer/agent-factory`.
type claudeMarketplace struct {
	Name    string                    `json:"name"`
	Owner   pluginAuthor              `json:"owner"`
	Plugins []claudeMarketplacePlugin `json:"plugins"`
}

type claudeMarketplacePlugin struct {
	Name        string `json:"name"`
	Source      string `json:"source"`
	Description string `json:"description"`
	Version     string `json:"version"`
}

const claudePluginRoot = pluginsDir + "/claude/" + session.AfSkillName

func claudePluginFiles(version string) []pluginFile {
	manifest := claudeManifest{
		Name:        session.AfSkillName,
		Description: session.AfPluginDescription,
		Version:     version,
		Author:      afPluginAuthor(),
		Homepage:    session.AfPluginHomepage,
		Repository:  session.AfPluginHomepage,
		License:     pluginLicense,
		Keywords:    pluginKeywords(),
	}

	marketplace := claudeMarketplace{
		Name:  session.AfSkillName,
		Owner: afPluginAuthor(),
		Plugins: []claudeMarketplacePlugin{{
			Name:        session.AfSkillName,
			Source:      "./" + claudePluginRoot,
			Description: session.AfPluginDescription,
			Version:     version,
		}},
	}

	return []pluginFile{
		{path: claudePluginRoot + "/.claude-plugin/plugin.json", content: mustJSON(manifest)},
		{path: claudePluginRoot + "/skills/" + session.AfSkillName + "/SKILL.md", content: afSkillMarkdown()},
		{path: ".claude-plugin/marketplace.json", content: mustJSON(marketplace)},
	}
}

// ------------------------------------------------------- gemini and amp

// geminiSkillFiles emits the portable skill directory. It is exactly the shape
// gemini discovers under ~/.gemini/skills and exactly what `gemini skills
// install --path` copies out of a repo, so no manifest is invented: a Gemini
// CLI *extension* (gemini-extension.json) would be a second, unverified
// packaging of the same text.
func geminiSkillFiles(_ string) []pluginFile {
	return []pluginFile{
		{path: pluginsDir + "/gemini/" + session.AfSkillName + "/SKILL.md", content: afSkillMarkdown()},
	}
}

// ampSkillFiles emits the portable skill directory Amp discovers under the
// documented project/user skill roots. Amp no longer exposes add/remove/update
// skill subcommands, so installation is an ordinary directory copy (#2179
// review). No marketplace or invented manifest is emitted.
func ampSkillFiles(_ string) []pluginFile {
	return []pluginFile{
		{path: pluginsDir + "/amp/" + session.AfSkillName + "/SKILL.md", content: afSkillMarkdown()},
	}
}

// ---------------------------------------------------------------- emit

// pluginsReadme is the generated index for plugins/. It is generated too, so
// the agent table and the install instructions cannot disagree.
func pluginsReadme() string {
	var b strings.Builder
	b.WriteString("<!-- " + pluginGenBanner + " -->\n\n")
	b.WriteString("# Agent plugins\n\n")
	b.WriteString("Installable packagings of one thing: the `" + session.AfSkillName +
		"` skill that teaches an AI coding agent to drive the `af` CLI. Install the one " +
		"for your agent and it can run and schedule af sessions in any repo — including " +
		"sessions af did not launch.\n\n")
	b.WriteString("Every file in this directory is **generated** from " +
		"`session.AfPluginUsageReference`, the same af usage guidance af injects into " +
		"the agents it launches itself. Edit `session/systemprompt.go` and run " +
		"`scripts/gen-docs.sh`; hand-edits here are reverted and fail CI.\n\n")
	b.WriteString("The plugin does **not** install `af`. Install it first:\n\n")
	b.WriteString("```\n" + session.AfInstallCommand + "\n```\n\n")

	for _, a := range pluginAgents {
		b.WriteString("## " + a.name + "\n\n")
		b.WriteString(a.packaging + "\n\n")
		if a.install != "" {
			b.WriteString("```\n" + a.install + "\n```\n\n")
		}
	}

	b.WriteString("See [docs/agent-plugins.md](../docs/agent-plugins.md) for what each " +
		"packaging does and does not do.\n")
	return b.String()
}

// generatedPluginFiles returns every generated artifact with a version bound to
// the complete version-neutral tree. The ordered release serial makes every
// later release greater under SemVer; the pinned digest makes generation fail
// until a payload change advances that serial (#2179/#2243 review).
func generatedPluginFiles() []pluginFile {
	seed := generatedPluginFilesAtVersion(pluginVersionSeed)
	return generatedPluginFilesAtVersion(pluginContentVersion(seed))
}

// generatedPluginFilesAtVersion is the single enumeration the content-version
// pass, writer, pruner, and drift test read.
func generatedPluginFilesAtVersion(version string) []pluginFile {
	files := []pluginFile{{path: pluginsDir + "/README.md", content: pluginsReadme()}}
	for _, a := range pluginAgents {
		files = append(files, a.files(version)...)
	}
	for i := range files {
		if files[i].mode == 0 {
			files[i].mode = 0o644
		}
	}
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })
	return files
}

// pluginContentVersion validates the complete seeded tree against the release
// pin, then gives it a monotonic SemVer identity. Minor is the ordered release
// serial; patch plus build metadata retain a 64-bit content address. A payload
// change without an explicit serial bump panics before any generated file is
// written, turning the easy-to-forget cache invariant into a hard generation
// gate rather than another maintainer convention.
func pluginContentVersion(files []pluginFile) string {
	sum := pluginContentSum(files)
	digest := fmt.Sprintf("%x", sum)
	release := uint64(len(pluginReleaseDigests))
	if release == 0 || digest != pluginReleaseDigests[len(pluginReleaseDigests)-1] {
		panic(fmt.Sprintf(
			"plugin generator: release %d content digest is %s; append it to pluginReleaseDigests (do not replace existing entries) to advance the plugin version",
			release, digest,
		))
	}
	return pluginVersionForRelease(release, sum)
}

func pluginContentSum(files []pluginFile) [sha256.Size]byte {
	h := sha256.New()
	for _, f := range files {
		_, _ = fmt.Fprintf(h, "%s\x00%o\x00%s\x00", f.path, f.mode, f.content)
	}
	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	return sum
}

func pluginVersionForRelease(release uint64, sum [sha256.Size]byte) string {
	return fmt.Sprintf("%d.%d.%d+sha256.%x",
		pluginVersionMajor,
		release,
		binary.BigEndian.Uint32(sum[:4]),
		sum[:8],
	)
}

// mustJSON renders a manifest as indented JSON with a trailing newline. The
// input is always a literal built above, so a marshal failure is a programming
// error, not a runtime condition.
func mustJSON(v any) string {
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		panic(fmt.Sprintf("plugin generator: marshaling %T: %v", v, err))
	}
	return string(out) + "\n"
}

// writeAgentPlugins writes every generated artifact under root and prunes any
// stale file left under plugins/ by an earlier revision of the table, so
// deleting an agent removes its artifacts instead of orphaning them (the same
// property session.ensurePluginDir gives the runtime plugin dir).
//
// root must be THIS af checkout — the go.mod module directive is validated
// before the first write. The pruner deletes files under plugins/ only; the two
// marketplace files are named, single, and overwritten in place.
func writeAgentPlugins(root string) ([]string, error) {
	goModPath := filepath.Join(root, "go.mod")
	goMod, err := os.ReadFile(goModPath)
	if err != nil {
		return nil, fmt.Errorf("--plugin-root %q is not an af checkout (cannot read go.mod): %w", root, err)
	}
	module := goModulePath(goMod)
	if module != agentFactoryModule {
		return nil, fmt.Errorf("--plugin-root %q is not an af checkout (go.mod module is %q, want %q)", root, module, agentFactoryModule)
	}

	files := generatedPluginFiles()
	written := make(map[string]bool, len(files))
	paths := make([]string, 0, len(files))

	for _, f := range files {
		abs := filepath.Join(root, filepath.FromSlash(f.path))
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return nil, fmt.Errorf("failed to create %s: %w", filepath.Dir(abs), err)
		}
		if err := os.WriteFile(abs, []byte(f.content), f.mode); err != nil {
			return nil, fmt.Errorf("failed to write %s: %w", abs, err)
		}
		// WriteFile does not change the mode of an existing file, so a mode
		// change (or a file that arrived with the wrong bits) is applied
		// explicitly — the preflight hook has to stay executable.
		if err := os.Chmod(abs, f.mode); err != nil {
			return nil, fmt.Errorf("failed to chmod %s: %w", abs, err)
		}
		written[abs] = true
		paths = append(paths, f.path)
	}

	if err := prunePluginTree(filepath.Join(root, pluginsDir), written); err != nil {
		return nil, err
	}
	return paths, nil
}

// goModulePath reads the module directive without accepting a mere go.mod as
// ownership proof. Quoted module paths are legal, though this repo uses the
// ordinary unquoted form.
func goModulePath(goMod []byte) string {
	for _, line := range strings.Split(string(goMod), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "module" {
			continue
		}
		return strings.Trim(fields[1], `"`)
	}
	return ""
}

// prunePluginTree removes every file under dir that the generator did not just
// write, then removes the directories left empty. A missing dir is not an error
// (nothing generated yet).
func prunePluginTree(dir string, written map[string]bool) error {
	var dirs []string
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() {
			dirs = append(dirs, path)
			return nil
		}
		if written[path] {
			return nil
		}
		return os.Remove(path)
	})
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("failed to prune stale plugin artifacts under %s: %w", dir, err)
	}
	// Deepest first, so a directory emptied by the walk above is removed too.
	sort.Sort(sort.Reverse(sort.StringSlice(dirs)))
	for _, d := range dirs {
		if d == dir {
			continue
		}
		_ = os.Remove(d) // fails harmlessly (ENOTEMPTY) when still in use
	}
	return nil
}
