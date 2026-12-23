package api

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sachiniyer/agent-factory/apiclient"
	"github.com/sachiniyer/agent-factory/daemon"
	"github.com/sachiniyer/agent-factory/mail"
)

type askOption = mail.QuestionOption

// The `af ask` CLI (#8448): non-blocking structured questions from an agent
// to the human. The agent asks and gets an id back at once, keeps working,
// and polls with `af ask get` (or blocks on purpose with `af ask wait`). The
// human lists, reads and answers with `af ask list|show|answer` — or in the
// web UI and TUI.
//
// Identity is the mailbox's (api/mail.go mailCaller): inside an af session
// the caller is that session, outside one it is human, and a sandbox's bound
// credential is its session. The daemon stamps asker and answerer from it —
// there is no --from — and refuses an agent session answering a question to
// human, so `af ask answer` on such a question works only from a terminal
// outside any af session.

var AskCmd = &cobra.Command{
	Use:   "ask --question <text> --option <label[: description]>… [--multi] [--header <chip>] [--no-other] [--to <addr>]",
	Short: "Ask the human a structured question without blocking",
	Long: "Store a question with 1–8 options and print its id at once — the asker keeps working and " +
		"checks for the answer later with `af ask get <id>` (or blocks on purpose with `af ask wait <id>`).\n\n" +
		"--option takes \"label\" or \"label: description\" and repeats, one per choice. --multi lets the " +
		"answerer pick several; --no-other refuses a free-text answer. --header is a short chip shown where " +
		"space is tight (default: the question's first line). --to is human (the default) or a session title " +
		"in this project.\n\n" +
		"Asking human raises \"needs you\" on the asking session; answering clears it. The human answers with " +
		"`af ask answer` from a terminal outside any af session, or in the web UI or TUI — an agent session " +
		"can never answer a question to human, and no one answers their own.",
	Args: cobra.NoArgs,
	// RunE is set in init: AskCmd is itself the ask verb, and runMail reaches
	// silenceCobraOutput, which names AskCmd — an initialization cycle if
	// wired here.
}

// runAsk is `af ask` itself: store the question and print its id.
func runAsk(cmd *cobra.Command, args []string) error {
	return runMail(func() (any, error) {
		options, err := askOptionsFromFlags()
		if err != nil {
			return nil, err
		}
		caller, err := mailCaller()
		if err != nil {
			return nil, err
		}
		var resp daemon.AskQuestionResponse
		err = callMailRoute("AskQuestion", daemon.AskQuestionRequest{
			SessionID:  caller.sessionID,
			RepoID:     caller.repoID,
			RepoPath:   caller.repoPath,
			To:         askToFlag,
			Question:   askQuestionFlag,
			Header:     askHeaderFlag,
			Options:    options,
			Multi:      askMultiFlag,
			AllowOther: !askNoOtherFlag,
		}, &resp)
		return resp, mailCommitted(&resp.MutationOutcome, err)
	})
}

// askOptionsFromFlags refuses locally what can be refused before the call —
// no question, no options — and parses the options (the daemon validates the
// rest).
func askOptionsFromFlags() ([]askOption, error) {
	if strings.TrimSpace(askQuestionFlag) == "" {
		return nil, mailUsage("--question is required: the question to ask")
	}
	return parseAskOptions(askOptionFlags)
}

// parseAskOptions turns each --option into a label and optional
// description, split at the first ": " — a bare colon stays in the label, so
// "12:30" and "v1:beta" are labels as written.
func parseAskOptions(flags []string) ([]askOption, error) {
	if len(flags) == 0 {
		return nil, mailUsage(`--option is required: pass one --option "label[: description]" per choice (1 to 8)`)
	}
	out := make([]askOption, 0, len(flags))
	for _, f := range flags {
		label, desc, _ := strings.Cut(f, ": ")
		label = strings.TrimSpace(label)
		if label == "" {
			return nil, mailUsage(fmt.Sprintf("--option %q has an empty label: write \"label\" or \"label: description\"", f))
		}
		out = append(out, askOption{Label: label, Description: strings.TrimSpace(desc)})
	}
	return out, nil
}

// --- identity for a known question ----------------------------------------------------

// askCallerFor resolves the caller for a verb that names a question id. A
// session (or a --repo, or a remote target) resolves exactly like every mail
// verb. The human in a plain shell gets one convenience: a question found by
// `af ask list --all` lives in some other project, so when no --repo names
// one, the id is looked up across every project's questions and the caller is
// scoped to the project that holds it — `af ask answer <id>` then works from
// any directory. An id found nowhere falls back to the ordinary resolution,
// so the refusal names the usual fix.
func askCallerFor(id string) (mailIdentity, error) {
	if apiclient.IsRemoteTarget() || repoFlag != "" {
		return mailCaller()
	}
	data, err := mailSelfSession()
	if err != nil {
		return mailIdentity{}, err
	}
	if data != nil {
		return mailCaller()
	}
	var resp daemon.ListQuestionsResponse
	if err := callMailRoute("ListQuestions", daemon.ListQuestionsRequest{State: "all", AllProjects: true}, &resp); err == nil {
		for _, q := range resp.Questions {
			if q.ID == id {
				return mailIdentity{repoID: q.RepoID}, nil
			}
		}
	}
	return mailCaller()
}

// getQuestion reads one question; waitMs > 0 holds the request until it is
// answered or the wait ends.
func getQuestion(caller mailIdentity, id string, waitMs int64) (daemon.QuestionView, error) {
	var resp daemon.GetQuestionResponse
	err := callMailRoute("GetQuestion", daemon.GetQuestionRequest{
		SessionID: caller.sessionID,
		RepoID:    caller.repoID,
		RepoPath:  caller.repoPath,
		ID:        id,
		WaitMs:    waitMs,
	}, &resp)
	return askViewOrEmpty(resp), err
}

// askViewOrEmpty normalizes a view's lists to `[]`, never `null` — the
// mailListOrEmpty rule, since gob loses the empty-vs-nil distinction.
func askViewOrEmpty(v daemon.QuestionView) daemon.QuestionView {
	v.Options = mailListOrEmpty(v.Options)
	if v.Answer != nil {
		v.Answer.Choices = mailListOrEmpty(v.Answer.Choices)
	}
	return v
}

// askPoll is what `af ask get` and `af ask wait` print: the state, and the
// answer once there is one — the asker's whole question, in one small shape.
type askPoll struct {
	ID     string             `json:"id"`
	State  string             `json:"state"`
	Answer *daemon.AnswerView `json:"answer"`
}

func pollOf(v daemon.QuestionView) askPoll {
	return askPoll{ID: v.ID, State: v.State, Answer: v.Answer}
}

// --- get / wait / show -------------------------------------------------------------------

var askGetCmd = &cobra.Command{
	Use:   "get <id>",
	Short: "Check a question for its answer without waiting",
	Long: "Print {id, state, answer} for a question: state is \"open\" until it is answered, then " +
		"\"answered\" with the answer's choices and text. It never waits — check at natural " +
		"checkpoints and before finishing.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runMail(func() (any, error) {
			caller, err := askCallerFor(args[0])
			if err != nil {
				return nil, err
			}
			v, err := getQuestion(caller, args[0], 0)
			if err != nil {
				return nil, err
			}
			return pollOf(v), nil
		})
	},
}

// askWaitChunk bounds each held request of `af ask wait`: the daemon caps one
// wait at 30 minutes, and a shorter hold keeps a dropped connection cheap.
const askWaitChunk = 5 * time.Minute

var askWaitCmd = &cobra.Command{
	Use:   "wait <id> [--timeout <duration>]",
	Short: "Block until a question is answered",
	Long: "Hold until the question is answered, then print {id, state, answer} like `af ask get`. " +
		"On --timeout (default 30m; 0 waits without limit) it prints the still-open state and exits 0 — " +
		"check .state. Prefer `af ask get` at checkpoints: waiting stops your work.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runMail(func() (any, error) {
			if askWaitTimeoutFlag < 0 {
				return nil, mailUsage("--timeout cannot be negative — pass a duration like 10m, or 0 to wait without limit")
			}
			caller, err := askCallerFor(args[0])
			if err != nil {
				return nil, err
			}
			var deadline time.Time
			if askWaitTimeoutFlag > 0 {
				deadline = time.Now().Add(askWaitTimeoutFlag)
			}
			for {
				chunk := askWaitChunk
				if !deadline.IsZero() {
					chunk = min(chunk, time.Until(deadline))
				}
				if chunk <= 0 {
					chunk = 0
				}
				v, err := getQuestion(caller, args[0], chunk.Milliseconds())
				if err != nil {
					return nil, err
				}
				if v.State == daemon.QuestionStateAnswered || (!deadline.IsZero() && !time.Now().Before(deadline)) || chunk == 0 {
					return pollOf(v), nil
				}
			}
		})
	},
}

var askShowCmd = &cobra.Command{
	Use:   "show <id>",
	Short: "Print one question with its options and answer",
	Long: "Print a question in full: who asked it and of whom, the text, header and options, whether " +
		"it takes several choices or free text, its state, and the answer once there is one. Only the " +
		"asker and the addressee can read it.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runMail(func() (any, error) {
			caller, err := askCallerFor(args[0])
			if err != nil {
				return nil, err
			}
			return getQuestion(caller, args[0], 0)
		})
	},
}

// --- list ---------------------------------------------------------------------------------

var askListCmd = &cobra.Command{
	Use:   "list [--all] [--state open|answered|all] [--from <session>] [--from-session <id>] [--since <time>] [--limit <n>] [--newest]",
	Short: "List open questions asked of you (or by you)",
	Long: "List questions the caller asked or must answer, oldest first, with the asking session in " +
		"\"from\". Outside an af session that is every question to human in this project; --all spans " +
		"every project (human only). --state picks open (the default), answered, or all.\n\n" +
		"--from keeps the questions one session asked, by title, and --since keeps those asked at or after an " +
		"RFC 3339 time. --from-session keeps the questions one session asked, by its id: a question records " +
		"its asker's id, so this finds them after the session is renamed, and never those of an earlier or " +
		"later session with the same title. A question stored before af recorded the id is matched by --from " +
		"and --since instead, so for one session's whole history pass all three, with the session's own " +
		"created_at as --since. --limit keeps the newest n, and --newest prints newest first.",
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return runMail(func() (any, error) {
			switch askListStateFlag {
			case daemon.QuestionStateOpen, daemon.QuestionStateAnswered, "all":
			default:
				return nil, mailUsage(fmt.Sprintf("--state %q must be open, answered, or all", askListStateFlag))
			}
			var since time.Time
			if askListSinceFlag != "" {
				t, err := time.Parse(time.RFC3339Nano, askListSinceFlag)
				if err != nil {
					return nil, mailUsage(fmt.Sprintf("--since %q is not an RFC 3339 time, like 2026-12-17T09:30:00Z", askListSinceFlag))
				}
				since = t
			}
			if askListLimitFlag < 0 {
				return nil, mailUsage(fmt.Sprintf("--limit %d is negative — pass 0 for no limit", askListLimitFlag))
			}
			order := daemon.QuestionOrderOldest
			if askListNewestFlag {
				order = daemon.QuestionOrderNewest
			}
			caller, err := askListCaller()
			if err != nil {
				return nil, err
			}
			req := daemon.ListQuestionsRequest{
				From:          askListFromFlag,
				FromSessionID: askListFromSessionFlag,
				Since:         since,
				Limit:         askListLimitFlag,
				Order:         order,
				SessionID:     caller.sessionID,
				RepoID:        caller.repoID,
				RepoPath:      caller.repoPath,
				State:         askListStateFlag,
				AllProjects:   askListAllFlag,
			}
			var resp daemon.ListQuestionsResponse
			if err := callMailRoute("ListQuestions", req, &resp); err != nil {
				return nil, err
			}
			// A daemon older than #8668 ignores from_session_id and would hand
			// back every asker's questions, so the asker rule is re-applied
			// here; against a current daemon it drops nothing.
			asker := mail.QuestionFilter{From: req.From, Since: req.Since, FromSessionID: req.FromSessionID}
			out := mailListOrEmpty(slices.DeleteFunc(resp.Questions, func(q daemon.QuestionView) bool {
				return !asker.MatchesAsker(q.From, q.FromSessionID, q.CreatedAt)
			}))
			// A daemon older than limit and order ignores both, returns every
			// match oldest first and sends no total, so they are applied here.
			if resp.Total == 0 {
				bounded := daemon.ListQuestionsResponse{Questions: out}
				daemon.BoundQuestionList(&bounded, req.Limit, req.Order)
				out = bounded.Questions
			}
			for i := range out {
				out[i] = askViewOrEmpty(out[i])
			}
			return out, nil
		})
	},
}

// askListCaller is the list's identity. With --all the human needs no
// project at all — it lists every project's mailbox — so no scope is resolved
// for it; a session (or a remote target's bound credential) still claims its
// identity, and the daemon refuses a session's --all with the reason (#8519).
func askListCaller() (mailIdentity, error) {
	if !askListAllFlag {
		return mailCaller()
	}
	if apiclient.IsRemoteTarget() {
		row, ok, err := pollCredentialBoundCaller()
		if err != nil || !ok {
			return mailIdentity{}, err
		}
		return mailIdentity{sessionID: row.ID}, nil
	}
	data, err := mailSelfSession()
	if err != nil {
		return mailIdentity{}, err
	}
	if data != nil {
		return mailIdentity{sessionID: data.ID}, nil
	}
	return mailIdentity{}, nil
}

// --- answer -------------------------------------------------------------------------------

var askAnswerCmd = &cobra.Command{
	Use:   "answer <id> (--choice <label>… | --text <text>)",
	Short: "Answer a question",
	Long: "Answer with one --choice per picked option label (several only when the question takes " +
		"several), and/or --text for a free-text answer when the question allows one. The first answer " +
		"stands: answering again is refused.\n\n" +
		"A question to human can be answered only from a terminal outside any af session (or in the web " +
		"UI or TUI); a question to a session only by that session.",
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runMail(func() (any, error) {
			if len(askAnswerChoiceFlags) == 0 && strings.TrimSpace(askAnswerTextFlag) == "" {
				return nil, mailUsage("pass --choice <label> (repeat for several) or --text <answer>")
			}
			caller, err := askCallerFor(args[0])
			if err != nil {
				return nil, err
			}
			var resp daemon.AnswerQuestionResponse
			err = callMailRoute("AnswerQuestion", daemon.AnswerQuestionRequest{
				SessionID: caller.sessionID,
				RepoID:    caller.repoID,
				RepoPath:  caller.repoPath,
				ID:        args[0],
				Choices:   askAnswerChoiceFlags,
				Text:      askAnswerTextFlag,
			}, &resp)
			resp.QuestionView = askViewOrEmpty(resp.QuestionView)
			return resp, mailCommitted(&resp.MutationOutcome, err)
		})
	},
}

// --- flags --------------------------------------------------------------------------------

var (
	askQuestionFlag string
	askOptionFlags  []string
	askMultiFlag    bool
	askHeaderFlag   string
	askNoOtherFlag  bool
	askToFlag       string

	askWaitTimeoutFlag time.Duration

	askListAllFlag         bool
	askListStateFlag       string
	askListFromFlag        string
	askListFromSessionFlag string
	askListSinceFlag       string
	askListLimitFlag       int
	askListNewestFlag      bool

	askAnswerChoiceFlags []string
	askAnswerTextFlag    string
)

func init() {
	AskCmd.RunE = runAsk
	const repoFlagUsage = "Path to the project's git repository (default: the current directory's project)"
	AskCmd.PersistentFlags().StringVar(&repoFlag, "repo", "", repoFlagUsage)
	AskCmd.PersistentFlags().BoolVar(&envelopeOutput, "json", false, "Wrap output in the {data,error} JSON envelope (default: bare payload)")

	AskCmd.Flags().StringVar(&askQuestionFlag, "question", "", "The question to ask (required)")
	// StringArray, not StringSlice: a description may contain commas.
	AskCmd.Flags().StringArrayVar(&askOptionFlags, "option", nil, `A choice, as "label" or "label: description"; repeat for each (1 to 8)`)
	AskCmd.Flags().BoolVar(&askMultiFlag, "multi", false, "Let the answerer pick more than one option")
	AskCmd.Flags().StringVar(&askHeaderFlag, "header", "", "Short chip shown where space is tight (default: the question's first line)")
	AskCmd.Flags().BoolVar(&askNoOtherFlag, "no-other", false, "Refuse a free-text answer; only the options count")
	AskCmd.Flags().StringVar(&askToFlag, "to", "", "Who answers: human (default) or a session title in this project")

	askWaitCmd.Flags().DurationVar(&askWaitTimeoutFlag, "timeout", 30*time.Minute, "Give up after this long and print the open state (0 waits without limit)")

	askListCmd.Flags().BoolVar(&askListAllFlag, "all", false, "List across every project instead of only the current one (human only)")
	askListCmd.Flags().StringVar(&askListStateFlag, "state", daemon.QuestionStateOpen, "Which questions: open, answered, or all")
	askListCmd.Flags().StringVar(&askListFromFlag, "from", "", "Only questions this session (title) asked")
	askListCmd.Flags().StringVar(&askListFromSessionFlag, "from-session", "", "Only questions this session (id) asked; questions stored before ids were recorded match --from and --since")
	askListCmd.Flags().StringVar(&askListSinceFlag, "since", "", "Only questions asked at or after this RFC 3339 time")
	askListCmd.Flags().IntVar(&askListLimitFlag, "limit", 0, "Keep only the newest n questions (0 keeps all)")
	askListCmd.Flags().BoolVar(&askListNewestFlag, "newest", false, "Print newest first instead of oldest first")

	askAnswerCmd.Flags().StringArrayVar(&askAnswerChoiceFlags, "choice", nil, "An option label, exactly as listed; repeat for several when the question allows")
	askAnswerCmd.Flags().StringVar(&askAnswerTextFlag, "text", "", "A free-text answer, when the question allows one")

	AskCmd.AddCommand(askGetCmd, askWaitCmd, askShowCmd, askListCmd, askAnswerCmd)
}
