package session

// #8002: repository-controlled docker.run_args env names could still choose
// which program, exec directory, repository directory or connect proxy af's
// own in-container provisioning git used, on both docker paths. af's
// provisioning execs inherit the RAW container env — no FilterForCommand
// hop — so the lexical guards cannot be the only boundary: the
// trustPathUnpinnedScript preamble is where the scoping lives. These tests
// pin three things:
//
//  1. Every env name in git 2.43's own environment-variable list that can
//     select a program, directory or proxy for af's provisioning git is
//     classified and carried by a mechanism — enumerated from git's env
//     list, not from the guards' own sets (the #8000 symmetry tests take
//     the guard's sets as truth and cannot see this gap).
//  2. The backstop: GIT_SSH/GIT_SSH_COMMAND/GIT_ASKPASS/SSH_ASKPASS run
//     with the operator's forwarded value or af's own default, scoped to
//     af's provisioning execs so an image ENV value still reaches the agent.
//  3. Every refused name's because-clause honestly names that name's own
//     consumer, on both run_args guards.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// gitEnvClass is the mechanism a classified git env name gets for af's
// in-container provisioning git.
const (
	// gitEnvScoped — the preamble UNSETS the name for af's own execs; the
	// repo's `-e` still stands for every other in-container consumer.
	gitEnvScoped = iota
	// gitEnvBackstop — the preamble pins the name to the operator's
	// forwarded value or af's own default.
	gitEnvBackstop
	// gitEnvGuarded — refused to repo run_args on BOTH docker paths; the
	// real consumer is the agent's own tools (verified: af's provisioning
	// clone, checkout --detach, fetch and reset never spawn it).
	gitEnvGuarded
	// gitEnvCovered — an existing af mechanism already holds the name (the
	// trust-name strip, the config-route lockdown, a refusal plus the
	// runContainer re-assert).
	gitEnvCovered
	// gitEnvWaived — verified unable to select a program, directory or
	// proxy for af's provisioning commands; the note says why.
	gitEnvWaived
)

// gitEnvCatalogEntry is one env name git 2.43 reads, classified by the
// mechanism it gets for af's provisioning git. note records what grounds
// the classification — a local `env -i` run with stub programs over a
// throwaway repository (no network), or the existing mechanism that covers
// it — never a doc claim alone.
type gitEnvCatalogEntry struct {
	class int
	note  string
}

// provisioningGitEnvCatalog is git's environment-variable surface for
// af's in-container provisioning git. PLAIN STATEMENT (per the #8012
// review's N3): this catalog is HAND-MAINTAINED, not enumerated — nothing
// program-generated ties it to git's own variable list. It was seeded
// from git 2.43's ENVIRONMENT VARIABLES section plus the env names the
// config, transport, askpass, template and ssh docs add (doc list
// cross-checked against the git-core binaries' strings), and a name git
// adds in a later release is invisible to the equality test until a human
// files it here with its class. The equality it pins is catalog ↔
// mechanism, not catalog ↔ git. Classifications were grounded in local
// runs: `env -i`, stub programs leaving marker files, a throwaway
// repository — never docs alone.
var provisioningGitEnvCatalog = map[string]gitEnvCatalogEntry{
	// --- scoped: a repo value chooses a program, directory or proxy af's
	// provisioning git uses, or names a file af's provisioning git
	// creates or appends; unset in the preamble, operator forward exempts.
	"GIT_EXEC_PATH":                    {gitEnvScoped, "git resolves every helper (ssh, git-remote-https, git-upload-pack) from this directory first — stub markers fired"},
	"GIT_DIR":                          {gitEnvScoped, "substitutes the repository dir the restore fetch/checkout open; the substitute's core.sshCommand then execs (stub fired)"},
	"GIT_COMMON_DIR":                   {gitEnvScoped, "same substitution for the shared git dir (stub fired with -C)"},
	"GIT_WORK_TREE":                    {gitEnvScoped, "redirects where checkout --detach/reset --hard write — repo files landed in the redirected dir (would be /af-account in af's shape)"},
	"GIT_INDEX_FILE":                   {gitEnvScoped, "relocates the index file checkout/reset write — a file write to a repo-chosen path"},
	"GIT_OBJECT_DIRECTORY":             {gitEnvScoped, "relocates the object store the fetch writes and checkout reads (objects landed there)"},
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": {gitEnvScoped, "extends the object lookup path the same way"},
	"GIT_QUARANTINE_PATH":              {gitEnvScoped, "fetch honors it as the object staging dir (ref updates blocked)"},
	"GIT_PROXY_COMMAND":                {gitEnvScoped, "exec'd verbatim as the connect proxy for git:// origins (stub fired)"},
	// The trace family: every GIT_TRACE*/GIT_TRACE2* sink treats a
	// non-boolean value as a path and CREATES or APPENDS it — measured on
	// git 2.43 (`git status` under env -i wrote files for GIT_TRACE,
	// GIT_TRACE_SETUP, GIT_TRACE_PERFORMANCE, GIT_TRACE_REFS, GIT_TRACE2,
	// GIT_TRACE2_EVENT and GIT_TRACE2_PERF; GIT_TRACE2_EVENT also accepts
	// a directory — trace2event-*.jsonl files landed inside — and an
	// af_unix: socket that exfiltrates ref names). A repo
	// `-e GIT_TRACE_PACKET=/af-account/CLAUDE.md` plants a file as the
	// owner of the account mount (8012 review N2). Names that produced no
	// output for a given command are still path-valued — the file is
	// created the moment that trace key emits, on the fetch the restore
	// runs or the packet exchange the clone makes.
	"GIT_TRACE":                       {gitEnvScoped, "file created on a bare `git status` — path-valued sink (measured)"},
	"GIT_TRACE2":                      {gitEnvScoped, "file created on a bare `git status` — trace2 normal sink (measured)"},
	"GIT_TRACE_SETUP":                 {gitEnvScoped, "file created on `git status` (measured)"},
	"GIT_TRACE_PERFORMANCE":           {gitEnvScoped, "file created on `git status` (measured)"},
	"GIT_TRACE_REFS":                  {gitEnvScoped, "file created on `git status` (measured); ref updates write more"},
	"GIT_TRACE_SHALLOW":               {gitEnvScoped, "path-valued — created when a shallow event emits"},
	"GIT_TRACE_CURL":                  {gitEnvScoped, "path-valued — created when a curl exchange emits"},
	"GIT_TRACE_CURL_NO_DATA":          {gitEnvScoped, "path-valued — same, headers only"},
	"GIT_TRACE_PACK_ACCESS":           {gitEnvScoped, "path-valued — created on pack reads"},
	"GIT_TRACE_PACKET":                {gitEnvScoped, "path-valued — the reviewer's exploit: a packet trace lands every ref the origin carries, names included"},
	"GIT_TRACE_BARE":                  {gitEnvScoped, "path-valued (in the 2.43 binary's strings) — bare trace lines"},
	"GIT_TRACE_FSMONITOR":             {gitEnvScoped, "path-valued — fsmonitor events"},
	"GIT_TRACE_PACKFILE":              {gitEnvScoped, "path-valued — packfile indexing events"},
	"GIT_TRACE_WORKING_TREE_ENCODING": {gitEnvScoped, "path-valued — working-tree reencode events"},
	"GIT_TRACE2_EVENT":                {gitEnvScoped, "path- OR dir- OR af_unix-socket-valued — a file was created on `git status`, numbered files inside a directory target (measured)"},
	"GIT_TRACE2_PERF":                 {gitEnvScoped, "path-valued — file created on `git status` (measured)"},
	// GIT_REDIRECT_* name stdio files git opens for the children it
	// spawns — a path it creates wherever a spawn lacks an explicit fd
	// assignment (measured: the explicit-fd ssh spawn ignored them; the
	// unset costs nothing and closes every spawn shape af does not
	// enumerate).
	"GIT_REDIRECT_STDIN":  {gitEnvScoped, "child-stdin file path — opened where a spawn has no explicit fd"},
	"GIT_REDIRECT_STDOUT": {gitEnvScoped, "child-stdout file path — created where a spawn has no explicit fd"},
	"GIT_REDIRECT_STDERR": {gitEnvScoped, "child-stderr file path — created where a spawn has no explicit fd"},
	// --- backstop: the transport/askpass selectors af's provisioning git
	// runs with the operator's value or af's default.
	"GIT_SSH":         {gitEnvBackstop, "SSH transport selector — second precedence"},
	"GIT_SSH_COMMAND": {gitEnvBackstop, "SSH transport selector — first precedence"},
	"GIT_ASKPASS":     {gitEnvBackstop, "askpass selector — first precedence"},
	"SSH_ASKPASS":     {gitEnvBackstop, "askpass selector — second precedence"},
	// --- guarded: refused to repo run_args on both paths; af's provisioning
	// git never spawns them (verified — zero stub markers across clone,
	// checkout --detach, fetch and reset on a non-tty), so the consumer the
	// refusal names is the agent's own tooling.
	"EDITOR":        {gitEnvGuarded, "the agent's tools spawn it as the editor"},
	"VISUAL":        {gitEnvGuarded, "the agent's tools spawn it as the editor, ahead of EDITOR"},
	"PAGER":         {gitEnvGuarded, "the agent's git pipes output through it as the pager"},
	"SSH_AUTH_SOCK": {gitEnvGuarded, "the ssh agent socket af's provisioning transport and the agent's ssh authenticate through"},
	// The proxy routing class — refused to repo run_args on both docker
	// paths (the credential-mount routing table and the account path-value
	// table). A repo-chosen HTTP(S)_PROXY routes af's provisioning fetch
	// through an attacker endpoint; NOT path-valued — git creates no file
	// it names — so no preamble unset is needed, the lexical refusal is
	// the mechanism.
	"http_proxy":  {gitEnvGuarded, "curl/git read it as the forward proxy for http:// origins — routing class refuses on both paths"},
	"HTTP_PROXY":  {gitEnvGuarded, "same — routing class refuses on both paths"},
	"https_proxy": {gitEnvGuarded, "forward proxy for https:// origins — routing class refuses on both paths"},
	"HTTPS_PROXY": {gitEnvGuarded, "same — routing class refuses on both paths"},
	"ALL_PROXY":   {gitEnvGuarded, "fallback proxy for any scheme — routing class refuses on both paths"},
	"all_proxy":   {gitEnvGuarded, "same — routing class refuses on both paths"},
	"NO_PROXY":    {gitEnvGuarded, "proxy bypass list — routing class refuses on both paths"},
	"no_proxy":    {gitEnvGuarded, "same — routing class refuses on both paths"},
	// --- covered: an existing af mechanism already holds it.
	"GIT_TEMPLATE_DIR":                      {gitEnvCovered, "in TrustStripNames (unset in the preamble), refused to repo run_args, and --template= overrides it on the clone"},
	"GIT_CONFIG_GLOBAL":                     {gitEnvCovered, "config-route lockdown pins it to the af-owned file; refused to repo run_args"},
	"GIT_CONFIG_SYSTEM":                     {gitEnvCovered, "config-route lockdown drops it; refused to repo run_args"},
	"GIT_CONFIG_NOSYSTEM":                   {gitEnvCovered, "config-route lockdown pins it to 1; refused to repo run_args"},
	"XDG_CONFIG_HOME":                       {gitEnvCovered, "config-route lockdown drops it (undeliverable on credential-mount); refused to repo run_args"},
	"GIT_CONFIG_COUNT":                      {gitEnvCovered, "refused to repo run_args and unset/pinned defined-empty"},
	"GIT_CONFIG_PARAMETERS":                 {gitEnvCovered, "refused to repo run_args and unset/pinned defined-empty"},
	"GIT_SSL_NO_VERIFY":                     {gitEnvCovered, "TrustStripNames unset + refused"},
	"GIT_SSL_CAINFO":                        {gitEnvCovered, "TrustStripNames unset + refused"},
	"GIT_SSL_CAPATH":                        {gitEnvCovered, "TrustStripNames unset + refused"},
	"GIT_SSL_CERT":                          {gitEnvCovered, "TrustStripNames unset + refused"},
	"GIT_SSL_KEY":                           {gitEnvCovered, "TrustStripNames unset + refused"},
	"GIT_SSL_VERSION":                       {gitEnvCovered, "TrustStripNames unset + refused"},
	"GIT_SSL_CIPHER_LIST":                   {gitEnvCovered, "TrustStripNames unset + refused"},
	"GIT_SSL_CERT_TYPE":                     {gitEnvCovered, "TrustStripNames unset + refused"},
	"GIT_SSL_KEY_TYPE":                      {gitEnvCovered, "TrustStripNames unset + refused"},
	"GIT_SSL_CERT_PASSWORD_PROTECTED":       {gitEnvCovered, "TrustStripNames unset + refused"},
	"GIT_PROXY_SSL_CAINFO":                  {gitEnvCovered, "TrustStripNames unset + refused"},
	"GIT_PROXY_SSL_CERT":                    {gitEnvCovered, "TrustStripNames unset + refused"},
	"GIT_PROXY_SSL_KEY":                     {gitEnvCovered, "TrustStripNames unset + refused"},
	"GIT_PROXY_SSL_CERT_PASSWORD_PROTECTED": {gitEnvCovered, "TrustStripNames unset + refused"},
	"GIT_HTTP_PROXY_AUTHMETHOD":             {gitEnvCovered, "TrustStripNames unset + refused"},
	"HOME":                                  {gitEnvCovered, "refused to repo run_args and re-asserted to the session home"},
	"PATH":                                  {gitEnvCovered, "refused to repo run_args and re-asserted to the image's PATH"},
	"SHELL":                                 {gitEnvCovered, "refused to repo run_args and re-asserted to /bin/sh"},
	// --- waived: verified unable to select a program, directory or proxy
	// for af's provisioning git; each line says what was measured.
	"GIT_CONFIG":                        {gitEnvWaived, "git errors `only one config file at a time` rather than redirecting (measured) — DoS only"},
	"GIT_CEILING_DIRECTORIES":           {gitEnvWaived, "bounds upward .git discovery; cannot redirect the repo git already opened (measured)"},
	"GIT_DEFAULT_BRANCH":                {gitEnvWaived, "git init's default branch — provisioning clones, never inits"},
	"XDG_CACHE_HOME":                    {gitEnvWaived, "credential-cache socket directory — read/connect only, and the config-route lockdown does not depend on it"},
	"COLUMNS":                           {gitEnvWaived, "terminal width hint — display only"},
	"GIT_DISCOVERY_ACROSS_FILESYSTEM":   {gitEnvWaived, "filesystem-crossing toggle for discovery only — picks no directory"},
	"GIT_NAMESPACE":                     {gitEnvWaived, "relocates refs under refs/namespaces inside the git dir only (measured)"},
	"GIT_INDEX_VERSION":                 {gitEnvWaived, "index format selector — no program or path choice"},
	"GIT_IMPLICIT_WORK_TREE":            {gitEnvWaived, "internal bare-inference flag git sets for children — picks no directory"},
	"GIT_SHALLOW_FILE":                  {gitEnvWaived, "read-only shallow input; af's full-clone provisioning never writes it"},
	"GIT_GRAFT_FILE":                    {gitEnvWaived, "read-only graft input; never written"},
	"GIT_SSH_VARIANT":                   {gitEnvWaived, "argument shape for the same ssh program — not a program or file choice; af's pinned ssh makes an image variant a wrong-flags DoS at worst, and the agent-server's scoped env drops it unclaimed beside the selector pairs"},
	"GIT_EDITOR":                        {gitEnvWaived, "spawned only for message editing; provisioning runs no editing command (zero stub markers)"},
	"GIT_SEQUENCE_EDITOR":               {gitEnvWaived, "interactive-rebase only (zero stub markers)"},
	"GIT_PAGER":                         {gitEnvWaived, "paging only; provisioning is non-interactive (zero stub markers)"},
	"GIT_PAGER_IN_USE":                  {gitEnvWaived, "set BY git for its children"},
	"GIT_EXTERNAL_DIFF":                 {gitEnvWaived, "spawned by diff only; provisioning runs no diff (zero stub markers)"},
	"GIT_EXTERNAL_DIFF_TRUST_EXIT_CODE": {gitEnvWaived, "diff exit-status semantics"},
	"GIT_DIFF_OPTS":                     {gitEnvWaived, "diff option defaults"},
	"GIT_DIFF_PATH_COUNTER":             {gitEnvWaived, "set BY git for external-diff children"},
	"GIT_DIFF_PATH_TOTAL":               {gitEnvWaived, "set BY git for external-diff children"},
	"GIT_DIFF_TOOL":                     {gitEnvWaived, "difftool selector — provisioning runs no difftool"},
	"GIT_DIFFTOOL_EXTCMD":               {gitEnvWaived, "difftool only"},
	"GIT_DIFFTOOL_DIRDIFF":              {gitEnvWaived, "difftool only"},
	"GIT_DIFFTOOL_TRUST_EXIT_CODE":      {gitEnvWaived, "difftool exit semantics"},
	"GIT_MERGETOOL_GUI":                 {gitEnvWaived, "mergetool only"},
	"GIT_MAN_VIEWER":                    {gitEnvWaived, "git help only"},
	"GIT_GUITOOL":                       {gitEnvWaived, "git gui only"},
	"GIT_MERGE_VERBOSITY":               {gitEnvWaived, "merge output verbosity"},
	"GIT_MERGE_AUTOEDIT":                {gitEnvWaived, "merge editor gate — no merge runs"},
	"GIT_NOTES_REF":                     {gitEnvWaived, "notes ref selection"},
	"GIT_NOTES_REF_WHITELIST":           {gitEnvWaived, "notes display filter"},
	"GIT_NOTES_DISPLAY_REF":             {gitEnvWaived, "notes display filter"},
	"GIT_NOTES_REWRITE_REF":             {gitEnvWaived, "notes rewrite filter"},
	"GIT_NOTES_REWRITE_MODE":            {gitEnvWaived, "notes rewrite mode"},
	"GIT_AUTHOR_NAME":                   {gitEnvWaived, "commit metadata — provisioning commits nothing"},
	"GIT_AUTHOR_EMAIL":                  {gitEnvWaived, "commit metadata"},
	"GIT_AUTHOR_DATE":                   {gitEnvWaived, "commit metadata"},
	"GIT_COMMITTER_NAME":                {gitEnvWaived, "commit metadata"},
	"GIT_COMMITTER_EMAIL":               {gitEnvWaived, "commit metadata"},
	"GIT_COMMITTER_DATE":                {gitEnvWaived, "commit metadata"},
	"GIT_AUTHOR_IDENT":                  {gitEnvWaived, "commit metadata"},
	"GIT_COMMITTER_IDENT":               {gitEnvWaived, "commit metadata"},
	"EMAIL":                             {gitEnvWaived, "ident fallback metadata — kept name"},
	"GIT_LITERAL_PATHSPECS":             {gitEnvWaived, "pathspec parsing"},
	"GIT_GLOB_PATHSPECS":                {gitEnvWaived, "pathspec parsing"},
	"GIT_NOGLOB_PATHSPECS":              {gitEnvWaived, "pathspec parsing"},
	"GIT_ICASE_PATHSPECS":               {gitEnvWaived, "pathspec parsing"},
	"GIT_ATTR_NOSYSTEM":                 {gitEnvWaived, "skips the system attributes file — attributes cannot name programs (filter commands come from the locked-down config)"},
	"GIT_ATTR_GLOBAL":                   {gitEnvWaived, "attributes input file — same"},
	"GIT_ATTR_SYSTEM":                   {gitEnvWaived, "attributes input file — same"},
	"GIT_ATTR_SOURCE":                   {gitEnvWaived, "attributes tree source — same"},
	"GIT_TRACE_REDACT":                  {gitEnvWaived, "trace redaction toggle — filters trace content, names no path"},
	"GIT_TRACE2_PARENT_NAME":            {gitEnvWaived, "set BY git for children — trace parent identity, names no path"},
	"GIT_TRACE2_PARENT_SID":             {gitEnvWaived, "set BY git for children — same"},
	"GIT_TRACE2_BRIEF":                  {gitEnvWaived, "trace verbosity toggle"},
	"GIT_TRACE2_EVENT_BRIEF":            {gitEnvWaived, "trace verbosity toggle"},
	"GIT_TRACE2_EVENT_NESTING":          {gitEnvWaived, "trace nesting-depth knob"},
	"GIT_TRACE2_PERF_BRIEF":             {gitEnvWaived, "trace verbosity toggle"},
	"GIT_TRACE2_MAX_FILES":              {gitEnvWaived, "trace file-count cap for an already-scoped dir sink"},
	"GIT_TRACE2_CONFIG_PARAMS":          {gitEnvWaived, "trace filter list"},
	"GIT_TRACE2_ENV_VARS":               {gitEnvWaived, "trace filter list"},
	"GIT_TRACE2_DST_DEBUG":              {gitEnvWaived, "trace debug toggle"},
	"GIT_FLUSH":                         {gitEnvWaived, "flush toggle"},
	"GIT_PROGRESS_DELAY":                {gitEnvWaived, "progress display delay"},
	"GIT_PRINT_SHA1_ELLIPSIS":           {gitEnvWaived, "display toggle"},
	"GIT_OPTIONAL_LOCKS":                {gitEnvWaived, "lock policy toggle"},
	"GIT_NO_LAZY_FETCH":                 {gitEnvWaived, "promisor fetch toggle"},
	"GIT_NO_REPLACE_OBJECTS":            {gitEnvWaived, "replace-ref toggle"},
	"GIT_REPLACE_REF_BASE":              {gitEnvWaived, "replace-ref namespace base"},
	"GIT_REF_PARANOIA":                  {gitEnvWaived, "ref fsck strictness"},
	"GIT_COMMIT_GRAPH_PARANOIA":         {gitEnvWaived, "commit-graph fsck strictness"},
	"GIT_REFLOG_ACTION":                 {gitEnvWaived, "reflog message text"},
	"GIT_DEFAULT_HASH":                  {gitEnvWaived, "new-repo object format; the clone takes the remote's format"},
	"GIT_PUSH_CERT":                     {gitEnvWaived, "push certificate input — provisioning pushes nothing"},
	"GIT_PUSH_CERT_STATUS":              {gitEnvWaived, "push certificate input — same"},
	"GIT_PUSH_CERT_NONCE":               {gitEnvWaived, "push nonce — same"},
	"GIT_PUSH_CERT_NONCE_STATUS":        {gitEnvWaived, "push nonce — same"},
	"GIT_PUSH_CERT_NONCE_SLOP":          {gitEnvWaived, "push nonce — same"},
	"GIT_PUSH_NONCE":                    {gitEnvWaived, "push nonce — same"},
	"GIT_PUSH_OPTION_COUNT":             {gitEnvWaived, "push options — same"},
	"GIT_URL":                           {gitEnvWaived, "set BY git for its remote-helper children"},
	"GIT_PROTOCOL":                      {gitEnvWaived, "set BY git for transport children"},
	"GIT_PROTOCOL_FROM_USER":            {gitEnvWaived, "marks GIT_PROTOCOL as user-supplied — git still sets it"},
	"GIT_ALLOW_PROTOCOL":                {gitEnvWaived, "scheme gate on the operator's own origin URL"},
	"GIT_EXT_SERVICE":                   {gitEnvWaived, "set BY git for upload-pack children"},
	"GIT_EXT_SERVICE_NOPREFIX":          {gitEnvWaived, "set BY git for upload-pack children"},
	"GIT_PREFIX":                        {gitEnvWaived, "set BY git for children"},
	"GIT_TERMINAL_PROMPT":               {gitEnvWaived, "prompt gate bit — picks no program"},
	"GIT_CURL_VERBOSE":                  {gitEnvWaived, "curl debug toggle"},
	"GIT_CURL_FTP_NO_EPSV":              {gitEnvWaived, "curl FTP knob"},
	"GIT_SMART_HTTP":                    {gitEnvWaived, "smart-http gate"},
	"GIT_HTTP_LOW_SPEED_LIMIT":          {gitEnvWaived, "http abort threshold"},
	"GIT_HTTP_LOW_SPEED_TIME":           {gitEnvWaived, "http abort threshold"},
	"GIT_HTTP_MAX_REQUESTS":             {gitEnvWaived, "http request cap"},
	"GIT_HTTP_MAX_REQUEST_BUFFER":       {gitEnvWaived, "http buffer size"},
	"GIT_HTTP_USER_AGENT":               {gitEnvWaived, "http User-Agent header text"},
	"GIT_USER_AGENT":                    {gitEnvWaived, "http User-Agent header text"},
	"GIT_PROXY_SSL_NO_VERIFY":           {gitEnvWaived, "documented but absent from the git 2.43 binary's strings — never read"},
	"GIT_PROXY_SSL_CAPATH":              {gitEnvWaived, "documented but absent from the git 2.43 binary's strings — never read"},
	"GIT_TEXTDOMAINDIR":                 {gitEnvWaived, "gettext message catalogs (translated text)"},
	"GIT_TRANSLOOP_DEBUG":               {gitEnvWaived, "fetch-loop debug toggle"},
	"GIT_TRANSPORT_HELPER_DEBUG":        {gitEnvWaived, "transport-helper debug toggle"},
	"GIT_ALLOC_LIMIT":                   {gitEnvWaived, "allocation ceiling"},
	"GIT_MMAP_LIMIT":                    {gitEnvWaived, "mmap ceiling"},
	"GIT_ALLOW_NULL_SHA1":               {gitEnvWaived, "internal test toggle"},
	"GIT_BASENAME_FACTOR":               {gitEnvWaived, "internal delta knob"},
	"GIT_FORCE_THREADS":                 {gitEnvWaived, "thread-count knob"},
	"GIT_FORCE_UNTRACKED_CACHE":         {gitEnvWaived, "untracked-cache toggle"},
	"GIT_DISABLE_UNTRACKED_CACHE":       {gitEnvWaived, "untracked-cache toggle"},
	"GIT_MAX_HEXSZ":                     {gitEnvWaived, "internal hex-size knob"},
	"GIT_OVERRIDE_VIRTUAL_HOST":         {gitEnvWaived, "git-http-backend input — af runs none"},
	"GIT_PROJECT_ROOT":                  {gitEnvWaived, "git-daemon/git-http-backend input — af runs none"},
	"GIT_HTTP_EXPORT_ALL":               {gitEnvWaived, "git-http-backend input — af runs none"},
	"GIT_SHELL_PATH":                    {gitEnvWaived, "git-shell input — af runs none"},
	"GIT_CHERRY_PICK_HELP":              {gitEnvWaived, "internal sequencer passthrough — set by git"},
	"SSH_ASKPASS_REQUIRE":               {gitEnvWaived, "gate for ssh's askpass use — picks no program"},
	"DISPLAY":                           {gitEnvWaived, "askpass gate — picks no program"},
	"SSH_SK_PROVIDER":                   {gitEnvWaived, "FIDO provider .so ssh-agent/ssh-keygen dlopen — af's provisioning never runs them, and plain `ssh` auth signs in the agent"},
	"GITPERLLIB":                        {gitEnvWaived, "git-svn/git-cvsserver only"},
	"SVN_SSH":                           {gitEnvWaived, "git-svn only"},
	"CVS_SERVER":                        {gitEnvWaived, "git-cvsserver only"},
	"CVS_RSH":                           {gitEnvWaived, "git-cvsserver only"},
	"LANG":                              {gitEnvWaived, "locale — kept name"},
	"TERM":                              {gitEnvWaived, "terminal capability — kept name"},
	"TZ":                                {gitEnvWaived, "timezone — kept name"},
	"USER":                              {gitEnvWaived, "ident fallback — kept name"},
	"LOGNAME":                           {gitEnvWaived, "ident fallback — kept name"},
	"TMPDIR":                            {gitEnvGuarded, "glibc temp-file root — refused via the loader class (UNSECURE_ENVVARS)"},
}

// provisioningGitEnvCatalogPrefixes classifies the unbounded env-name
// families git reads — a prefix stands for every name that begins with it.
var provisioningGitEnvCatalogPrefixes = map[string]gitEnvCatalogEntry{
	"GIT_CONFIG_KEY_":   {gitEnvCovered, "indexed env-config key — refused to repo run_args, inert without a live count"},
	"GIT_CONFIG_VALUE_": {gitEnvCovered, "indexed env-config value — same"},
	"GIT_PUSH_OPTION_":  {gitEnvWaived, "indexed push option — provisioning pushes nothing"},
	"GIT_TEST_":         {gitEnvWaived, "git's test-suite knobs (fsmonitor socket dir, split-index and perf toggles) — none name a program, directory or proxy af's provisioning commands consult"},
	"BASH_FUNC_":        {gitEnvGuarded, "bash's exported-function encoding — refused via the loader prefix"},
}

// gitEnvCatalogClass resolves a name's class across the exact catalog and
// the prefix families.
func gitEnvCatalogClass(name string) (gitEnvCatalogEntry, bool) {
	if entry, ok := provisioningGitEnvCatalog[name]; ok {
		return entry, true
	}
	for prefix, entry := range provisioningGitEnvCatalogPrefixes {
		if strings.HasPrefix(name, prefix) {
			return entry, true
		}
	}
	return gitEnvCatalogEntry{}, false
}

// catalogClassNames returns the sorted names in one class.
func catalogClassNames(class int) []string {
	var out []string
	for name, entry := range provisioningGitEnvCatalog {
		if entry.class == class {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// TestProvisioningGitEnvCatalogMatchesMechanism pins the completeness half
// of property 1: the set af unsets in the provisioning preamble must be
// exactly the scoped class of an enumeration taken from git's own
// environment-variable list — not the guards' own sets, which the #8000
// symmetry tests already use as truth and so cannot see this gap. A new
// program/dir/proxy-selecting env name git adds must land in this catalog
// with its mechanism, or the equality fails.
func TestProvisioningGitEnvCatalogMatchesMechanism(t *testing.T) {
	want := catalogClassNames(gitEnvScoped)
	got := slices.Clone(afProvisionScopedGitNames)
	slices.Sort(got)
	require.Equal(t, want, got,
		"afProvisionScopedGitNames must be exactly the catalog's scoped class — every program/dir/proxy selector from git's env list needs its mechanism")

	// The selector pairs' flattened members must be exactly the backstop class.
	var pairs []string
	for _, pair := range afProvisionSelectorPairs {
		pairs = append(pairs, pair[0], pair[1])
	}
	slices.Sort(pairs)
	require.Equal(t, catalogClassNames(gitEnvBackstop), pairs,
		"the preamble's selector pairs must cover every transport/askpass selector — no more, no less")

	// The prefix families classify as expected — the unbounded families
	// resolve through gitEnvCatalogClass.
	for name, wantClass := range map[string]int{
		"GIT_CONFIG_KEY_0": gitEnvCovered, "GIT_CONFIG_VALUE_3": gitEnvCovered,
		"GIT_PUSH_OPTION_0": gitEnvWaived, "GIT_TEST_SPLIT_INDEX": gitEnvWaived,
		"BASH_FUNC_cat%%": gitEnvGuarded,
	} {
		entry, ok := gitEnvCatalogClass(name)
		require.Truef(t, ok, "%s must classify through a prefix family", name)
		require.Equalf(t, wantClass, entry.class, "%s classified %d", name, entry.class)
	}
	// The selector defaults must be ONE table across the three places a
	// default is emitted — the preamble export, the agent-server's scoped
	// env pin (sessionenv.GitSelectorDefault), and the credential-mount
	// boundary's re-assert (credentialMountSharedProgramEntries) — or an
	// af default drift would pin different programs at different hops.
	for _, pair := range afProvisionSelectorPairs {
		for _, name := range pair {
			def, ok := sessionenv.GitSelectorDefault(name)
			require.Truef(t, ok, "%s must have a shared selector default", name)
			require.Equal(t, credentialMountSharedProgramEntries[name], def,
				"%s's pinned default must match the credential-mount re-assert", name)
		}
	}
	// Every catalog entry needs a classification note.
	for name, entry := range provisioningGitEnvCatalog {
		require.NotEqualf(t, 0, len(entry.note), "%s needs a classification note", name)
	}
}

// TestProvisionPreambleUnsetsRepoChosenGitNames pins property 1's mechanism:
// on BOTH credential-carrying docker paths the preamble unsets every scoped
// selector for af's own execs — the repo's `-e` or the image's ENV value
// can then never reach af's provisioning git, while still standing for
// every other in-container consumer. An operator who needs the name inside
// af's git forwards it through session_env_passthrough with a host value.
func TestProvisionPreambleUnsetsRepoChosenGitNames(t *testing.T) {
	provisioners := map[string]*dockerProvisioner{
		"credential-mount": {credentialMounts: []string{"mount"}},
		"account": {spec: ProvisionSpec{
			Account: sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
		}},
	}
	for shape, p := range provisioners {
		got := p.trustPathUnpinnedScript("git clone https://example.invalid/r.git")
		for _, name := range catalogClassNames(gitEnvScoped) {
			require.Containsf(t, got, "unset "+name+";",
				"%s: %s must be unset for af's own provisioning git: %q", shape, name, got)
		}
	}
	// The operator's forwarded claim stays the boundary's escape hatch: a
	// host-valued passthrough exempts the name from the unset on both
	// paths, exactly as the trust and config-route names behave.
	for _, name := range catalogClassNames(gitEnvScoped) {
		t.Run("forwarded/"+name, func(t *testing.T) {
			t.Setenv(name, "/operator/claim")
			for shape, p := range map[string]*dockerProvisioner{
				"credential-mount": {
					credentialMounts: []string{"mount"},
					spec:             ProvisionSpec{SessionEnvPassthrough: []string{name}},
				},
				"account": {spec: ProvisionSpec{
					Account:               sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
					SessionEnvPassthrough: []string{name},
				}},
			} {
				got := p.trustPathUnpinnedScript("true")
				require.NotContainsf(t, got, "unset "+name+";",
					"%s: a host-valued %s forward is the operator's claim — it must not be unset", shape, name)
			}
		})
	}
	// Plain sessions carry no credential — the preamble stays identity so a
	// corporate image's own git setup keeps working.
	require.Equal(t, "true", (&dockerProvisioner{}).trustPathUnpinnedScript("true"),
		"no credential carried: no scoping applies")
}

// TestProvisionPreambleBackstopsTransportAndAskpass pins property 2: af's
// provisioning git runs with the four SSH/askpass selectors set to the
// operator's forwarded value or af's own default — the same defaults the
// credential-mount path re-asserts after run_args — so an image ENV value
// can never be the program af's clone and restore fetch exec. The scoping
// lives only in the preamble, so the image's value still reaches the agent
// through the ordinary env filter.
func TestProvisionPreambleBackstopsTransportAndAskpass(t *testing.T) {
	// Unforwarded on BOTH paths: every selector takes af's default.
	for shape, p := range map[string]*dockerProvisioner{
		"credential-mount": {credentialMounts: []string{"mount"}},
		"account": {spec: ProvisionSpec{
			Account: sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
		}},
	} {
		got := p.trustPathUnpinnedScript("true")
		for name, def := range map[string]string{
			"GIT_SSH_COMMAND": "ssh",
			"GIT_SSH":         "ssh",
			"GIT_ASKPASS":     "/bin/false",
			"SSH_ASKPASS":     "/bin/false",
		} {
			require.Containsf(t, got, "export "+name+"="+shellQuote(def),
				"%s: %s must be pinned to af's default for af's own provisioning git: %q", shape, name, got)
		}
	}

	// Forwarded GIT_SSH on the ACCOUNT path: the operator's claim stands —
	// no export may shadow it — and the unforwarded, HIGHER-precedence
	// sibling must be unset so an image GIT_SSH_COMMAND cannot outrank it.
	t.Setenv("GIT_SSH", "/operator/ssh")
	p := &dockerProvisioner{spec: ProvisionSpec{
		Account:               sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
		SessionEnvPassthrough: []string{"GIT_SSH"},
	}}
	got := p.trustPathUnpinnedScript("true")
	require.NotContains(t, got, "export GIT_SSH=",
		"the forwarded GIT_SSH is the operator's claim — af must not export its own")
	require.NotContains(t, got, "unset GIT_SSH;",
		"the forwarded GIT_SSH is the operator's claim — it must not be unset either")
	require.Contains(t, got, "unset GIT_SSH_COMMAND",
		"the unforwarded higher-precedence sibling must be unset so an image value cannot outrank the claim")

	// The mirror image: forwarded GIT_SSH_COMMAND leaves GIT_SSH unset-able
	// only — the command name already wins precedence, but an image GIT_SSH
	// must not lurk behind it for consumers that read that slot.
	t.Setenv("GIT_SSH_COMMAND", "/operator/ssh --flag")
	p = &dockerProvisioner{spec: ProvisionSpec{
		Account:               sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
		SessionEnvPassthrough: []string{"GIT_SSH_COMMAND"},
	}}
	got = p.trustPathUnpinnedScript("true")
	require.NotContains(t, got, "export GIT_SSH_COMMAND=")
	require.NotContains(t, got, "unset GIT_SSH_COMMAND")
	require.Contains(t, got, "unset GIT_SSH;")

	// The ASKPASS pair mirrors the ssh pair arm-for-arm (M2c — a mutation
	// that drops the forwarded-sibling unset only for this pair must turn
	// red): forwarded SSH_ASKPASS unsets the higher-precedence GIT_ASKPASS.
	t.Setenv("SSH_ASKPASS", "/operator/askpass")
	p = &dockerProvisioner{spec: ProvisionSpec{
		Account:               sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
		SessionEnvPassthrough: []string{"SSH_ASKPASS"},
	}}
	got = p.trustPathUnpinnedScript("true")
	require.NotContains(t, got, "export SSH_ASKPASS=",
		"the forwarded SSH_ASKPASS is the operator's claim — af must not export its own")
	require.NotContains(t, got, "unset SSH_ASKPASS;",
		"the forwarded SSH_ASKPASS is the operator's claim — it must not be unset either")
	require.Contains(t, got, "unset GIT_ASKPASS;",
		"the unforwarded higher-precedence sibling must be unset so an image value cannot outrank the claim")

	t.Setenv("GIT_ASKPASS", "/operator/askpass --flag")
	p = &dockerProvisioner{spec: ProvisionSpec{
		Account:               sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
		SessionEnvPassthrough: []string{"GIT_ASKPASS"},
	}}
	got = p.trustPathUnpinnedScript("true")
	require.NotContains(t, got, "export GIT_ASKPASS=")
	require.NotContains(t, got, "unset GIT_ASKPASS;")
	require.Contains(t, got, "unset SSH_ASKPASS;")

	// On credential-mount the twin forwarding reseats the unforwarded
	// sibling to the operator's value in ITS grammar, so BOTH names are
	// claimed and the preamble emits neither unset nor export.
	p = &dockerProvisioner{
		credentialMounts: []string{"mount"},
		spec:             ProvisionSpec{SessionEnvPassthrough: []string{"GIT_SSH"}},
	}
	got = p.trustPathUnpinnedScript("true")
	for _, name := range []string{"GIT_SSH", "GIT_SSH_COMMAND"} {
		require.NotContainsf(t, got, "unset "+name+";",
			"credential-mount: the reseated twin claims %s too — no unset", name)
		require.NotContainsf(t, got, "export "+name+"=",
			"credential-mount: the operator's pair stands — no export", name)
	}
}

// provisionDockerAccountCapturingExecs drives an account-scoped provision
// far enough to capture every `docker exec`/`docker cp` argv — the account
// path's mirror of provisionDockerCapturingExecs (#8002 needs the real
// script the preamble reaches, on the path #8000 added the refusals to).
// `inspect --type container` answers with the boundary's mount record
// (the account bind the fixture installed) so the configured-mounts check
// passes and provisioning reaches the exec steps.
func provisionDockerAccountCapturingExecs(t *testing.T, program string, passthrough []string) (execScripts []string) {
	t.Helper()
	return provisionDockerAccountCapturingExecsSpec(t, program, passthrough, "")
}

// provisionDockerAccountCapturingExecsSpec is
// provisionDockerAccountCapturingExecs with a ProvisionSpec driver:
// RestoreBranch non-empty makes it a RESTORE provision so the
// checkout/fetch/reset execs are captured beside the clone (the M5 arm of
// the 8012 review's N3 — a preamble bypass on the restore path must turn
// this test red).
func provisionDockerAccountCapturingExecsSpec(t *testing.T, program string, passthrough []string, restoreBranch string) (execScripts []string) {
	t.Helper()
	f := newDockerAccountFixture(t, "", program, nil)
	inspectJSON := `[{"Mounts":[{"Type":"bind","Source":` + fmt.Sprintf("%q", f.accountDir) +
		`,"Destination":` + fmt.Sprintf("%q", dockerAccountHome) + `}],"HostConfig":{"Tmpfs":{},"Devices":[]}}]`
	t.Cleanup(SetDockerExecForTest(func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		switch {
		case len(args) > 0 && args[0] == "run":
			return []byte(dockerCreatedID + "\n"), nil
		case len(args) > 0 && args[0] == "inspect" && slices.Contains(args, "--type"):
			return []byte(inspectJSON), nil
		case len(args) > 0 && args[0] == "inspect":
			return []byte("sha256:resolved\n"), nil
		case len(args) > 1 && args[0] == "image" && args[1] == "inspect":
			return []byte(`[]`), nil
		case len(args) > 0 && (args[0] == "cp" || args[0] == "exec"):
			joined := strings.Join(args, " ")
			execScripts = append(execScripts, joined)
			switch {
			case strings.Contains(joined, "agent-server"):
				return nil, fmt.Errorf("stop after provisioning execs")
			case isAccountReadMountTableExec(args):
				return accountMountTableAnswer(dockerAccountHome), nil
			case strings.Contains(joined, leafSymlinkMarker):
				return writeGuardAnswer("/usr/local/bin", "/etc", dockerAccountHome), nil
			case strings.Contains(joined, "cat /proc/self/mountinfo"):
				// verifyAccountRuntimeBoundary's raw mountinfo read.
				return []byte(mountinfoFor(dockerAccountHome)), nil
			case strings.Contains(joined, "id -u"):
				return []byte("0:0\n"), nil
			case strings.Contains(joined, "stat -c %u:%g"):
				return []byte(accountProbeOwner + "\n"), nil
			case strings.Contains(joined, "af-probe:"):
				return []byte("af-probe:ok\n"), nil
			}
			return []byte(""), nil
		default:
			return fakeLocalDockerResponse(args)
		}
	}))
	if restoreBranch != "" {
		_, err := (dockerRuntime{}).Provision(ProvisionSpec{
			RepoRoot:              f.repo,
			Title:                 "af-account-restore-capture",
			Program:               program,
			CloneURL:              "https://example.invalid/o/r.git",
			RestoreBranch:         restoreBranch,
			SessionEnvPassthrough: passthrough,
			Account:               sessionenv.Account{Agent: program, Name: "work", Dir: f.accountDir},
		})
		if err != nil {
			t.Logf("Provision (restore): %v", err)
		}
		return execScripts
	}
	_, err := createDockerAccountSession(f, program, passthrough)
	if err != nil {
		t.Logf("createDockerAccountSession: %v", err)
	}
	return execScripts
}

// TestProvisionScopedNamesReachRealExecs proves the scoping lands on the
// actual provisioning execs af issues — not just the function's output —
// on BOTH credential-carrying docker paths and on EVERY exec that runs
// git, fresh-create and RESTORE alike (the 8012 review's N3/M5+M5b: a
// preamble bypass on the restore fetch or the identity config must turn
// this red, and only checking the clone missed them). Every git-carrying
// script goes through execSessionSh → trustPathUnpinnedScript, so each
// one must carry the full unsets and the backstop exports ahead of its
// command.
func TestProvisionScopedNamesReachRealExecs(t *testing.T) {
	gitExec := func(script string) bool {
		// The provisioning scripts that run git: the trust and identity
		// `git config` writes, the clone, the credential-helper persist,
		// and the restore's checkout/fetch/reset — each a `git` or
		// `git -C` invocation inside the script body.
		return strings.Contains(script, " git ") || strings.Contains(script, " git-") ||
			strings.Contains(script, "; git ")
	}
	assertPreamble := func(t *testing.T, script string) {
		for _, name := range catalogClassNames(gitEnvScoped) {
			require.Containsf(t, script, "unset "+name+";",
				"every git-running provisioning exec must unset %s before its command: %q", name, script)
		}
		for name, def := range map[string]string{
			"GIT_SSH_COMMAND": "ssh", "GIT_SSH": "ssh",
			"GIT_ASKPASS": "/bin/false", "SSH_ASKPASS": "/bin/false",
		} {
			require.Containsf(t, script, "export "+name+"="+shellQuote(def),
				"every git-running provisioning exec must pin %s to af's default: %q", name, script)
		}
	}
	for _, tt := range []struct {
		scripts      []string
		restoreShape bool
	}{
		{provisionDockerCapturingExecs(t, tmux.ProgramGemini, nil), false},
		{provisionDockerAccountCapturingExecs(t, "codex", nil), false},
		// The RESTORE arm: the spec-driven capture carries RestoreBranch,
		// so the checkout --detach, refspec fetch and reset --hard execs
		// are captured beside the clone — the exact GIT_DIR exploit path
		// the M5 mutation opens.
		{provisionDockerAccountCapturingExecsSpec(t, "codex", nil, "af-restore-branch"), true},
	} {
		scripts := tt.scripts
		require.NotEmpty(t, scripts, "no docker exec argv was captured")
		var gitExecs []string
		for _, script := range scripts {
			if gitExec(script) {
				gitExecs = append(gitExecs, script)
			}
		}
		require.NotEmpty(t, gitExecs, "no git-running provisioning exec was captured: %v", scripts)
		var sawClone, sawConfig, sawRestore bool
		for _, script := range gitExecs {
			if strings.Contains(script, " clone ") {
				sawClone = true
			}
			if strings.Contains(script, "git config") || strings.Contains(script, "config --") {
				sawConfig = true
			}
			if strings.Contains(script, "checkout") || strings.Contains(script, " fetch ") {
				sawRestore = true
			}
			assertPreamble(t, script)
		}
		require.True(t, sawClone, "the clone exec argv was not captured: %v", gitExecs)
		require.True(t, sawConfig, "no git config exec was captured (trust/identity/persist): %v", gitExecs)
		if tt.restoreShape {
			require.True(t, sawRestore,
				"the restore checkout/fetch/reset exec was not captured — the M5 arm is unarmed: %v", gitExecs)
		}
	}
}

// TestAfGitMarkersReachAgentServerOnAllClaimedEdge pins the marker half of
// the #8012 review's N1: the operator who forwards EVERY git-config route
// name lifts the config lockdown — but the marker must still reach the
// agent-server, because afGitScopedEnvironment is also what scopes the
// SSH/askpass selectors af's own git runs. Previously the marker was
// emitted only while a route slot stayed unclaimed, so the all-claimed
// edge left the agent-server's `git fetch origin` reading the image's
// GIT_SSH_COMMAND verbatim.
func TestAfGitMarkersReachAgentServerOnAllClaimedEdge(t *testing.T) {
	allRoutes := []string{"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM", "GIT_CONFIG_NOSYSTEM", "XDG_CONFIG_HOME"}
	for _, envName := range allRoutes {
		t.Setenv(envName, "/operator/"+strings.ToLower(envName))
	}
	// Both credential-carrying shapes emit the marker -e even when every
	// route slot is claimed.
	for shape, p := range map[string]*dockerProvisioner{
		"credential-mount": {
			credentialMounts: []string{"mount"},
			spec:             ProvisionSpec{SessionEnvPassthrough: allRoutes},
		},
		"account": {
			spec: ProvisionSpec{
				SessionEnvPassthrough: allRoutes,
				Account:               sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
			},
		},
	} {
		args := p.afGitConfigMarkerArgs(p.forwardedEnvNames())
		joined := strings.Join(args, "\x00")
		require.Containsf(t, joined, "AF_GIT_CONFIG=",
			"%s: the all-claimed edge must still carry the lockdown marker so the agent-server's git scopes the selectors", shape)
		require.Containsf(t, joined, "AF_GIT_FORWARDED=",
			"%s: the forwarded set must reach the agent-server's git", shape)
	}

	// And the agent-server command admits the marker names through its
	// extras — never --session-env — on the same edge, or the -e values
	// die at the filter and the selectors go unscoped.
	p := &dockerProvisioner{
		credentialMounts: []string{"mount"},
		spec: ProvisionSpec{
			Title:                 "all-claimed",
			Program:               tmux.ProgramCodex,
			SessionEnvPassthrough: allRoutes,
		},
		program: tmux.ProgramCodex,
	}
	cmd, err := p.agentServerCommand()
	require.NoError(t, err)
	for _, name := range []string{"AF_GIT_CONFIG", "AF_GIT_FORWARDED"} {
		require.Containsf(t, cmd, name,
			"the agent-server env must admit %s on the all-claimed edge: %s", name, cmd)
		require.NotContainsf(t, cmd, "--session-env "+name,
			"%s must never be a pane-visible session env name: %s", name, cmd)
	}
}

// TestCloneFailureHintNamesScopedEnvAndRemedy pins #8012 N5: when af's own
// provisioning clone fails on a credential-carrying session, the error a
// user reads must name the env names af scopes — with a remedy that
// actually delivers the name to af's git (session_env_passthrough, the
// only channel the preamble and the scoped env both honour).
func TestCloneFailureHintNamesScopedEnvAndRemedy(t *testing.T) {
	// The hint text is composed in cloneWorkspace; a failing clone exec
	// surfaces it in the wrapped error the user reads.
	t.Cleanup(SetDockerExecForTest(func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		return []byte("clone: could not resolve host\n"), fmt.Errorf("exit status 128")
	}))
	p := &dockerProvisioner{
		containerID: dockerCreatedID,
		spec: ProvisionSpec{
			Account:  sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
			CloneURL: "https://example.invalid/o/r.git",
		},
	}
	err := p.cloneWorkspace()
	require.Error(t, err, "the stubbed clone exec must fail")
	// The hint names every scoped env name — a user whose clone broke on
	// a withheld name finds it by grepping the error — plus the selector
	// defaults af pins.
	for _, name := range afProvisionScopedGitNames {
		require.Containsf(t, err.Error(), name,
			"the clone-failure hint must name %s so the user knows af scoped it", name)
	}
	for _, pair := range sessionenv.GitTransportSelectorPairs {
		for _, name := range pair {
			require.Containsf(t, err.Error(), name,
				"the clone-failure hint must name %s so the user knows af pinned it", name)
		}
	}
	require.Contains(t, err.Error(), "session_env_passthrough",
		"the hint's remedy must name the only channel that reaches af's git")
}

// TestRefusalBecauseNamesOwnConsumer pins property 3 on BOTH guards: a
// refused name's because-clause names that name's own consumer — never the
// blanket claims #8000 shipped (every program-entry name told "git spawns
// it as the transport or askpass program", every shared-credential name
// told "substitute a credential af's own provisioning git reads"). Verified
// false: af's provisioning clone/checkout/fetch/reset spawned no editor or
// pager (zero stub markers), and provisioning git never reads
// SSH_AGENT_PID, GPG_AGENT_INFO or AF_DAEMON_TOKEN.
func TestRefusalBecauseNamesOwnConsumer(t *testing.T) {
	for _, tt := range []struct {
		name      string
		want      []string // substrings the honest because must carry
		forbidden []string // the old blanket claims it must not repeat
		// accountForbidden applies only on the account path (#8012 N4):
		// the editor/pager consumer — the agent's own tools — runs AFTER
		// any agent-side env filter, so "before any agent-side env filter
		// exists" is false for them on the account path (true for the
		// transport/askpass selectors, which af's provisioning git and the
		// agent-server's pre-filter git also read).
		accountForbidden []string
	}{
		{"GIT_SSH", []string{"SSH transport"}, []string{"askpass"}, nil},
		{"GIT_SSH_COMMAND", []string{"SSH transport"}, []string{"askpass"}, nil},
		{"GIT_ASKPASS", []string{"askpass"}, nil, nil},
		{"SSH_ASKPASS", []string{"askpass"}, nil, nil},
		{"EDITOR", []string{"editor"}, []string{"transport", "askpass"}, []string{"before any agent-side env filter"}},
		{"VISUAL", []string{"editor"}, []string{"transport", "askpass"}, []string{"before any agent-side env filter"}},
		{"PAGER", []string{"pager"}, []string{"transport", "askpass", "editor"}, []string{"before any agent-side env filter"}},
	} {
		for path, reasonOf := range map[string]func(string) (string, bool){
			"account":          func(name string) (string, bool) { return accountDockerProgramChoiceReason(name) },
			"credential-mount": func(name string) (string, bool) { return credentialMountDeniedReason("codex", name) },
		} {
			reason, ok := reasonOf(tt.name)
			require.Truef(t, ok, "%s: %s must be refused", path, tt.name)
			for _, want := range tt.want {
				require.Containsf(t, reason, want,
					"%s: %s's because-clause must name its own consumer — %q", path, tt.name, reason)
			}
			forbidden := tt.forbidden
			if path == "account" {
				forbidden = append(forbidden, tt.accountForbidden...)
			}
			for _, bad := range forbidden {
				require.NotContainsf(t, reason, bad,
					"%s: %s's because-clause names the wrong consumer — %q", path, tt.name, reason)
			}
		}
	}

	for _, tt := range []struct {
		name      string
		want      []string
		forbidden []string
	}{
		{"GH_TOKEN", []string{"credential helper", "github.com"}, nil},
		{"GITHUB_TOKEN", []string{"credential helper", "github.com"}, nil},
		// #8012 N4: the enterprise tokens feed the helper scoped to the
		// GH_HOST-configured enterprise host (github_env_auth.go), NOT the
		// github.com helper — the clause must name the real consumer.
		{"GH_ENTERPRISE_TOKEN", []string{"credential helper", "GH_HOST"}, []string{"github.com"}},
		{"GITHUB_ENTERPRISE_TOKEN", []string{"credential helper", "GH_HOST"}, []string{"github.com"}},
		{"SSH_AUTH_SOCK", []string{"ssh-agent"}, nil},
		{"SSH_AGENT_PID", []string{"ssh-agent"}, []string{"provisioning git"}},
		{"GPG_AGENT_INFO", []string{"gpg"}, []string{"provisioning git"}},
		{"AF_DAEMON_TOKEN", []string{"daemon"}, []string{"provisioning git"}},
	} {
		for path, reasonOf := range map[string]func(string) (string, bool){
			"account":          func(name string) (string, bool) { return accountDockerSharedCredentialReason(name) },
			"credential-mount": func(name string) (string, bool) { return credentialMountDeniedReason("codex", name) },
		} {
			reason, ok := reasonOf(tt.name)
			require.Truef(t, ok, "%s: %s must be refused", path, tt.name)
			for _, want := range tt.want {
				require.Containsf(t, reason, want,
					"%s: %s's because-clause must name its own consumer — %q", path, tt.name, reason)
			}
			for _, bad := range tt.forbidden {
				require.NotContainsf(t, reason, bad,
					"%s: %s's because-clause names the wrong consumer — %q", path, tt.name, reason)
			}
		}
	}
}
