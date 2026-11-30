package session

// #8002: repository-controlled docker.run_args env names could still choose
// which program, exec directory, repository directory, file sink or
// connect proxy af's own in-container provisioning git used, on both
// docker paths. af's provisioning execs inherit the RAW container env —
// no FilterForCommand hop — so the lexical guards cannot be the only
// boundary: the trustPathUnpinnedScript preamble is where the scoping
// lives. #8014's round-2 review (N6) showed a per-name denylist misses
// the GIT_TEST_* class, so the preamble is now an ALLOWLIST: each
// provisioning script re-execs under `env -i`, where af's own values,
// the operator's forwarded names and the kept PATH/HOME survive and
// every other image or repository name is absent. These tests pin three
// things:
//
//  1. A hand-maintained catalog of git 2.43's env surface plus the
//     library-read names the linked TLS/krb5/p11-kit/curl stacks read —
//     every entry classified by what the allowlist does with it. The
//     catalog is documentation of the mechanism, not the mechanism: a
//     name nobody enumerated is dropped anyway.
//  2. The selector backstop: GIT_SSH/GIT_SSH_COMMAND/GIT_ASKPASS/
//     SSH_ASKPASS run with the operator's forwarded value or af's own
//     default, scoped to af's provisioning execs so an image ENV value
//     still reaches the agent.
//  3. The replay tests: the REAL assembled provisioning scripts (clone,
//     restore fetch/checkout/reset, configureGit, trust, persist) run
//     under /bin/sh against a stub `git` that dumps its environment —
//     proving no poisoned ambient name survives the env -i wall and
//     every forwarded name does.

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/internal/sessionenv"
	"github.com/sachiniyer/agent-factory/session/tmux"
)

// gitEnvClass is the mechanism a classified env name gets for af's
// in-container provisioning git under the allowlist preamble (#8014 N6):
// every name that is not explicitly kept is absent from af's git unless
// the operator forwards it with a host value.
const (
	// gitEnvDropped — no image or repository value reaches af's
	// provisioning env unless the operator forwards it with a host
	// value. This is the allowlist's universal class: every name not in
	// a keep/pin/guard leg lands here, whether it was ever individually
	// enumerated or not — the note records why a forward of it is still
	// safe (or why it matters). Two af-owned shapes still land: af's
	// own -e NAME= boundary pins ride in defined-empty (af's value, and
	// for the classified members defined-empty is the inert shape —
	// Codex on #8014: dropping af's GIT_CONFIG_VALUE_0= while its
	// forwarded pair passed broke every git invocation), and the
	// trust-pin pair survives ambient-defined beside a live sibling.
	gitEnvDropped = iota
	// gitEnvPinned — af emits its own value for af's provisioning env
	// (af-computed: the selector defaults, the config-route slots af
	// owns, LC_ALL/GIT_TERMINAL_PROMPT); an operator forward of the name
	// passes the operator's value instead.
	gitEnvPinned
	// gitEnvKept — the ambient name passes verbatim (PATH, HOME).
	gitEnvKept
	// gitEnvGuarded — refused to repo run_args on BOTH docker paths; also
	// dropped from af's provisioning env unless forwarded. The real
	// consumer is the agent's own tools (verified: af's provisioning
	// clone, checkout --detach, fetch and reset never spawn it).
	gitEnvGuarded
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
// af's in-container provisioning git, PLUS the non-git names the linked
// libraries read (#8014 N7: the OPENSSL_*/SSLKEYLOG/KRB5_*/CURL_HOME
// family) and the ambient names the keep list passes. PLAIN STATEMENT
// (per the #8012 review's N3, kept honest after #8014 N8): this catalog
// is HAND-MAINTAINED, not enumerated — nothing program-generated ties it
// to git's own variable list. It was seeded from git 2.43's ENVIRONMENT
// VARIABLES section plus the env names the config, transport, askpass,
// template and ssh docs add (doc list cross-checked against the git-core
// binaries' strings), and a name git adds in a later release is
// invisible to the equality test until a human files it here — which is
// exactly why the mechanism is an allowlist and not this list: a missing
// name is dropped anyway. The equality it pins is catalog ↔ mechanism,
// not catalog ↔ git. Classifications were grounded in local runs:
// `env -i`, stub programs leaving marker files, a throwaway repository —
// never docs alone.
var provisioningGitEnvCatalog = map[string]gitEnvCatalogEntry{
	// --- scoped: a repo value chooses a program, directory or proxy af's
	// provisioning git uses, or names a file af's provisioning git
	// creates or appends; unset in the preamble, operator forward exempts.
	"GIT_EXEC_PATH":                    {gitEnvDropped, "git resolves every helper (ssh, git-remote-https, git-upload-pack) from this directory first — stub markers fired"},
	"GIT_DIR":                          {gitEnvDropped, "substitutes the repository dir the restore fetch/checkout open; the substitute's core.sshCommand then execs (stub fired)"},
	"GIT_COMMON_DIR":                   {gitEnvDropped, "same substitution for the shared git dir (stub fired with -C)"},
	"GIT_WORK_TREE":                    {gitEnvDropped, "redirects where checkout --detach/reset --hard write — repo files landed in the redirected dir (would be /af-account in af's shape)"},
	"GIT_INDEX_FILE":                   {gitEnvDropped, "relocates the index file checkout/reset write — a file write to a repo-chosen path"},
	"GIT_OBJECT_DIRECTORY":             {gitEnvDropped, "relocates the object store the fetch writes and checkout reads (objects landed there)"},
	"GIT_ALTERNATE_OBJECT_DIRECTORIES": {gitEnvDropped, "extends the object lookup path the same way"},
	"GIT_QUARANTINE_PATH":              {gitEnvDropped, "fetch honors it as the object staging dir (ref updates blocked)"},
	"GIT_PROXY_COMMAND":                {gitEnvDropped, "exec'd verbatim as the connect proxy for git:// origins (stub fired)"},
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
	"GIT_TRACE":                       {gitEnvDropped, "file created on a bare `git status` — path-valued sink (measured)"},
	"GIT_TRACE2":                      {gitEnvDropped, "file created on a bare `git status` — trace2 normal sink (measured)"},
	"GIT_TRACE_SETUP":                 {gitEnvDropped, "file created on `git status` (measured)"},
	"GIT_TRACE_PERFORMANCE":           {gitEnvDropped, "file created on `git status` (measured)"},
	"GIT_TRACE_REFS":                  {gitEnvDropped, "file created on `git status` (measured); ref updates write more"},
	"GIT_TRACE_SHALLOW":               {gitEnvDropped, "path-valued — created when a shallow event emits"},
	"GIT_TRACE_CURL":                  {gitEnvDropped, "path-valued — created when a curl exchange emits"},
	"GIT_TRACE_CURL_NO_DATA":          {gitEnvDropped, "path-valued — same, headers only"},
	"GIT_TRACE_PACK_ACCESS":           {gitEnvDropped, "path-valued — created on pack reads"},
	"GIT_TRACE_PACKET":                {gitEnvDropped, "path-valued — the reviewer's exploit: a packet trace lands every ref the origin carries, names included"},
	"GIT_TRACE_BARE":                  {gitEnvDropped, "path-valued (in the 2.43 binary's strings) — bare trace lines"},
	"GIT_TRACE_FSMONITOR":             {gitEnvDropped, "path-valued — fsmonitor events"},
	"GIT_TRACE_PACKFILE":              {gitEnvDropped, "path-valued — packfile indexing events"},
	"GIT_TRACE_WORKING_TREE_ENCODING": {gitEnvDropped, "path-valued — working-tree reencode events"},
	"GIT_TRACE2_EVENT":                {gitEnvDropped, "path- OR dir- OR af_unix-socket-valued — a file was created on `git status`, numbered files inside a directory target (measured)"},
	"GIT_TRACE2_PERF":                 {gitEnvDropped, "path-valued — file created on `git status` (measured)"},
	// GIT_REDIRECT_* name stdio files git opens for the children it
	// spawns — a path it creates wherever a spawn lacks an explicit fd
	// assignment (measured: the explicit-fd ssh spawn ignored them; the
	// unset costs nothing and closes every spawn shape af does not
	// enumerate).
	"GIT_REDIRECT_STDIN":  {gitEnvDropped, "child-stdin file path — opened where a spawn has no explicit fd"},
	"GIT_REDIRECT_STDOUT": {gitEnvDropped, "child-stdout file path — created where a spawn has no explicit fd"},
	"GIT_REDIRECT_STDERR": {gitEnvDropped, "child-stderr file path — created where a spawn has no explicit fd"},
	// --- backstop: the transport/askpass selectors af's provisioning git
	// runs with the operator's value or af's default.
	"GIT_SSH":         {gitEnvPinned, "SSH transport selector — second precedence"},
	"GIT_SSH_COMMAND": {gitEnvPinned, "SSH transport selector — first precedence"},
	"GIT_ASKPASS":     {gitEnvPinned, "askpass selector — first precedence"},
	"SSH_ASKPASS":     {gitEnvPinned, "askpass selector — second precedence"},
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
	// --- pinned: af emits its own value unless the operator forwards the
	// name (the config-route slots af owns, the prompt pins).
	"GIT_TEMPLATE_DIR":                      {gitEnvDropped, "dropped unless forwarded; refused to repo run_args, and --template= overrides it on the clone"},
	"GIT_CONFIG_GLOBAL":                     {gitEnvPinned, "config-route lockdown pins it to the af-owned file (or the claimed XDG redirect) unless forwarded; refused to repo run_args"},
	"GIT_CONFIG_SYSTEM":                     {gitEnvPinned, "config-route lockdown drops it unless forwarded; refused to repo run_args"},
	"GIT_CONFIG_NOSYSTEM":                   {gitEnvPinned, "config-route lockdown pins it to 1 unless forwarded; refused to repo run_args"},
	"XDG_CONFIG_HOME":                       {gitEnvPinned, "config-route lockdown drops it unless forwarded (undeliverable on credential-mount); refused to repo run_args"},
	"GIT_CONFIG_COUNT":                      {gitEnvDropped, "refused to repo run_args; absent from af's git unless forwarded"},
	"GIT_CONFIG_PARAMETERS":                 {gitEnvDropped, "refused to repo run_args; absent from af's git unless forwarded"},
	"LC_ALL":                                {gitEnvPinned, "af pins deterministic messages for its own git"},
	"GIT_TERMINAL_PROMPT":                   {gitEnvPinned, "af pins no tty prompts for its own git"},
	"GIT_SSL_NO_VERIFY":                     {gitEnvDropped, "TrustStripNames unset + refused"},
	"GIT_SSL_CAINFO":                        {gitEnvDropped, "TrustStripNames unset + refused"},
	"GIT_SSL_CAPATH":                        {gitEnvDropped, "TrustStripNames unset + refused"},
	"GIT_SSL_CERT":                          {gitEnvDropped, "TrustStripNames unset + refused"},
	"GIT_SSL_KEY":                           {gitEnvDropped, "TrustStripNames unset + refused"},
	"GIT_SSL_VERSION":                       {gitEnvDropped, "TrustStripNames unset + refused"},
	"GIT_SSL_CIPHER_LIST":                   {gitEnvDropped, "TrustStripNames unset + refused"},
	"GIT_SSL_CERT_TYPE":                     {gitEnvDropped, "TrustStripNames unset + refused"},
	"GIT_SSL_KEY_TYPE":                      {gitEnvDropped, "TrustStripNames unset + refused"},
	"GIT_SSL_CERT_PASSWORD_PROTECTED":       {gitEnvDropped, "TrustStripNames unset + refused"},
	"GIT_PROXY_SSL_CAINFO":                  {gitEnvDropped, "TrustStripNames unset + refused"},
	"GIT_PROXY_SSL_CERT":                    {gitEnvDropped, "TrustStripNames unset + refused"},
	"GIT_PROXY_SSL_KEY":                     {gitEnvDropped, "TrustStripNames unset + refused"},
	"GIT_PROXY_SSL_CERT_PASSWORD_PROTECTED": {gitEnvDropped, "TrustStripNames unset + refused"},
	"GIT_HTTP_PROXY_AUTHMETHOD":             {gitEnvDropped, "TrustStripNames unset + refused"},
	"HOME":                                  {gitEnvKept, "ambient verbatim — the exec's -e or the image's runtime home; refused to repo run_args and re-asserted to the session home"},
	"PATH":                                  {gitEnvKept, "ambient verbatim — the image's PATH every provisioning command resolves through; refused to repo run_args"},
	"SHELL":                                 {gitEnvDropped, "dropped unless forwarded; refused to repo run_args and re-asserted to /bin/sh for the agent"},
	// --- dropped: absent from af's provisioning env unless the operator
	// forwards the name — each was verified unable to select a program,
	// directory or proxy af's provisioning git uses even were one
	// forwarded; each line says what was measured.
	"GIT_CONFIG":                        {gitEnvDropped, "git errors `only one config file at a time` rather than redirecting (measured) — DoS only"},
	"GIT_CEILING_DIRECTORIES":           {gitEnvDropped, "bounds upward .git discovery; cannot redirect the repo git already opened (measured)"},
	"GIT_DEFAULT_BRANCH":                {gitEnvDropped, "git init's default branch — provisioning clones, never inits"},
	"XDG_CACHE_HOME":                    {gitEnvDropped, "credential-cache socket directory — read/connect only, and the config-route lockdown does not depend on it"},
	"COLUMNS":                           {gitEnvDropped, "terminal width hint — display only"},
	"GIT_DISCOVERY_ACROSS_FILESYSTEM":   {gitEnvDropped, "filesystem-crossing toggle for discovery only — picks no directory"},
	"GIT_NAMESPACE":                     {gitEnvDropped, "relocates refs under refs/namespaces inside the git dir only (measured)"},
	"GIT_INDEX_VERSION":                 {gitEnvDropped, "index format selector — no program or path choice"},
	"GIT_IMPLICIT_WORK_TREE":            {gitEnvDropped, "internal bare-inference flag git sets for children — picks no directory"},
	"GIT_SHALLOW_FILE":                  {gitEnvDropped, "read-only shallow input; af's full-clone provisioning never writes it"},
	"GIT_GRAFT_FILE":                    {gitEnvDropped, "read-only graft input; never written"},
	"GIT_SSH_VARIANT":                   {gitEnvDropped, "argument shape for the same ssh program — not a program or file choice; af's pinned ssh makes an image variant a wrong-flags DoS at worst, and the agent-server's scoped env drops it unclaimed beside the selector pairs"},
	"GIT_EDITOR":                        {gitEnvDropped, "spawned only for message editing; provisioning runs no editing command (zero stub markers)"},
	"GIT_SEQUENCE_EDITOR":               {gitEnvDropped, "interactive-rebase only (zero stub markers)"},
	"GIT_PAGER":                         {gitEnvDropped, "paging only; provisioning is non-interactive (zero stub markers)"},
	"GIT_PAGER_IN_USE":                  {gitEnvDropped, "set BY git for its children"},
	"GIT_EXTERNAL_DIFF":                 {gitEnvDropped, "spawned by diff only; provisioning runs no diff (zero stub markers)"},
	"GIT_EXTERNAL_DIFF_TRUST_EXIT_CODE": {gitEnvDropped, "diff exit-status semantics"},
	"GIT_DIFF_OPTS":                     {gitEnvDropped, "diff option defaults"},
	"GIT_DIFF_PATH_COUNTER":             {gitEnvDropped, "set BY git for external-diff children"},
	"GIT_DIFF_PATH_TOTAL":               {gitEnvDropped, "set BY git for external-diff children"},
	"GIT_DIFF_TOOL":                     {gitEnvDropped, "difftool selector — provisioning runs no difftool"},
	"GIT_DIFFTOOL_EXTCMD":               {gitEnvDropped, "difftool only"},
	"GIT_DIFFTOOL_DIRDIFF":              {gitEnvDropped, "difftool only"},
	"GIT_DIFFTOOL_TRUST_EXIT_CODE":      {gitEnvDropped, "difftool exit semantics"},
	"GIT_MERGETOOL_GUI":                 {gitEnvDropped, "mergetool only"},
	"GIT_MAN_VIEWER":                    {gitEnvDropped, "git help only"},
	"GIT_GUITOOL":                       {gitEnvDropped, "git gui only"},
	"GIT_MERGE_VERBOSITY":               {gitEnvDropped, "merge output verbosity"},
	"GIT_MERGE_AUTOEDIT":                {gitEnvDropped, "merge editor gate — no merge runs"},
	"GIT_NOTES_REF":                     {gitEnvDropped, "notes ref selection"},
	"GIT_NOTES_REF_WHITELIST":           {gitEnvDropped, "notes display filter"},
	"GIT_NOTES_DISPLAY_REF":             {gitEnvDropped, "notes display filter"},
	"GIT_NOTES_REWRITE_REF":             {gitEnvDropped, "notes rewrite filter"},
	"GIT_NOTES_REWRITE_MODE":            {gitEnvDropped, "notes rewrite mode"},
	"GIT_AUTHOR_NAME":                   {gitEnvDropped, "commit metadata — provisioning commits nothing"},
	"GIT_AUTHOR_EMAIL":                  {gitEnvDropped, "commit metadata"},
	"GIT_AUTHOR_DATE":                   {gitEnvDropped, "commit metadata"},
	"GIT_COMMITTER_NAME":                {gitEnvDropped, "commit metadata"},
	"GIT_COMMITTER_EMAIL":               {gitEnvDropped, "commit metadata"},
	"GIT_COMMITTER_DATE":                {gitEnvDropped, "commit metadata"},
	"GIT_AUTHOR_IDENT":                  {gitEnvDropped, "commit metadata"},
	"GIT_COMMITTER_IDENT":               {gitEnvDropped, "commit metadata"},
	"EMAIL":                             {gitEnvDropped, "ident fallback metadata — kept name"},
	"GIT_LITERAL_PATHSPECS":             {gitEnvDropped, "pathspec parsing"},
	"GIT_GLOB_PATHSPECS":                {gitEnvDropped, "pathspec parsing"},
	"GIT_NOGLOB_PATHSPECS":              {gitEnvDropped, "pathspec parsing"},
	"GIT_ICASE_PATHSPECS":               {gitEnvDropped, "pathspec parsing"},
	"GIT_ATTR_NOSYSTEM":                 {gitEnvDropped, "skips the system attributes file — attributes cannot name programs (filter commands come from the locked-down config)"},
	"GIT_ATTR_GLOBAL":                   {gitEnvDropped, "attributes input file — same"},
	"GIT_ATTR_SYSTEM":                   {gitEnvDropped, "attributes input file — same"},
	"GIT_ATTR_SOURCE":                   {gitEnvDropped, "attributes tree source — same"},
	"GIT_TRACE_REDACT":                  {gitEnvDropped, "trace redaction toggle — filters trace content, names no path"},
	"GIT_TRACE2_PARENT_NAME":            {gitEnvDropped, "set BY git for children — trace parent identity, names no path"},
	"GIT_TRACE2_PARENT_SID":             {gitEnvDropped, "set BY git for children — same"},
	"GIT_TRACE2_BRIEF":                  {gitEnvDropped, "trace verbosity toggle"},
	"GIT_TRACE2_EVENT_BRIEF":            {gitEnvDropped, "trace verbosity toggle"},
	"GIT_TRACE2_EVENT_NESTING":          {gitEnvDropped, "trace nesting-depth knob"},
	"GIT_TRACE2_PERF_BRIEF":             {gitEnvDropped, "trace verbosity toggle"},
	"GIT_TRACE2_MAX_FILES":              {gitEnvDropped, "trace file-count cap for an already-scoped dir sink"},
	"GIT_TRACE2_CONFIG_PARAMS":          {gitEnvDropped, "trace filter list"},
	"GIT_TRACE2_ENV_VARS":               {gitEnvDropped, "trace filter list"},
	"GIT_TRACE2_DST_DEBUG":              {gitEnvDropped, "trace debug toggle"},
	"GIT_FLUSH":                         {gitEnvDropped, "flush toggle"},
	"GIT_PROGRESS_DELAY":                {gitEnvDropped, "progress display delay"},
	"GIT_PRINT_SHA1_ELLIPSIS":           {gitEnvDropped, "display toggle"},
	"GIT_OPTIONAL_LOCKS":                {gitEnvDropped, "lock policy toggle"},
	"GIT_NO_LAZY_FETCH":                 {gitEnvDropped, "promisor fetch toggle"},
	"GIT_NO_REPLACE_OBJECTS":            {gitEnvDropped, "replace-ref toggle"},
	"GIT_REPLACE_REF_BASE":              {gitEnvDropped, "replace-ref namespace base"},
	"GIT_REF_PARANOIA":                  {gitEnvDropped, "ref fsck strictness"},
	"GIT_COMMIT_GRAPH_PARANOIA":         {gitEnvDropped, "commit-graph fsck strictness"},
	"GIT_REFLOG_ACTION":                 {gitEnvDropped, "reflog message text"},
	"GIT_DEFAULT_HASH":                  {gitEnvDropped, "new-repo object format; the clone takes the remote's format"},
	"GIT_PUSH_CERT":                     {gitEnvDropped, "push certificate input — provisioning pushes nothing"},
	"GIT_PUSH_CERT_STATUS":              {gitEnvDropped, "push certificate input — same"},
	"GIT_PUSH_CERT_NONCE":               {gitEnvDropped, "push nonce — same"},
	"GIT_PUSH_CERT_NONCE_STATUS":        {gitEnvDropped, "push nonce — same"},
	"GIT_PUSH_CERT_NONCE_SLOP":          {gitEnvDropped, "push nonce — same"},
	"GIT_PUSH_NONCE":                    {gitEnvDropped, "push nonce — same"},
	"GIT_PUSH_OPTION_COUNT":             {gitEnvDropped, "push options — same"},
	"GIT_URL":                           {gitEnvDropped, "set BY git for its remote-helper children"},
	"GIT_PROTOCOL":                      {gitEnvDropped, "set BY git for transport children"},
	"GIT_PROTOCOL_FROM_USER":            {gitEnvDropped, "marks GIT_PROTOCOL as user-supplied — git still sets it"},
	"GIT_ALLOW_PROTOCOL":                {gitEnvDropped, "scheme gate on the operator's own origin URL"},
	"GIT_EXT_SERVICE":                   {gitEnvDropped, "set BY git for upload-pack children"},
	"GIT_EXT_SERVICE_NOPREFIX":          {gitEnvDropped, "set BY git for upload-pack children"},
	"GIT_PREFIX":                        {gitEnvDropped, "set BY git for children"},
	"GIT_CURL_VERBOSE":                  {gitEnvDropped, "curl debug toggle"},
	"GIT_CURL_FTP_NO_EPSV":              {gitEnvDropped, "curl FTP knob"},
	"GIT_SMART_HTTP":                    {gitEnvDropped, "smart-http gate"},
	"GIT_HTTP_LOW_SPEED_LIMIT":          {gitEnvDropped, "http abort threshold"},
	"GIT_HTTP_LOW_SPEED_TIME":           {gitEnvDropped, "http abort threshold"},
	"GIT_HTTP_MAX_REQUESTS":             {gitEnvDropped, "http request cap"},
	"GIT_HTTP_MAX_REQUEST_BUFFER":       {gitEnvDropped, "http buffer size"},
	"GIT_HTTP_USER_AGENT":               {gitEnvDropped, "http User-Agent header text"},
	"GIT_USER_AGENT":                    {gitEnvDropped, "http User-Agent header text"},
	"GIT_PROXY_SSL_NO_VERIFY":           {gitEnvDropped, "documented but absent from the git 2.43 binary's strings — never read"},
	"GIT_PROXY_SSL_CAPATH":              {gitEnvDropped, "documented but absent from the git 2.43 binary's strings — never read"},
	"GIT_TEXTDOMAINDIR":                 {gitEnvDropped, "gettext message catalogs (translated text)"},
	"GIT_TRANSLOOP_DEBUG":               {gitEnvDropped, "fetch-loop debug toggle"},
	"GIT_TRANSPORT_HELPER_DEBUG":        {gitEnvDropped, "transport-helper debug toggle"},
	"GIT_ALLOC_LIMIT":                   {gitEnvDropped, "allocation ceiling"},
	"GIT_MMAP_LIMIT":                    {gitEnvDropped, "mmap ceiling"},
	"GIT_ALLOW_NULL_SHA1":               {gitEnvDropped, "internal test toggle"},
	"GIT_BASENAME_FACTOR":               {gitEnvDropped, "internal delta knob"},
	"GIT_FORCE_THREADS":                 {gitEnvDropped, "thread-count knob"},
	"GIT_FORCE_UNTRACKED_CACHE":         {gitEnvDropped, "untracked-cache toggle"},
	"GIT_DISABLE_UNTRACKED_CACHE":       {gitEnvDropped, "untracked-cache toggle"},
	"GIT_MAX_HEXSZ":                     {gitEnvDropped, "internal hex-size knob"},
	"GIT_OVERRIDE_VIRTUAL_HOST":         {gitEnvDropped, "git-http-backend input — af runs none"},
	"GIT_PROJECT_ROOT":                  {gitEnvDropped, "git-daemon/git-http-backend input — af runs none"},
	"GIT_HTTP_EXPORT_ALL":               {gitEnvDropped, "git-http-backend input — af runs none"},
	"GIT_SHELL_PATH":                    {gitEnvDropped, "git-shell input — af runs none"},
	"GIT_CHERRY_PICK_HELP":              {gitEnvDropped, "internal sequencer passthrough — set by git"},
	"SSH_ASKPASS_REQUIRE":               {gitEnvDropped, "gate for ssh's askpass use — picks no program"},
	"DISPLAY":                           {gitEnvDropped, "askpass gate — picks no program"},
	"SSH_SK_PROVIDER":                   {gitEnvDropped, "FIDO provider .so ssh-agent/ssh-keygen dlopen — af's provisioning never runs them, and plain `ssh` auth signs in the agent"},
	"GITPERLLIB":                        {gitEnvDropped, "git-svn/git-cvsserver only"},
	"SVN_SSH":                           {gitEnvDropped, "git-svn only"},
	"CVS_SERVER":                        {gitEnvDropped, "git-cvsserver only"},
	"CVS_RSH":                           {gitEnvDropped, "git-cvsserver only"},
	"LANG":                              {gitEnvDropped, "locale for af's git messages — LC_ALL pins over it anyway"},
	"TERM":                              {gitEnvDropped, "terminal capability — af's git is non-interactive"},
	"TZ":                                {gitEnvDropped, "timezone — ident timestamps only"},
	"USER":                              {gitEnvDropped, "ident fallback"},
	"LOGNAME":                           {gitEnvDropped, "ident fallback"},
	"TMPDIR":                            {gitEnvGuarded, "glibc temp-file root — refused via the loader class (UNSECURE_ENVVARS)"},
	// --- the N8 unassessed names, now classified. All dropped from af's
	// provisioning env unless forwarded; the notes say what git would do
	// with one.
	"GIT_COMMONDIR":          {gitEnvDropped, "rsync/git worktree plumbing alias for GIT_COMMON_DIR — absent from af's git unless forwarded"},
	"GIT_DIFFTOOL_PROMPT":    {gitEnvDropped, "difftool interaction toggle — provisioning never runs difftool"},
	"GIT_DIFFTOOL_NO_PROMPT": {gitEnvDropped, "difftool interaction toggle — provisioning never runs difftool"},
	"GIT_PUSH_CERT_KEY":      {gitEnvDropped, "gpg key id for push certs — provisioning pushes nothing"},
	"GIT_PUSH_CERT_SIGNER":   {gitEnvDropped, "gpg signer program for push certs — provisioning pushes nothing; absent unless forwarded regardless"},
	// --- N7: non-git names the linked libraries read (openssl, krb5,
	// p11-kit, curl) inside af's provisioning git process. The allowlist
	// covers them the same way — each is absent unless forwarded — which
	// is why they need no per-name ground beyond that.
	"SSL_CERT_FILE":          {gitEnvDropped, "openssl default CA file — absent unless the operator forwards the name itself; no image ENV or af blank may plant a trust root (#8017 N9); the image's platform store still applies"},
	"SSL_CERT_DIR":           {gitEnvDropped, "openssl default CA dir — same forwarded-only rule"},
	"OPENSSL_CONF":           {gitEnvDropped, "openssl config file — selects engines/modules git's TLS stack loads"},
	"OPENSSL_MODULES":        {gitEnvDropped, "openssl module search dir — same class"},
	"OPENSSL_ENGINES":        {gitEnvDropped, "openssl engine search dir — same class"},
	"SSLKEYLOGFILE":          {gitEnvDropped, "TLS session-key log file — a file-write sink inside the TLS stack"},
	"GNUTLS_KEYLOGFILE":      {gitEnvDropped, "gnutls session-key log — same class"},
	"KRB5_TRACE":             {gitEnvDropped, "krb5 trace sink file — same class"},
	"KRB5_CONFIG":            {gitEnvDropped, "krb5 config path — redirects realm/policy lookups"},
	"P11_KIT_SERVER_ADDRESS": {gitEnvDropped, "p11-kit PKCS#11 server socket — a connect target for smart-card modules"},
	"CURL_HOME":              {gitEnvDropped, "curl's .curlrc search root — git's http transport reads curlrc on some builds"},
}

// provisioningGitEnvCatalogPrefixes classifies the unbounded env-name
// families git reads — a prefix stands for every name that begins with it.
var provisioningGitEnvCatalogPrefixes = map[string]gitEnvCatalogEntry{
	"GIT_CONFIG_KEY_":   {gitEnvDropped, "indexed env-config key — refused to repo run_args, inert without a live count"},
	"GIT_CONFIG_VALUE_": {gitEnvDropped, "indexed env-config value — same"},
	"GIT_PUSH_OPTION_":  {gitEnvDropped, "indexed push option — provisioning pushes nothing"},
	"GIT_TEST_":         {gitEnvDropped, "git's test-suite knobs — NOT all harmless: release builds honor GIT_TEST_FSMONITOR as the core.fsmonitor hook (N6: index reads during the restore fetch/checkout exec'd it); the allowlist drops the whole class so members need no per-name ground"},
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

// TestProvisioningGitEnvCatalogMatchesMechanism pins the completeness
// half of property 1 under the ALLOWLIST mechanism: every env name in the
// catalog that is neither ambient-kept nor af-pinned must classify as
// dropped-or-guarded — i.e. absent from af's provisioning env unless the
// operator forwards it. The catalog is hand-maintained, not enumerated
// from git's own list (the allowlist is what makes a missing name safe:
// it is dropped anyway), so the equalities it pins are catalog ↔
// mechanism, not catalog ↔ git. A name git adds in a later release lands
// in the universal dropped class automatically; a human should still file
// it here when they notice, or the catalog drifts from the surface it
// documents.
func TestProvisioningGitEnvCatalogMatchesMechanism(t *testing.T) {
	// The ambient names af passes verbatim must be exactly the kept class.
	kept := slices.Clone(afProvisionKeepNames)
	slices.Sort(kept)
	require.Equal(t, catalogClassNames(gitEnvKept), kept,
		"afProvisionKeepNames must be exactly the catalog's kept class")

	// The pinned class must be exactly what the preamble emits af values
	// for: the selector pairs, the config-route names whose slots af
	// owns, and the LC_ALL/GIT_TERMINAL_PROMPT literals.
	var pinned []string
	for _, pair := range afProvisionSelectorPairs {
		pinned = append(pinned, pair[0], pair[1])
	}
	pinned = append(pinned, afGitConfigRouteNames...)
	pinned = append(pinned, "LC_ALL", "GIT_TERMINAL_PROMPT")
	slices.Sort(pinned)
	require.Equal(t, catalogClassNames(gitEnvPinned), pinned,
		"the catalog's pinned class must be exactly the names the preamble emits af values for")

	// The prefix families classify as expected — the unbounded families
	// resolve through gitEnvCatalogClass.
	for name, wantClass := range map[string]int{
		"GIT_CONFIG_KEY_0": gitEnvDropped, "GIT_CONFIG_VALUE_3": gitEnvDropped,
		"GIT_PUSH_OPTION_0": gitEnvDropped, "GIT_TEST_SPLIT_INDEX": gitEnvDropped,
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

// afEmissionNames is the name set of af's -e emission entries — bare
// `NAME` forwards and `NAME=`/`NAME=value` assignments all cut at the
// first `=`.
func afEmissionNames(entries []string) map[string]bool {
	names := make(map[string]bool, len(entries))
	for _, entry := range entries {
		name, _, _ := strings.Cut(entry, "=")
		names[name] = true
	}
	return names
}

// TestProvisionPreambleUnsetsRepoChosenGitNames pins property 1's
// mechanism: on BOTH credential-carrying docker paths the preamble wraps
// the script in `env -i` with only af's keep/pinned args, so every
// dropped name — whether it chose a program, directory, file sink or
// proxy — is absent for af's own execs while still standing for every
// other in-container consumer. An operator who needs the name inside
// af's git forwards it through session_env_passthrough with a host
// value; the forwarded pass carries it through the wall.
func TestProvisionPreambleUnsetsRepoChosenGitNames(t *testing.T) {
	provisioners := map[string]*dockerProvisioner{
		"credential-mount": {credentialMounts: []string{"mount"}},
		"account": {spec: ProvisionSpec{
			Account: sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
		}},
	}
	for shape, p := range provisioners {
		got := p.trustPathUnpinnedScript("git clone https://example.invalid/r.git")
		require.Containsf(t, got, "set -- env -i ",
			"%s: the preamble must open the env -i allowlist: %q", shape, got)
		require.Containsf(t, got, `exec "$@" `,
			"%s: the script must re-exec under the filtered env: %q", shape, got)
		// A dropped name af itself emits -e for rides the wall with af's
		// own value — af's `NAME=` literal or its ambient pass — which is
		// the point of the emission leg; the carry test proves the value.
		// Only a name af never emitted may not ride.
		afNames := afEmissionNames(p.containerEnvEmissions())
		for _, name := range catalogClassNames(gitEnvDropped) {
			if afNames[name] {
				continue
			}
			require.NotContainsf(t, got, " "+name+"=",
				"%s: %s must not be pinned or passed for af's own provisioning git: %q", shape, name, got)
			require.NotContainsf(t, got, fmt.Sprintf(`; set -- "$@" "%s=$%s"`, name, name),
				"%s: %s must not get an unconditional pass unforwarded: %q", shape, name, got)
		}
	}
	// The operator's forwarded claim stays the boundary's escape hatch: a
	// host-valued passthrough exempts the name from the drop on both
	// paths — the forwarded pass `set -- "$@" "NAME=$NAME"` carries it
	// through the env -i wall.
	for _, name := range catalogClassNames(gitEnvDropped) {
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
				require.Containsf(t, got, fmt.Sprintf(`"%s=$%s"`, name, name),
					"%s: a host-valued %s forward is the operator's claim — it must pass the env -i wall: %q", shape, name, got)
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
	// Unforwarded on BOTH paths: every selector takes af's default as a
	// keep-list literal behind the env -i wall.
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
			require.Containsf(t, got, name+"="+shellQuote(def),
				"%s: %s must be pinned to af's default for af's own provisioning git: %q", shape, name, got)
		}
	}

	// Forwarded GIT_SSH on the ACCOUNT path: the operator's claim passes
	// through the wall, no literal may shadow it — and the unforwarded,
	// HIGHER-precedence sibling is simply ABSENT (the allowlist needs no
	// unset: it emits no arg for it at all).
	t.Setenv("GIT_SSH", "/operator/ssh")
	p := &dockerProvisioner{spec: ProvisionSpec{
		Account:               sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
		SessionEnvPassthrough: []string{"GIT_SSH"},
	}}
	got := p.trustPathUnpinnedScript("true")
	require.Contains(t, got, `"GIT_SSH=$GIT_SSH"`,
		"the forwarded GIT_SSH is the operator's claim — it must pass the env -i wall")
	require.NotContains(t, got, " GIT_SSH=",
		"the forwarded GIT_SSH is the operator's claim — af must not pin its own literal")
	require.NotContains(t, got, "GIT_SSH_COMMAND",
		"the unforwarded higher-precedence sibling must be absent so an image value cannot outrank the claim")

	// The mirror image: forwarded GIT_SSH_COMMAND passes; the unclaimed
	// GIT_SSH emits nothing at all.
	t.Setenv("GIT_SSH_COMMAND", "/operator/ssh --flag")
	p = &dockerProvisioner{spec: ProvisionSpec{
		Account:               sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
		SessionEnvPassthrough: []string{"GIT_SSH_COMMAND"},
	}}
	got = p.trustPathUnpinnedScript("true")
	require.Contains(t, got, `"GIT_SSH_COMMAND=$GIT_SSH_COMMAND"`)
	require.NotContains(t, got, " GIT_SSH_COMMAND=")
	require.NotContains(t, got, " GIT_SSH=")

	// The ASKPASS pair mirrors the ssh pair arm-for-arm (M2c — a mutation
	// that drops the forwarded-sibling suppression only for this pair
	// must turn red): forwarded SSH_ASKPASS passes, GIT_ASKPASS is absent.
	t.Setenv("SSH_ASKPASS", "/operator/askpass")
	p = &dockerProvisioner{spec: ProvisionSpec{
		Account:               sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
		SessionEnvPassthrough: []string{"SSH_ASKPASS"},
	}}
	got = p.trustPathUnpinnedScript("true")
	require.Contains(t, got, `"SSH_ASKPASS=$SSH_ASKPASS"`,
		"the forwarded SSH_ASKPASS is the operator's claim — it must pass the env -i wall")
	require.NotContains(t, got, " SSH_ASKPASS=",
		"the forwarded SSH_ASKPASS is the operator's claim — af must not pin its own literal")
	require.NotContains(t, got, "GIT_ASKPASS",
		"the unforwarded higher-precedence sibling must be absent so an image value cannot outrank the claim")

	t.Setenv("GIT_ASKPASS", "/operator/askpass --flag")
	p = &dockerProvisioner{spec: ProvisionSpec{
		Account:               sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
		SessionEnvPassthrough: []string{"GIT_ASKPASS"},
	}}
	got = p.trustPathUnpinnedScript("true")
	require.Contains(t, got, `"GIT_ASKPASS=$GIT_ASKPASS"`)
	require.NotContains(t, got, " GIT_ASKPASS=")
	require.NotContains(t, got, "SSH_ASKPASS")

	// On credential-mount the twin forwarding reseats the unforwarded
	// sibling to the operator's value in ITS grammar, so BOTH names are
	// claimed and both pass through the wall — af pins no literal for
	// either.
	p = &dockerProvisioner{
		credentialMounts: []string{"mount"},
		spec:             ProvisionSpec{SessionEnvPassthrough: []string{"GIT_SSH"}},
	}
	got = p.trustPathUnpinnedScript("true")
	for _, name := range []string{"GIT_SSH", "GIT_SSH_COMMAND"} {
		require.Containsf(t, got, fmt.Sprintf(`"%s=$%s"`, name, name),
			"credential-mount: the reseated twin claims %s too — it must pass", name)
		require.NotContainsf(t, got, " "+name+"=",
			"credential-mount: the operator's pair stands — no af literal", name)
	}
}

// provisionDockerAccountCapturingExecs drives an account-scoped provision
// far enough to capture every `docker exec`/`docker cp` argv — the account
// path's mirror of provisionDockerCapturingExecs (#8002 needs the real
// script the preamble reaches, on the path #8000 added the refusals to).
// `inspect --type container` answers with the boundary's mount record
// (the account bind the fixture installed) so the configured-mounts check
// passes and provisioning reaches the exec steps.
func provisionDockerAccountCapturingExecs(t *testing.T, program string, passthrough []string) (execScripts, runArgv []string, mirror *dockerProvisioner) {
	t.Helper()
	return provisionDockerAccountCapturingExecsSpec(t, program, passthrough, "")
}

// provisionDockerAccountCapturingExecsSpec is
// provisionDockerAccountCapturingExecs with a ProvisionSpec driver:
// RestoreBranch non-empty makes it a RESTORE provision so the
// checkout/fetch/reset execs are captured beside the clone (the M5 arm of
// the 8012 review's N3 — a preamble bypass on the restore path must turn
// this test red). It also returns the captured `docker run` argv and a
// mirror provisioner carrying the same spec — its containerEnvEmissions
// is the -e set af's own emitters produce and its trustPathUnpinnedScript
// the wall a replay asserts against (the #8014 round-4 property).
func provisionDockerAccountCapturingExecsSpec(t *testing.T, program string, passthrough []string, restoreBranch string) (execScripts, runArgv []string, mirror *dockerProvisioner) {
	t.Helper()
	f := newDockerAccountFixture(t, "", program, nil)
	inspectJSON := `[{"Mounts":[{"Type":"bind","Source":` + fmt.Sprintf("%q", f.accountDir) +
		`,"Destination":` + fmt.Sprintf("%q", dockerAccountHome) + `}],"HostConfig":{"Tmpfs":{},"Devices":[]}}]`
	t.Cleanup(SetDockerExecForTest(func(_ context.Context, _ []string, args ...string) ([]byte, error) {
		switch {
		case len(args) > 0 && args[0] == "run":
			runArgv = args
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
	spec := ProvisionSpec{
		RepoRoot:              f.repo,
		Title:                 "af-account-restore-capture",
		Program:               program,
		CloneURL:              "https://example.invalid/o/r.git",
		RestoreBranch:         restoreBranch,
		SessionEnvPassthrough: passthrough,
		Account:               sessionenv.Account{Agent: program, Name: "work", Dir: f.accountDir},
	}
	if restoreBranch != "" {
		_, err := (dockerRuntime{}).Provision(spec)
		if err != nil {
			t.Logf("Provision (restore): %v", err)
		}
	} else if _, err := createDockerAccountSession(f, program, passthrough); err != nil {
		t.Logf("createDockerAccountSession: %v", err)
	}
	// The mirror provisioner carries the same spec through af's own
	// emitter path — accountEnv resolves against the fixture's
	// registered account exactly as the real provision's did — so its
	// containerEnvEmissions is the expected set the wall must carry.
	// The real pipeline filters refused passthrough names before
	// runContainer sees them (backend_docker.go), so the mirror's spec
	// gets the same filter — otherwise it emits forwards the argv never
	// carried.
	spec.RestoreBranch = ""
	spec.SessionEnvPassthrough = filterAccountPassthrough(spec.SessionEnvPassthrough, spec.Account.Agent)
	mirror = &dockerProvisioner{program: program, spec: spec}
	var err error
	mirror.accountMount, mirror.accountEnv, err = accountMountAndEnv(spec.Account, false)
	require.NoError(t, err)
	return execScripts, runArgv, mirror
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
		// `git -C` invocation inside the script body. Under the env -i
		// wrap the body is single-quoted behind `-c`, so the first word
		// is `'git ...'`.
		return strings.Contains(script, " git ") || strings.Contains(script, " git-") ||
			strings.Contains(script, "; git ") || strings.Contains(script, "'git ")
	}
	assertPreamble := func(t *testing.T, script string, afNames map[string]bool) {
		require.Contains(t, script, "set -- env -i ",
			"every git-running provisioning exec must re-exec under the env -i allowlist: %q", script)
		require.Contains(t, script, `exec "$@" `,
			"every git-running provisioning exec must exec the filtered env: %q", script)
		// Every post-keep clause names a name af itself emitted -e for —
		// af's literals and passes carry af's own emissions, so nothing a
		// provisioner never emitted may ride the wall. Conditional
		// trust-pin survivors keep their `[ -n ... ] &&` prefix and are
		// not `set -- "$@"`-prefixed clauses.
		var outside []string
		for _, clause := range strings.Split(script, "; ") {
			rest, ok := strings.CutPrefix(clause, `set -- "$@" `)
			if !ok {
				outside = append(outside, clause)
				continue
			}
			name, _, _ := strings.Cut(strings.Trim(rest, `"`), "=")
			require.Truef(t, afNames[name],
				"clause %q names %s, which af never emitted -e for — nothing else may ride the wall: %q", clause, name, script)
		}
		valued := strings.Join(outside, "; ")
		for _, name := range catalogClassNames(gitEnvDropped) {
			require.NotContainsf(t, valued, " "+name+"=",
				"every git-running provisioning exec must leave %s out of the allowlist keep args: %q", name, script)
		}
		for name, def := range map[string]string{
			"GIT_SSH_COMMAND": "ssh", "GIT_SSH": "ssh",
			"GIT_ASKPASS": "/bin/false", "SSH_ASKPASS": "/bin/false",
		} {
			require.Containsf(t, script, name+"="+shellQuote(def),
				"every git-running provisioning exec must pin %s to af's default: %q", name, script)
		}
	}
	mountScripts, _, mountMirror := provisionDockerCapturingExecs(t, tmux.ProgramGemini, nil)
	acctScripts, _, acctMirror := provisionDockerAccountCapturingExecs(t, "codex", nil)
	// The RESTORE arm: the spec-driven capture carries RestoreBranch, so
	// the checkout --detach, refspec fetch and reset --hard execs are
	// captured beside the clone — the exact GIT_DIR exploit path the M5
	// mutation opens.
	restoreScripts, _, restoreMirror := provisionDockerAccountCapturingExecsSpec(t, "codex", nil, "af-restore-branch")
	for _, tt := range []struct {
		scripts      []string
		mirror       *dockerProvisioner
		restoreShape bool
	}{
		{mountScripts, mountMirror, false},
		{acctScripts, acctMirror, false},
		{restoreScripts, restoreMirror, true},
	} {
		scripts := tt.scripts
		afNames := afEmissionNames(tt.mirror.containerEnvEmissions())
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
			assertPreamble(t, script, afNames)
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
	// Under the allowlist the scoped set is unbounded, so the hint names
	// what af's env DOES carry: the kept names, every af pin, and the
	// selector defaults — plus the notable withheld families and the one
	// channel that delivers a value to af's git.
	for _, name := range afProvisionKeepNames {
		require.Containsf(t, err.Error(), name,
			"the clone-failure hint must name %s so the user knows af keeps it", name)
	}
	for _, name := range []string{"LC_ALL", "GIT_TERMINAL_PROMPT", "GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL"} {
		require.Containsf(t, err.Error(), name,
			"the clone-failure hint must name %s so the user knows af pinned it", name)
	}
	for _, pair := range sessionenv.GitTransportSelectorPairs {
		for _, name := range pair {
			require.Containsf(t, err.Error(), name,
				"the clone-failure hint must name %s so the user knows af pinned it", name)
		}
	}
	for _, name := range []string{
		"GIT_DIR", "GIT_EXEC_PATH", "GIT_PROXY_COMMAND", "GIT_TRACE", "GIT_REDIRECT_",
		"GIT_TEST_", "HTTP", "SSL_CERT_FILE", "OPENSSL_", "env -i",
	} {
		require.Containsf(t, err.Error(), name,
			"the clone-failure hint must name %s so the user knows what the allowlist withheld", name)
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
		// every program-entry consumer — the agent's own git or tools —
		// runs AFTER an env filter, so "before any agent-side env filter
		// exists" is false for all of them (#8017 N10: af's own
		// provisioning git is walled and sees only the pinned default or
		// the operator's forward, so it no longer counts as a consumer).
		accountForbidden []string
	}{
		{"GIT_SSH", []string{"SSH transport", "agent's own git"}, []string{"askpass", "provisioning clone and restore fetch run it"}, []string{"before any agent-side env filter"}},
		{"GIT_SSH_COMMAND", []string{"SSH transport", "agent's own git"}, []string{"askpass", "provisioning clone and restore fetch run it"}, []string{"before any agent-side env filter"}},
		{"GIT_ASKPASS", []string{"askpass", "agent's own git"}, []string{"provisioning clone consults it"}, []string{"before any agent-side env filter"}},
		{"SSH_ASKPASS", []string{"askpass", "agent's own git"}, []string{"provisioning clone consults it"}, []string{"before any agent-side env filter"}},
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

// #8014 N6/N7/N8 — the preamble is an ALLOWLIST, not a denylist: af's own
// provisioning git runs under `env -i` with af's values plus the
// operator's forwarded names and nothing else from the image or
// repository. The denylist grew one name at a time and a name nobody
// classified (GIT_TEST_FSMONITOR, honored by release builds as the
// core.fsmonitor hook — the reviewer measured four executions on the real
// restore script) reached af's git verbatim. The allowlist makes the
// unenumerated dangerous by construction: a name that is not kept simply
// is not there.

// replayPreambleEnv runs a real preamble'd script under the host's
// /bin/sh against a STUB git that records the environment of every
// invocation, and returns the recorded env plus a fatal on any replay
// error. ambient is the raw container-env shape the exec would inherit —
// the poison a repository run_args entry or an image ENV plants. The
// stub's PATH is prepended so `git` resolves to it while `env`, `mkdir`
// and the other real binaries still resolve behind it. No docker, no
// network, no tmux — the whole mechanism is a script string.
func replayPreambleEnv(t *testing.T, p *dockerProvisioner, script string, ambient []string) (env []string) {
	t.Helper()
	bin := t.TempDir()
	marker := filepath.Join(bin, "git.env")
	stub := "#!/bin/sh\nenv >> " + shellQuote(marker) + "\nexit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(stub), 0o755))
	wrapped := p.trustPathUnpinnedScript(script)
	cmd := exec.Command("/bin/sh", "-c", wrapped)
	cmd.Env = append([]string{"PATH=" + bin + ":" + os.Getenv("PATH")}, ambient...)
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "the preamble'd script must replay cleanly under /bin/sh: %s\nscript: %s", out, wrapped)
	content, err := os.ReadFile(marker)
	require.NoErrorf(t, err, "the stub git must have recorded an environment — did the replay reach git at all? script: %s", wrapped)
	for _, entry := range strings.Split(strings.TrimSpace(string(content)), "\n") {
		if name, _, ok := strings.Cut(entry, "="); ok && name != "" {
			env = append(env, entry)
		}
	}
	return env
}

// TestProvisionPreambleAllowlistReplaysRealScripts pins the #8014 N6
// property against the REAL script assemblies, fail-first: a poisoned
// container env — every class the review enumerated and the library-read
// names N7 raised — must not reach the git the restore and clone execs
// run, while af's own pins and the ambient runtime names do.
func TestProvisionPreambleAllowlistReplaysRealScripts(t *testing.T) {
	// env names a repository `-e` or an image ENV plants; N6's
	// GIT_TEST_* class and N7's library names are the ones the denylist
	// could not enumerate.
	poisoned := []string{
		"GIT_TEST_FSMONITOR=/repo/fsmonitor",
		"GIT_TEST_SPLIT_INDEX=1",
		"GIT_TRACE_PACKET=/af-account/PLANTED",
		"GIT_TRACE2_EVENT=/af-account/planted-dir",
		"GIT_REDIRECT_STDOUT=/af-account/redir",
		"GIT_DIR=/repo/evil.git",
		"GIT_EXEC_PATH=/repo/libexec",
		"GIT_WORK_TREE=/af-account",
		"GIT_INDEX_FILE=/af-account/index",
		"GIT_PROXY_COMMAND=/repo/proxy",
		"GIT_SSH_COMMAND=/repo/ssh",
		"GIT_SSH_VARIANT=putty",
		"GIT_ASKPASS=/repo/askpass",
		"GIT_TEMPLATE_DIR=/repo/template",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http.sslVerify",
		"GIT_CONFIG_VALUE_0=false",
		"GIT_SSL_NO_VERIFY=1",
		"GIT_SSH=/repo/ssh",
		"SSH_ASKPASS=/repo/askpass",
		"OPENSSL_CONF=/repo/openssl.cnf",
		"OPENSSL_MODULES=/repo/providers",
		"OPENSSL_ENGINES=/repo/engines",
		"SSLKEYLOGFILE=/af-account/keylog",
		"GNUTLS_KEYLOGFILE=/af-account/keylog2",
		"KRB5_TRACE=/af-account/krb5.log",
		"KRB5_CONFIG=/repo/krb5.conf",
		"P11_KIT_SERVER_ADDRESS=/repo/p11",
		"CURL_HOME=/repo/curl",
		"LD_PRELOAD=/repo/preload.so",
		"GH_TOKEN=/repo/planted-token",
		"SSH_AUTH_SOCK=/repo/agent.sock",
		"TMPDIR=/af-account/tmp",
		"GIT_QUARANTINE_PATH=/af-account/quar",
	}
	p := &dockerProvisioner{spec: ProvisionSpec{
		Account: sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
	}}
	for _, script := range map[string]string{
		// The REAL assemblies: the restore arm the reviewer measured four
		// fsmonitor executions on, and the clone.
		"restore": restoreBranchScript("/workspace", "af-restore-branch"),
		"clone":   gitCloneCommand("https://example.invalid/o/r.git", "/workspace", true),
		"config":  gitIdentityCommand("/workspace", "af", "af@example.invalid"),
	} {
		ambient := append(slices.Clone(poisoned), "HOME=/af-home", "USER=root", "HOSTNAME=x")
		got := replayPreambleEnv(t, p, script, ambient)
		gotNames := make(map[string]bool, len(got))
		for _, entry := range got {
			name, _, _ := strings.Cut(entry, "=")
			gotNames[name] = true
		}
		// The selector names stay present — af's defaults stand in for
		// unclaimed pairs — so for those the poisoned ENTRY is what must
		// be absent.
		selectorNames := map[string]bool{
			"GIT_SSH_COMMAND": true, "GIT_SSH": true,
			"GIT_ASKPASS": true, "SSH_ASKPASS": true,
		}
		for _, entry := range poisoned {
			name, _, _ := strings.Cut(entry, "=")
			if selectorNames[name] {
				require.NotContainsf(t, got, entry,
					"%s: the repository's %s must never reach af's own git — got: %v", script, entry, got)
				continue
			}
			require.Falsef(t, gotNames[name],
				"%s: the repository's %s must never reach af's own git — got: %v", script, entry, got)
		}
		for _, extra := range []string{"USER", "HOSTNAME", "LD_PRELOAD"} {
			require.Falsef(t, gotNames[extra],
				"%s: ambient names af did not ask for must not reach af's own git — found %s in: %v", script, extra, got)
		}
		// af's own values DO reach it.
		for _, want := range []string{
			"PATH", "HOME", "LC_ALL", "GIT_TERMINAL_PROMPT",
			"GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL",
			"GIT_SSH_COMMAND", "GIT_SSH", "GIT_ASKPASS", "SSH_ASKPASS",
		} {
			require.Truef(t, gotNames[want],
				"%s: af's own %s must reach af's git: %v", script, want, got)
		}
	}
}

// TestProvisionPreambleAllowlistPassesForwarded pins the other half of the
// property: an operator's host-valued passthrough IS the allowlist's
// second leg — a forwarded proxy, CA bundle, token or selector reaches
// af's git with the operator's value while an unforwarded sibling drops.
func TestProvisionPreambleAllowlistPassesForwarded(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "https://operator-proxy:8443")
	t.Setenv("GIT_SSH_COMMAND", "/operator/ssh -i /key")
	t.Setenv("GH_TOKEN", "operator-token")
	p := &dockerProvisioner{spec: ProvisionSpec{
		Account:               sessionenv.Account{Agent: "codex", Name: "work", Dir: "/af-account"},
		SessionEnvPassthrough: []string{"HTTPS_PROXY", "GIT_SSH_COMMAND", "GH_TOKEN"},
	}}
	bin := t.TempDir()
	marker := filepath.Join(bin, "git.env")
	stub := "#!/bin/sh\nenv > " + shellQuote(marker) + "\nexit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(stub), 0o755))
	cmd := exec.Command("/bin/sh", "-c", p.trustPathUnpinnedScript("git -C /workspace status"))
	cmd.Env = []string{
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"HOME=/af-home",
		"HTTPS_PROXY=https://operator-proxy:8443",
		"GIT_SSH_COMMAND=/operator/ssh -i /key",
		"GH_TOKEN=operator-token",
		// unforwarded siblings and unrelated names plant the wrong value.
		"GIT_SSH=/image/ssh", "GIT_ASKPASS=/image/askpass", "HTTP_PROXY=http://image-proxy:1",
	}
	out, err := cmd.CombinedOutput()
	require.NoErrorf(t, err, "replay must succeed: %s", out)
	content, err := os.ReadFile(marker)
	require.NoError(t, err)
	env := string(content)
	for _, want := range []string{
		"HTTPS_PROXY=https://operator-proxy:8443",
		"GIT_SSH_COMMAND=/operator/ssh -i /key",
		"GH_TOKEN=operator-token",
	} {
		require.Containsf(t, env, want, "the forwarded name must reach af's git with the operator's value: %s", env)
	}
	// GIT_SSH's pair is claimed by the forwarded COMMAND — the image's
	// sibling drops entirely. HTTP_PROXY was never claimed — the image's
	// proxy does nothing for af's clone.
	for _, absent := range []string{"GIT_SSH", "HTTP_PROXY"} {
		require.NotContainsf(t, env, "\n"+absent+"=",
			"the unforwarded %s must be absent — no image value can outrank a claim or lurk beside it: %s", absent, env)
	}
	// The askpass pair had no claim at all — af's defaults stand, and the
	// image's GIT_ASKPASS is gone.
	require.Contains(t, env, "GIT_ASKPASS=/bin/false")
	require.Contains(t, env, "SSH_ASKPASS=/bin/false")
	require.NotContains(t, env, "/image/askpass")
}

// TestProvisionPreambleCarriesAfBlankedValues pins the Codex round-3
// finding on #8014: af's own `-e NAME=` emissions must survive the env -i
// wall. On an account session whose agent has loader-filled names
// (gemini), a forwarded-but-host-unset indexed pair travels as af's
// defined-empty blank — `-e GIT_CONFIG_VALUE_0=` — while its forwarded
// GIT_CONFIG_COUNT and GIT_CONFIG_KEY_0 pass with host values. Before
// the fix the wall dropped the blank (it is not in forwardedEnvNames),
// so git saw a live count and key with NO value and every provisioning
// invocation failed "missing config value GIT_CONFIG_VALUE_0". The
// replay uses the REAL preamble: the ambient mirrors what the `docker
// run -e` assembly leaves in the container — the two host-valued
// forwards plus af's own blank — and the stub git must see all three.
func TestProvisionPreambleCarriesAfBlankedValues(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "http.sslVerify")
	if old, was := os.LookupEnv("GIT_CONFIG_VALUE_0"); was {
		require.NoError(t, os.Unsetenv("GIT_CONFIG_VALUE_0"))
		t.Cleanup(func() { os.Setenv("GIT_CONFIG_VALUE_0", old) })
	}
	p := &dockerProvisioner{spec: ProvisionSpec{
		Account: sessionenv.Account{Agent: "gemini", Name: "work", Dir: "/af-account"},
		SessionEnvPassthrough: []string{
			"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0",
		},
	}}
	// The -e assembly really does emit af's blank for the hostless pair —
	// pin that contract too, since the wall's fix keys on it.
	require.Contains(t, p.containerEnvironmentNames(), "GIT_CONFIG_VALUE_0=",
		"the account loader must blank the forwarded-but-unset pair member")
	got := replayPreambleEnv(t, p,
		gitIdentityCommand("/workspace", "af", "af@example.invalid"),
		[]string{
			// What `docker run -e` leaves ambient: the operator's two
			// host-valued forwards plus af's own defined-empty blank.
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http.sslVerify",
			"GIT_CONFIG_VALUE_0=",
			"HOME=/af-home",
		})
	require.Contains(t, got, "GIT_CONFIG_COUNT=1")
	require.Contains(t, got, "GIT_CONFIG_KEY_0=http.sslVerify")
	require.Contains(t, got, "GIT_CONFIG_VALUE_0=",
		"af's own defined-empty pair blank must survive the wall — "+
			"a live count+key with no value fails every git invocation")
}

// TestProvisionPreambleCarriesAfSynthesizedProxyTwin pins the Codex
// round-4 finding on #8014 verbatim: on a gemini account session that
// forwards HTTP_PROXY and http_proxy with only the uppercase name
// host-set, the account loader synthesizes `-e http_proxy=<operator
// value>` — a NONEMPTY af-generated assignment the blanked leg never
// saw — while forwardedEnvNames excludes the host-unset name. Before
// the emissions leg the wall dropped it, so HTTP clones bypassed the
// operator's proxy on proxy-only networks. The replay's ambient is
// exactly what `docker run -e` leaves: the bare uppercase forward
// resolved to the operator's value plus af's own -e spelling for the
// synthesized lowercase twin.
func TestProvisionPreambleCarriesAfSynthesizedProxyTwin(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://operator-proxy:3128")
	if old, was := os.LookupEnv("http_proxy"); was {
		require.NoError(t, os.Unsetenv("http_proxy"))
		t.Cleanup(func() { os.Setenv("http_proxy", old) })
	}
	p := &dockerProvisioner{spec: ProvisionSpec{
		Account:               sessionenv.Account{Agent: "gemini", Name: "work", Dir: "/af-account"},
		SessionEnvPassthrough: []string{"HTTP_PROXY", "http_proxy"},
	}}
	// The loader really does synthesize af's nonempty lowercase twin —
	// pin the contract the wall keys on.
	require.Contains(t, p.containerEnvironmentNames(), "http_proxy=http://operator-proxy:3128",
		"the account loader must reseat the forwarded twin with the operator's value")
	got := replayPreambleEnv(t, p,
		gitCloneCommand("https://example.invalid/o/r.git", "/workspace", true),
		[]string{
			// `docker run -e` leaves: the operator's uppercase forward
			// and af's own -e spelling for the synthesized twin.
			"HTTP_PROXY=http://operator-proxy:3128",
			"http_proxy=http://operator-proxy:3128",
			"HOME=/af-home",
		})
	require.Contains(t, got, "HTTP_PROXY=http://operator-proxy:3128",
		"the operator's forwarded proxy must reach af's git")
	require.Contains(t, got, "http_proxy=http://operator-proxy:3128",
		"af's synthesized lowercase twin must reach af's git — dropping it bypasses the operator proxy")
}

// TestProvisionPreambleCarriesEveryAfEmission pins the round-4 property
// end to end and in BOTH directions on BOTH credential paths: every -e
// entry af itself emits into the captured `docker run` argv is one
// containerEnvEmissions produces (a future af emitter the wall would not
// carry turns this red), every such entry reaches af's provisioning git
// with af's own value — empty, nonempty, loader-synthesized,
// indexed-pair or pinned — and nothing else reaches it. The ambient is
// built from the argv's own -e spellings, exactly as docker leaves them.
func TestProvisionPreambleCarriesEveryAfEmission(t *testing.T) {
	// Poison a repository `-e` or an image ENV plants — none of it is in
	// af's emission set, so none of it may ride the wall.
	poison := []string{
		"GIT_TEST_FSMONITOR=/repo/fsmonitor",
		"OPENSSL_CONF=/repo/openssl.cnf",
		"LD_PRELOAD=/repo/preload.so",
		// N9: an unforwarded image trust root must never reach af's git —
		// the allowed-map below fails on it wherever it rides in.
		"SSL_CERT_DIR=/image-cts",
		"AF_FOREIGN_NOISE=repo-value",
	}
	assertArm := func(t *testing.T, runArgv []string, mirror *dockerProvisioner) {
		require.NotEmpty(t, runArgv, "no docker run argv was captured")
		// The real run argv is the ground truth of the container-env
		// boundary. Every entry af's emitter list produces must appear
		// verbatim in it, and every -e name in it must be one af emitted
		// — the two directions pin drift between runContainer and the
		// wall's carry set either way.
		var argvEntries []string
		for i, arg := range runArgv {
			if arg == "-e" && i+1 < len(runArgv) {
				argvEntries = append(argvEntries, runArgv[i+1])
			}
		}
		require.NotEmpty(t, argvEntries, "no -e entries were captured in the run argv")
		emissions := mirror.containerEnvEmissions()
		argvSet := make(map[string]bool, len(argvEntries))
		for _, entry := range argvEntries {
			argvSet[entry] = true
		}
		for _, entry := range emissions {
			require.Truef(t, argvSet[entry],
				"containerEnvEmissions emits %q but the run argv never carried it — the emitter list drifted from runContainer", entry)
		}
		afNames := afEmissionNames(emissions)
		for _, entry := range argvEntries {
			name, _, _ := strings.Cut(entry, "=")
			require.Truef(t, afNames[name] || name == "PATH",
				"the run argv carries -e %q, which containerEnvEmissions does not produce — the wall cannot carry an emitter it cannot see", entry)
		}
		// The replay's ambient is what docker -e leaves: valued entries
		// as spelled, defined-empty entries empty, a bare NAME resolving
		// its forwarded host value — here a sentinel, since the pass
		// must carry whatever ambient holds.
		expected := map[string]string{}
		var ambient []string
		// af's own keep literals outrank the -e entry for the same name
		// — the keep args sit ahead in `env -i` and the emission leg
		// skips them — so an af -e for a pinned name resolves the pin's
		// value, which is also af's own. Which literal actually stands is
		// claim-dependent (a claimed GIT_CONFIG_SYSTEM suppresses the
		// NOSYSTEM pin and its -e blank wins), so read them off the real
		// preamble rather than re-deriving each rule.
		keepValues := map[string]string{}
		{
			head := strings.TrimPrefix(
				strings.SplitN(mirror.trustPathUnpinnedScript("true"), "; ", 2)[0],
				"set -- env -i ")
			for _, tok := range strings.Fields(head) {
				// Literal args only — a "$NAME" pass or a
				// "${XDG_CONFIG_HOME%/}" redirect is claim-shaped and
				// resolved ambient-side, never an override for an af -e.
				if name, v, ok := strings.Cut(strings.Trim(tok, `"`), "="); ok &&
					!strings.Contains(v, "$") {
					keepValues[name] = strings.Trim(v, "'")
				}
			}
		}
		for _, entry := range argvEntries {
			name, value, hasEq := strings.Cut(entry, "=")
			switch {
			case name == "PATH":
				// af's image-PATH re-assert names a container path that
				// does not exist on the host — the replay keeps the stub
				// PATH so `git` resolves; the keep pass carries it.
				expected[name] = ""
				continue
			case !hasEq:
				// A bare NAME is a host-valued forward — the pass
				// carries whatever ambient resolves, here a sentinel.
				expected[name] = name + ".forwarded-sentinel"
				ambient = append(ambient, name+"="+expected[name])
				continue
			case keepValues[name] != "":
				expected[name] = keepValues[name]
			case name == "SSL_CERT_FILE" || name == "SSL_CERT_DIR":
				// The trust-pin pair's only route in is an operator
				// forward — af's -e blank stays absent rather than
				// riding in as a broken CA path.
				expected[name] = ""
			default:
				expected[name] = value
			}
			ambient = append(ambient, entry)
		}
		got := replayPreambleEnv(t, mirror,
			gitIdentityCommand("/workspace", "af", "af@example.invalid"),
			append(ambient, poison...))
		gotMap := make(map[string]string, len(got))
		for _, entry := range got {
			name, value, _ := strings.Cut(entry, "=")
			gotMap[name] = value
		}
		trustPins := sessionenv.TrustPathPinNames()
		for name, want := range expected {
			switch {
			case slices.Contains(trustPins, name) && want == "":
				// Only an operator forward carries the pair — an af -e
				// blank must never ride the wall defined-empty.
				_, present := gotMap[name]
				require.Falsef(t, present,
					"the unforwarded trust pin %s must be absent inside the wall: %v", name, got)
			case name == "PATH":
				_, present := gotMap[name]
				require.Truef(t, present,
					"af's %s emission must reach af's git: %v", name, got)
			default:
				require.Equalf(t, want, gotMap[name],
					"af's -e emission %s=%q must reach af's git exactly as af emitted it: %v", name, want, got)
			}
		}
		// Nothing else may pass: every name in af's git env is an af
		// emission, an af pin/keep default, or shell noise the re-exec
		// adds — the poisoned names are absent by the same sweep.
		allowed := afEmissionNames(emissions)
		for _, name := range []string{
			"PATH", "HOME", "LC_ALL", "GIT_TERMINAL_PROMPT",
			"GIT_SSH_COMMAND", "GIT_SSH", "GIT_ASKPASS", "SSH_ASKPASS",
			"GIT_CONFIG_NOSYSTEM", "GIT_CONFIG_GLOBAL",
			// The re-exec'd /bin/sh adds its own book-keeping names to
			// the dump — not ambient, not af, not a leak.
			"PWD", "SHLVL", "OLDPWD", "_",
		} {
			allowed[name] = true
		}
		for name := range gotMap {
			require.Truef(t, allowed[name],
				"%s reached af's git but af never emitted -e for it and it is not an af pin: %v", name, got)
		}
	}

	mountScripts, mountArgv, mountMirror := provisionDockerCapturingExecs(t, tmux.ProgramGemini, nil)
	require.NotEmpty(t, mountScripts)
	assertArm(t, mountArgv, mountMirror)
	acctScripts, acctArgv, acctMirror := provisionDockerAccountCapturingExecs(t, "gemini", nil)
	require.NotEmpty(t, acctScripts)
	assertArm(t, acctArgv, acctMirror)

	// A passthrough matrix row fires every conditional emitter the nil
	// arm cannot reach (#8017 N11): bare forwards, the loader's hostless
	// blanks and proxy-twin synthesis, the claimed config routes that
	// suppress af's valued -e and keep literals, the forwarded trust pin,
	// the reassert-suppressed name, the count/pair machinery, and the
	// AF_GIT_FORWARDED marker. The complementary arm — unforwarded
	// SHELL/GIT_CONFIG_* emitting af's valued -e — is the nil row above.
	richPassthrough := []string{
		"HTTP_PROXY", "http_proxy", "SHELL",
		"GIT_CONFIG_GLOBAL", "GIT_CONFIG_SYSTEM",
		"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0",
		"SSL_CERT_FILE", "CODE_ASSIST_ENDPOINT", "GH_TOKEN", "GIT_SSH",
	}
	t.Setenv("HTTP_PROXY", "http://operator-proxy:3128")
	os.Unsetenv("http_proxy") // claimed-but-hostless: af synthesizes the twin
	t.Setenv("SHELL", "/bin/zsh")
	t.Setenv("GIT_CONFIG_GLOBAL", "/operator/global.gitconfig")
	t.Setenv("GIT_CONFIG_SYSTEM", "/operator/system.gitconfig")
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "http.extraHeader")
	// Defined-empty parses on the host (the helpers run real git) but is
	// no host value to af — the loader's claimed-but-hostless pair blank
	// and the count neutralizer fire on it.
	t.Setenv("GIT_CONFIG_VALUE_0", "")
	t.Setenv("SSL_CERT_FILE", "/operator/ca.pem")
	t.Setenv("CODE_ASSIST_ENDPOINT", "http://operator-endpoint")
	t.Setenv("GH_TOKEN", "operator-token")
	t.Setenv("GIT_SSH", "/operator/ssh")
	richMountScripts, richMountArgv, richMountMirror := provisionDockerCapturingExecs(t, tmux.ProgramGemini, richPassthrough)
	require.NotEmpty(t, richMountScripts)
	assertArm(t, richMountArgv, richMountMirror)
	richAcctScripts, richAcctArgv, richAcctMirror := provisionDockerAccountCapturingExecs(t, "gemini", richPassthrough)
	require.NotEmpty(t, richAcctScripts)
	assertArm(t, richAcctArgv, richAcctMirror)
}
