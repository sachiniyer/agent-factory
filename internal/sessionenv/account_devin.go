package sessionenv

// devin's account root (#5571): what was measured, and what the generic
// variable costs. The roster entries in account.go point here rather than
// repeating it.
//
// WHERE THE LOGIN LIVES. devin 3000.17.16 keeps its login in ONE file,
// $XDG_DATA_HOME/devin/credentials.toml (default
// ~/.local/share/devin/credentials.toml) — not the OS keyring: the binary
// carries no libsecret, Secret Service or D-Bus strings, and its only "keyring"
// string is a sandbox deny-list path. `devin auth status` names the file it
// read ("Credentials path: …"), and every measurement below ran the real binary
// under a throwaway HOME with no access to an operator's own login.
//
// WHY XDG_DATA_HOME. devin still reads no DEVIN_* root variable (#3387's
// finding holds for 3000.17.16 — its DEVIN_* names are model, sandbox,
// worker and outpost settings). With XDG_DATA_HOME pointed at a directory
// holding devin/credentials.toml, `devin auth status` reports "Logged in (via
// API key)" from THAT file while $HOME/.local/share/devin/credentials.toml
// holds a different key; with it pointed at an empty directory it reports "Not
// logged in". So the variable relocates the credential, not merely data, and an
// account directory is a DATA HOME: the credential sits one level down at
// <dir>/devin/credentials.toml. Settings (config.json) and skills stay under
// XDG_CONFIG_HOME, which an account does not move, so an account carries no
// settings of its own and needs no seeding.
//
// WHAT THE GENERIC VARIABLE COSTS. #3387 kept devin off the roster because a
// generic XDG variable cannot say "this agent's account" without moving every
// other tool's data too, and that is still true: commands devin runs inherit
// XDG_DATA_HOME, so a tool keeping data there (mise installs, uv-managed
// Pythons) sees the account's data home rather than the user's inside an
// account-scoped devin session. It is accepted because devin offers no other
// lever, an unscoped devin session is unchanged, and the operator asked for
// devin accounts in sandboxes (#5571) — RegistrationNotices says it to the
// operator at `af accounts add` time. The same lever would reach amp and
// opencode; they stay off the roster until someone asks for them.
//
// THE DAEMON. devin ≥ 3000.13.4 runs sessions in a background daemon by
// default, listening on $XDG_DATA_HOME/devin/cli/daemon/daemon.sock — so the
// relocation gives each account its own daemon, and identity follows the scope.
// But a remote scope lives at <session dir>/account under a title-derived
// session dir, and devin refuses outright when that socket path passes the
// platform limit ("the devin daemon socket path has N bytes and the limit on
// this platform is M bytes … Set a shorter XDG_DATA_HOME, or pass
// --process-model=in-process"); and devin's --help documents `devin daemon
// stop` as the way its daemon ends, a command af's teardown never sends, so a
// daemon could keep serving the account after teardown removed the scope. So
// every account-scoped devin launch runs with --process-model in-process
// (session/tmux's EnsureDevinInProcess, declared to the boundary as a
// generated argument).
//
// WINDSURF_API_KEY. devin's ACP server reads it in place of the stored
// credential (devin's own docs: "reads credentials from WINDSURF_API_KEY if
// set"), so it is an identity and is removed. The interactive CLI ignores it —
// with no credentials file, a set key still starts the login flow — and an
// EMPTY value leaves the file in charge: with WINDSURF_API_KEY= and the scope's
// file present, `devin -p` sent the scope's (fake) key, which the server
// rejected as invalid.
const devinAccountRootVar = "XDG_DATA_HOME"
