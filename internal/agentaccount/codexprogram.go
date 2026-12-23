package agentaccount

import (
	"path/filepath"
	"strings"

	"github.com/sachiniyer/agent-factory/internal/sessionenv"
)

// codexUpdateCheckOperand is the -c operand af itself writes into every codex
// launch (tmux.EnsureCodexUpdateCheckDisabled): the startup-update picker's
// config key forced off. It is the ONE config override af can prove is on the
// command line — every other -c operand is operator-authored and could carry
// sandbox_mode, a profile selector, or a profile table entry.
const codexUpdateCheckOperand = "check_for_update_on_startup=false"

// codexProgramAgentSubcommands are the subcommand names af itself can record
// in a launch program — resume from the restore/carry splices, exec and fork
// from supported program_overrides shapes. They open the runtime grammar the
// positional bound below models.
var codexProgramAgentSubcommands = map[string]bool{
	"resume": true, "fork": true, "exec": true, "e": true,
}

// codexProgramOtherSubcommands are recognized codex subcommands whose argv
// grammar af does not model — a flag after one is not provably a codex flag,
// so the program answers "yes, it could change the mode or profile" and the
// caller must compare rather than trust a config mode.
var codexProgramOtherSubcommands = map[string]bool{
	"review": true, "login": true, "logout": true, "mcp": true,
	"plugin": true, "app-server": true, "remote-control": true,
	"app": true, "completion": true, "update": true, "doctor": true,
	"sandbox": true, "debug": true, "execpolicy": true,
	"apply": true, "a": true, "cloud": true, "cloud-tasks": true,
	"agents": true, "queue": true, "archive": true, "delete": true,
	"unarchive": true, "migrate-rollouts": true, "migrate-nfs-db": true,
	"features": true, "responses-api-proxy": true, "stdio-to-uds": true,
	"exec-server": true, "tcp-tunnel": true,
}

// codexProgramClass classifies — never interprets — the session's recorded
// launch program for the drift compare (#6902; #6919 review). neutral
// answers the skip question: could the launch command change the sandbox
// mode or the selected profile?
//
// neutral true: the program reduces to a single literal codex argv (the sessionenv
// reduction — assignments, an exec prefix, one trusted env wrapper) whose
// every word is either an argument af itself writes or a positional codex
// never reads as an option. Nothing on the command line can affect the
// sandbox story, so the homes' configs alone decide it.
//
// neutral false: anything else. Another -c operand in any spelling, a mode or
// profile flag, an option af does not model, a subcommand af does not model,
// a wrapper, an unparseable program. Every one could carry a mode or profile
// change, so the compare must not skip sandbox_workspace_write. A
// classification mistake can only over-compare a table — drift or equality
// on an inert key — never skip a live one: fail closed by construction,
// with no codex precedence semantics to reimplement.
//
// fixesRuntime answers the trust question (#8716 review): the program is
// built of af's own words plus root options that set BOTH approval and
// sandbox on the command line — --dangerously-bypass-approvals-and-sandbox,
// or -s/--sandbox together with -a/--ask-for-approval, each with a value af
// validates — and runs the TUI (no subcommand, or resume). Codex then derives
// neither from project trust, and the same program runs on either account.
// Any such option makes the program non-neutral. Anything af cannot parse,
// a value it does not validate, or one of the two options alone answers no.
func codexProgramClass(program string) (neutral, fixesRuntime bool) {
	argv, ok := sessionenv.LiteralInvocationArgv(program)
	if !ok || len(argv) == 0 || !strings.EqualFold(filepath.Base(argv[0]), "codex") {
		return false, false
	}
	inSubcommand, subcommand := false, ""
	positionals := 0
	sandboxFixed, approvalFixed := false, false
	for i := 1; i < len(argv); i++ {
		arg := argv[i]
		name, value, attached := strings.Cut(arg, "=")
		switch {
		case !inSubcommand && arg == "--dangerously-bypass-approvals-and-sandbox":
			sandboxFixed, approvalFixed = true, true
		case !inSubcommand && (name == "-s" || name == "--sandbox" || name == "-a" || name == "--ask-for-approval"):
			if !attached {
				if i+1 >= len(argv) {
					return false, false
				}
				i++
				value = argv[i]
			}
			switch {
			case (name == "-s" || name == "--sandbox") && validCodexSandboxMode(value):
				sandboxFixed = true
			case (name == "-a" || name == "--ask-for-approval") && validCodexApprovalPolicy(value):
				approvalFixed = true
			default:
				return false, false
			}
		case arg == "--":
			// Option parsing ends; everything left is positional.
			positionals += len(argv) - i - 1
			i = len(argv)
		case arg == "-c":
			// af's update-check pair is the only -c af writes; its operand
			// must be the exact word af generates — byte-for-byte, so any
			// other override (sandbox_mode, a profile selector, whitespace
			// variants) answers "yes, it could change the mode".
			if i+1 >= len(argv) || argv[i+1] != codexUpdateCheckOperand {
				return false, false
			}
			i++
		case arg == "--last":
			// af's resumeProgram splice word; it selects a conversation, not
			// a mode or profile.
		case arg == "-" || !strings.HasPrefix(arg, "-"):
			// A positional word. Only the first positional can be a
			// subcommand name; codex matches it there even when options
			// precede it.
			if !inSubcommand && positionals == 0 {
				if codexProgramOtherSubcommands[arg] {
					return false, false
				}
				if codexProgramAgentSubcommands[arg] {
					inSubcommand, subcommand = true, arg
					continue
				}
			}
			positionals++
		default:
			// Any other option-shaped token — an attached -s/-a form,
			// --full-auto, -p/--profile, another --dangerously-*, an attached
			// -c form, an option inside a subcommand, or a flag
			// af does not model — could set a mode or a profile.
			return false, false
		}
		if positionals > codexProgramMaxPositionals(inSubcommand) {
			return false, false
		}
	}
	if sandboxFixed || approvalFixed {
		return false, sandboxFixed && approvalFixed && (subcommand == "" || subcommand == "resume")
	}
	return true, false
}

// codexProgramMaxPositionals bounds positional words af can prove belong to
// the runtime grammar: a bare prompt at the root, or a session selector plus
// prompt inside a modeled subcommand. More than that and a word af passed as
// positional could be something the real parser rejected — unprovable.
func codexProgramMaxPositionals(inSubcommand bool) int {
	if inSubcommand {
		return 2
	}
	return 1
}
