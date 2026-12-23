// The create/task forms' agent-program choice (#1970).
//
// The web used to hardcode ["claude","codex","aider","gemini","amp","opencode"]
// in two pickers (the new-session modal and the task form) while
// session/tmux/session.go owned the canonical list. The TUI and CLI read the
// canonical one, so both picked up a new agent for free; the web kept a copy,
// which meant adding a sixth agent server-side left the web silently offering
// five. Nothing failed — the copies happened to be current. The COUPLING was the
// bug, and a parity test that merely caught the copy going stale was a mitigation,
// not a fix.
//
// This module is the fix: it turns the daemon's ListPrograms answer into the
// option list both forms render.
//
// The one rule this file exists to hold: THE WEB KNOWS NO AGENT NAMES. There is no
// local enum, no name→label map, no `if (name === "claude")`. Every option is built
// from the response, so an agent added server-side is offered here with no change
// to this file — the property web/src/programs.test.ts pins. A label map would look
// harmless and would silently render a new agent as blank.
//
// Availability is a mark, never a block, in the new-session form only (#6427). Whether an agent binary is
// installed is a fact about the machine the agent will run on, so the daemon
// reports `not_found` only for a repo whose sessions run on its own host (see
// daemon/programs.go). The picker labels such a program and still offers it: a
// backend picked below, or a PATH the check cannot see, may run it anyway, and
// the create itself gives the full answer.

/** One agent as the daemon reports it (daemon.ProgramOption). */
export interface ProgramOption {
  /** The wire value sent back as CreateSession's / AddTask's `program`. */
  name: string;
  /** The daemon found no executable for it on its host (#6427). */
  not_found?: boolean;
}

/** The daemon's agent catalog (daemon.ListProgramsResponse). */
export interface ProgramCatalog {
  programs: ProgramOption[];
  /** The program a create with no explicit program resolves to for this repo.
   *  EMPTY when the daemon has no default to report, in which case the repo-default
   *  choice is rendered with no parenthetical rather than naming a guess. */
  default: string;
}

/** The sentinel value of the "repo default" choice. It is the EMPTY STRING on
 *  purpose: it is what the create/task requests already send to mean "unspecified",
 *  so picking the default sends no program and the repo's own config decides — the
 *  same defaulting the CLI gets by leaving `--program` off. Any non-empty sentinel
 *  here would eventually be sent as a literal program name. */
export const PROGRAM_REPO_DEFAULT = "";

/** Whether the daemon found no executable for `name` on its host (#6427). */
function notFound(catalog: ProgramCatalog | null, name: string): boolean {
  return catalog?.programs.some((p) => p.name === name && p.not_found === true) ?? false;
}

/** A program's label: its name, marked when the daemon found it missing. */
function programLabel(catalog: ProgramCatalog | null, name: string): string {
  return notFound(catalog, name) ? `${name} (not on PATH)` : name;
}

/** An agent choice, ready to render as an <option>. */
export interface ProgramChoice {
  /** The <option> value: PROGRAM_REPO_DEFAULT, or a program name to send verbatim. */
  value: string;
  /** The visible label. It is the daemon's program name verbatim — deliberately NOT
   *  looked up in a local name→label map, which is what would silently render a
   *  newly added agent as blank. */
  label: string;
}

/**
 * Builds the program picker's choices from the daemon's catalog.
 *
 * The first choice is always "repo default", labelled with the agent it actually
 * resolves to, so a user can see that a repo defaults to codex without having to
 * pick codex. The rest are the daemon's programs in the order it sent them (its
 * canonical enum order, which is append-only server-side and so stable).
 *
 * `keep` preserves a value the catalog does not list — a program set via the CLI,
 * or one from an older af that has since been retired. Without it, opening the task
 * editor to change a prompt would silently reset such a task to the repo default,
 * which is data loss disguised as a form. It is appended last, so it never displaces
 * a real choice, and it is trusted for the same reason backends.ts trusts an
 * unrecognized selection: the daemon is the authority on what it accepts, and a
 * client that vetoed a value it merely does not recognize would be the hardcoded-enum
 * bug wearing a different hat.
 *
 * `marked` labels the programs the daemon found missing. Only the new-session form
 * sets it: the marks describe an interactive create in this repo, and a task or a
 * handoff can run somewhere else.
 */
export function programChoices(catalog: ProgramCatalog | null, keep = "", marked = false): ProgramChoice[] {
  const marks = marked ? catalog : null;
  const choices: ProgramChoice[] = [
    {
      value: PROGRAM_REPO_DEFAULT,
      // "Repo default" with no parenthetical when the daemon reports no default —
      // naming an agent there would be inventing one.
      label: catalog === null || catalog.default === "" ? "Repo default" : `Repo default (${catalog.default}${notFound(marks, catalog.default) ? " · not on PATH" : ""})`,
    },
  ];

  for (const opt of catalog?.programs ?? []) {
    choices.push({ value: opt.name, label: programLabel(marks, opt.name) });
  }

  const extra = keep.trim();
  if (extra !== "" && !choices.some((c) => c.value === extra)) {
    choices.push({ value: extra, label: extra });
  }
  return choices;
}

/**
 * The concrete agents a session can be handed off to (#2013): the catalog's
 * programs minus the one already running (`current`).
 *
 * Unlike programChoices there is deliberately NO "repo default" row — a handoff
 * must name a concrete target, which is exactly what the daemon's `to` requires.
 * The current agent is dropped for the same reason the TUI's handoffAgentChoices
 * drops it: the daemon's same-agent guard rejects a self-handoff, so offering it
 * would only produce an error.
 *
 * Built entirely from the daemon's response — the same "THE WEB KNOWS NO AGENT
 * NAMES" rule the rest of this file holds — so a new agent is offered here with no
 * change to this file.
 */
export function handoffAgentChoices(catalog: ProgramCatalog | null, current: string): ProgramChoice[] {
  const cur = current.trim();
  const choices: ProgramChoice[] = [];
  for (const opt of catalog?.programs ?? []) {
    if (opt.name === cur) {
      continue;
    }
    choices.push({ value: opt.name, label: opt.name });
  }
  return choices;
}
