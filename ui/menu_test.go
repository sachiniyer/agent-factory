package ui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/lipgloss"
	xansi "github.com/charmbracelet/x/ansi"

	"github.com/sachiniyer/agent-factory/keys"
	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/layout/zones"
)

// readyUIInstance builds an actionable Ready-status instance for ui-package
// render tests. Real daemon-published sessions carry stable IDs; tests that need
// the legacy inert shape construct an id-less Instance explicitly (#2234).
// Liveness is unexported, so this goes through the SetStatus shim rather than a
// struct literal (#1195 Phase 1b).
func readyUIInstance() *session.Instance {
	i := &session.Instance{ID: "ui-test-session"}
	i.SetStatusForTest(session.Ready)
	return i
}

// TestMenuShowsBothScrollKeysWhenControllerProvidesHistory verifies that the
// controller's explicit history capability surfaces both scroll shortcuts.
// Menu never owned a tab binding; its old activeTab mirror was unread dead state
// that made the former agent/terminal variants of this test identical (#1991).
func TestMenuShowsBothScrollKeysWhenControllerProvidesHistory(t *testing.T) {
	m := NewMenu()
	m.SetScrollAvailable(true)
	// Use a non-loading instance so addInstanceOptions renders the full menu.
	m.SetInstance(readyUIInstance())

	var gotShiftUp, gotShiftDown int
	for _, k := range m.options {
		switch k {
		case keys.KeyShiftUp:
			gotShiftUp++
		case keys.KeyShiftDown:
			gotShiftDown++
		}
	}

	if gotShiftUp != 1 {
		t.Errorf("expected exactly 1 KeyShiftUp in terminal tab menu, got %d", gotShiftUp)
	}
	if gotShiftDown != 1 {
		t.Errorf("expected exactly 1 KeyShiftDown in terminal tab menu, got %d", gotShiftDown)
	}
}

func TestMenuHidesScrollKeysWhenControllerCannotProvideHistory(t *testing.T) {
	m := NewMenu()
	m.SetInstance(readyUIInstance())
	m.SetScrollAvailable(false)

	assertAbsent := func() {
		t.Helper()
		for _, k := range m.options {
			if k == keys.KeyShiftUp || k == keys.KeyShiftDown {
				t.Fatalf("unavailable scroll key leaked into options: %v", m.options)
			}
		}
	}
	m.SetFocusRegion(layout.RegionTree)
	assertAbsent()
	m.SetFocusRegion(layout.PaneRegion(7))
	assertAbsent()

	m.SetScrollAvailable(true)
	var found int
	for _, k := range m.options {
		if k == keys.KeyShiftUp || k == keys.KeyShiftDown {
			found++
		}
	}
	if found != 2 {
		t.Fatalf("restoring host ownership yielded %d scroll keys, want 2: %v", found, m.options)
	}
}

// TestMenuArchiveRestoreActionByRowState pins WHICH mgmt verb the footer offers
// per row state (#1605): a live row offers KeyArchive, a resting row offers
// KeyRestore, and a creating row offers neither. The two are mutually exclusive —
// exactly one is ever present.
func TestMenuArchiveRestoreActionByRowState(t *testing.T) {
	for _, tc := range []struct {
		name        string
		id          string
		status      session.Status
		wantKill    bool
		wantArchive bool
		wantRestore bool
	}{
		{name: "running archives", id: "running-id", status: session.Running, wantKill: true, wantArchive: true},
		{name: "ready archives", id: "ready-id", status: session.Ready, wantKill: true, wantArchive: true},
		{name: "lost restores", id: "lost-id", status: session.Lost, wantKill: true, wantRestore: true},
		{name: "dead restores", id: "dead-id", status: session.Dead, wantKill: true, wantRestore: true},
		{name: "archived restores", id: "archived-id", status: session.Archived, wantKill: true, wantRestore: true},
		{name: "creating omits lifecycle actions", id: "pending-id", status: session.Loading},
		{name: "id-less omits lifecycle actions", status: session.Ready},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := &session.Instance{ID: tc.id}
			inst.SetStatusForTest(tc.status)
			m := NewMenu()
			m.SetInstance(inst)

			if got := menuHasOption(m, keys.KeyKill); got != tc.wantKill {
				t.Fatalf("KeyKill present = %v, want %v", got, tc.wantKill)
			}
			if got := menuHasOption(m, keys.KeyArchive); got != tc.wantArchive {
				t.Fatalf("KeyArchive present = %v, want %v", got, tc.wantArchive)
			}
			if got := menuHasOption(m, keys.KeyRestore); got != tc.wantRestore {
				t.Fatalf("KeyRestore present = %v, want %v", got, tc.wantRestore)
			}
		})
	}
}

// A create whose launch crossed the uncertainty boundary is deliberately inert:
// af cannot safely attach, archive, or restore it because the runtime identity was
// never confirmed. Its stable record is still the only cleanup handle the user
// has, though, so the footer must keep Kill available as a separate capability.
func TestMenuStartupUnknownOffersKillWithoutRuntimeActions(t *testing.T) {
	inst := readyUIInstance()
	inst.MarkStartupStateUnknown()
	m := NewMenu()
	m.SetInstance(inst)

	if !menuHasOption(m, keys.KeyKill) {
		t.Fatal("startup-unknown row has no Kill action")
	}
	for _, forbidden := range []keys.KeyName{
		keys.KeyArchive, keys.KeyRestore, keys.KeyEnter, keys.KeyAttach,
		keys.KeyNewTab, keys.KeyCloseTab, keys.KeyOpenPane,
	} {
		if menuHasOption(m, forbidden) {
			t.Fatalf("startup-unknown row exposes unsafe action %q", forbidden)
		}
	}
}

// TestMenuArchiveRestoreHintByRowState verifies the mgmt-group footer hint
// (#1605): a live row advertises `a archive`; a resting (archived/lost/dead) row
// advertises the dedicated `r restore` key instead. The two verbs live on
// separate keys — the footer shows exactly the one the selected row supports.
func TestMenuArchiveRestoreHintByRowState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status session.Status
		want   string
		reject string
	}{
		{name: "running shows archive", status: session.Running, want: "a archive", reject: "r restore"},
		{name: "ready shows archive", status: session.Ready, want: "a archive", reject: "r restore"},
		{name: "lost shows restore", status: session.Lost, want: "r restore", reject: "a archive"},
		{name: "dead shows restore", status: session.Dead, want: "r restore", reject: "a archive"},
		{name: "archived shows restore", status: session.Archived, want: "r restore", reject: "a archive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := &session.Instance{ID: "ui-test-session"}
			inst.SetStatusForTest(tc.status)
			m := NewMenu()
			m.SetInstance(inst)
			m.SetSize(160, 1)

			out := m.String()
			if !strings.Contains(out, tc.want) {
				t.Fatalf("footer missing %q for %s row:\n%s", tc.want, tc.name, out)
			}
			if strings.Contains(out, tc.reject) {
				t.Fatalf("footer unexpectedly shows %q for %s row:\n%s", tc.reject, tc.name, out)
			}
		})
	}
}

func menuHasOption(m *Menu, want keys.KeyName) bool {
	for _, k := range m.options {
		if k == want {
			return true
		}
	}
	return false
}

// TestMenuRestingRowKeepsRestoreAtNarrowWidth pins the #4755 footer lie: an
// archived/lost/dead row fed the FULL instance menu sheds `r restore` in the
// width drop order long before the dead live verbs (`t`, `w`, `1-9`) it also
// carries — so at a real terminal width the footer advertises actions the row
// cannot take and hides the one it can. A resting row must get its own compact
// menu instead, so `r` survives at the width the issue reports.
func TestMenuRestingRowKeepsRestoreAtNarrowWidth(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status session.Status
	}{
		{name: "archived", status: session.Archived},
		{name: "lost", status: session.Lost},
		{name: "dead", status: session.Dead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := &session.Instance{ID: "resting-id"}
			inst.SetStatusForTest(tc.status)
			m := NewMenu()
			m.SetInstance(inst)
			m.SetSize(80, 1)

			out := xansi.Strip(m.String())
			if !strings.Contains(out, "restore") {
				t.Fatalf("%s row at 80 cells must still advertise restore:\n%s", tc.name, out)
			}
		})
	}
}

// TestMenuRestingRowShedsDeleteBeforeRestore: `r restore` is the whole point
// of a resting row's footer, so it must outlast every droppable neighbor. The
// shared hintDropOrder serves the live row — where Delete is deliberately the
// last shed — and drops Restore early; applied to the compact resting menu
// that hid restore at ~50 cells while `D delete session` stayed (the #4755
// lie again, in miniature). The resting row sheds D first, restore last.
func TestMenuRestingRowShedsDeleteBeforeRestore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status session.Status
	}{
		{name: "archived", status: session.Archived},
		{name: "lost", status: session.Lost},
		{name: "dead", status: session.Dead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := &session.Instance{ID: "resting-id"}
			inst.SetStatusForTest(tc.status)
			m := NewMenu()
			m.SetInstance(inst)
			m.SetSize(50, 1)

			out := xansi.Strip(m.String())
			if !strings.Contains(out, "restore") {
				t.Fatalf("%s row at 50 cells must still advertise restore — it is the row's verb:\n%s", tc.name, out)
			}
			if strings.Contains(out, "delete session") {
				t.Fatalf("%s row at 50 cells must shed delete before restore:\n%s", tc.name, out)
			}
		})
	}
}

// TestMenuRestingRowDropsDeadLiveVerbs is the other half of the #4755 footer
// lie at ANY width: a resting row has no live surface, so the verbs that name
// one — attach/interact, tab create/close/rename/jump — must not be offered.
// The resting menu is the lifecycle verbs the row can actually take (delete,
// restore) plus the global keys — and, for Lost/Dead rows, `s open pane`
// (#5260): an archived row can never show a pane (pruneDeadPanes closes it on
// sight), but a lost/dead row's pane still renders its fallback content in
// ui/tab_pane.go, so the key works and the footer must say so.
func TestMenuRestingRowDropsDeadLiveVerbs(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       session.Status
		wantOpenPane bool
	}{
		{name: "archived", status: session.Archived, wantOpenPane: false},
		{name: "lost", status: session.Lost, wantOpenPane: true},
		{name: "dead", status: session.Dead, wantOpenPane: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := &session.Instance{ID: "resting-id"}
			inst.SetStatusForTest(tc.status)
			m := NewMenu()
			m.SetInstance(inst)
			m.SetSize(200, 1)

			out := xansi.Strip(m.String())
			for _, dead := range []string{
				"interact", "attach", "new tab", "del tab", "rename tab",
				"1-9/g go", "archive",
			} {
				if strings.Contains(out, dead) {
					t.Fatalf("%s row must not advertise %q — no live surface exists:\n%s", tc.name, dead, out)
				}
			}
			if gotOpenPane := strings.Contains(out, "open pane"); gotOpenPane != tc.wantOpenPane {
				t.Fatalf("%s row open-pane advertisement = %v, want %v:\n%s", tc.name, gotOpenPane, tc.wantOpenPane, out)
			}
			for _, want := range []string{"new", "delete session", "restore", "help", "quit"} {
				if !strings.Contains(out, want) {
					t.Fatalf("%s row footer must keep %q:\n%s", tc.name, want, out)
				}
			}
		})
	}
}

// TestMenuRestingLostDeadRowShedsOpenPaneBeforeRestore pins the #5260 shed
// order on the rows that own a pane surface: `s open pane` is a Lost/Dead
// row's second verb — the diagnostic the row exists to offer after restore —
// so it outlives delete and the conditional retry but still sheds before
// `r restore` when the bar runs out of room.
func TestMenuRestingLostDeadRowShedsOpenPaneBeforeRestore(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status session.Status
	}{
		{name: "lost", status: session.Lost},
		{name: "dead", status: session.Dead},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inst := &session.Instance{ID: "resting-id"}
			inst.SetStatusForTest(tc.status)
			m := NewMenu()
			m.SetInstance(inst)

			// 60 cells sheds only `D` from the Lost/Dead compact menu — both
			// surviving verbs must still be named.
			m.SetSize(60, 1)
			out := xansi.Strip(m.String())
			if !strings.Contains(out, "open pane") {
				t.Fatalf("%s row at 60 cells must still advertise open pane:\n%s", tc.name, out)
			}
			if !strings.Contains(out, "restore") {
				t.Fatalf("%s row at 60 cells must still advertise restore:\n%s", tc.name, out)
			}
			if strings.Contains(out, "delete session") {
				t.Fatalf("%s row at 60 cells must shed delete first:\n%s", tc.name, out)
			}

			// 44 cells forces the next shed: open pane goes, restore stays.
			m.SetSize(44, 1)
			out = xansi.Strip(m.String())
			if !strings.Contains(out, "restore") {
				t.Fatalf("%s row at 44 cells must keep restore — it is the row's verb:\n%s", tc.name, out)
			}
			if strings.Contains(out, "open pane") {
				t.Fatalf("%s row at 44 cells must shed open pane before restore:\n%s", tc.name, out)
			}
		})
	}
}

func TestMenuOffersRetryForUnconfirmedAccountHandoff(t *testing.T) {
	path := t.TempDir()
	base := readyUIInstance()
	base.Path = path
	data := base.ToInstanceData()
	data.Worktree = session.GitWorktreeData{
		RepoPath: path, WorktreePath: path, SessionName: data.Title, ExternalWorktree: true,
	}
	data.Account = "personal"
	data.PendingAccountSwap = &session.AccountSwapData{
		Manual: true, Mission: "continue", From: "work", To: "personal", ReplacementPanesStarted: true,
		MissionDeliveryStatus: session.PromptCouldNotConfirm,
	}
	inst, err := session.FromInstanceData(data)
	if err != nil {
		t.Fatal(err)
	}

	m := NewMenu()
	m.SetInstance(inst)
	if !menuHasOption(m, keys.KeyLimitRetry) {
		t.Fatalf("pending handoff has no retry option: %v", m.options)
	}
}

func TestMenuOffersRetryForUnconfirmedAgentHandoff(t *testing.T) {
	inst := readyUIInstance()
	if err := inst.Transition(session.BeginHandoff()); err != nil {
		t.Fatal(err)
	}
	mission := "continue the inherited work"
	inst.SetPendingHandoffMission(mission)
	if err := inst.BeginPendingHandoffMissionDelivery(mission); err != nil {
		t.Fatal(err)
	}
	if err := inst.RecordPendingHandoffMissionDelivery(mission, session.PromptCouldNotConfirm); err != nil {
		t.Fatal(err)
	}

	m := NewMenu()
	m.SetInstance(inst)
	if !menuHasOption(m, keys.KeyLimitRetry) {
		t.Fatalf("ambiguous agent handoff has no c retry option: %v", m.options)
	}
}

func TestMenuNewInstanceShowsSubmitProgramAndCancel(t *testing.T) {
	m := NewMenu()
	m.SetState(StateNewInstance)
	m.SetSize(80, 1)

	out := m.String()
	for _, want := range []string{"enter submit name", "tab change program", "esc cancel"} {
		if !strings.Contains(out, want) {
			t.Fatalf("new-instance footer missing %q:\n%s", want, out)
		}
	}
}

// TestMenuNewInstanceDropsPromptHintBeforeTheWayOut is the narrow-terminal
// guard for #1936. Adding a fourth hint took the naming row from ~62 to ~78
// cells, so it now overflows bars it used to fit — and the clamp cuts the RIGHT
// edge, i.e. `esc cancel`, the only advertised way out of the form (the #1083
// class). The prompt hint must be shed first instead: it advertises an optional
// field, while submit/change-program/cancel are the form's load-bearing verbs.
func TestMenuNewInstanceDropsPromptHintBeforeTheWayOut(t *testing.T) {
	// 52..78 is the band this change created: wide enough for the three
	// load-bearing verbs (51 cells) but not for the fourth hint. Below 52 even
	// the shed row overflows and the status bar's clamp takes over — that is
	// pre-existing behavior the drop list has never been able to fix.
	for _, width := range []int{78, 70, 60, 55} {
		m := NewMenu()
		m.SetState(StateNewInstance)
		m.SetNamingHasPrompt(true)
		m.SetSize(width, 1)
		out := m.String()

		for _, want := range []string{"enter submit name", "tab change program", "esc cancel"} {
			if !strings.Contains(out, want) {
				t.Fatalf("width %d dropped the load-bearing hint %q:\n%s", width, want, out)
			}
		}
		if strings.Contains(out, "initial prompt") {
			t.Fatalf("width %d kept the optional prompt hint in an overflowing row:\n%s", width, out)
		}
		for i, line := range strings.Split(out, "\n") {
			if got := lipgloss.Width(line); got > width {
				t.Fatalf("width %d: hint row line %d is %d cells wide:\n%s", width, i, got, out)
			}
		}
	}

	// At the standard 80-column terminal everything still fits — the drop is a
	// degradation, not the default.
	m := NewMenu()
	m.SetState(StateNewInstance)
	m.SetSize(80, 1)
	if out := m.String(); !strings.Contains(out, "initial prompt") {
		t.Fatalf("an 80-column bar must still advertise the prompt field:\n%s", out)
	}
}

// TestMenuNewInstancePromptHintSwapsAndDoesNotAlias covers the #1936 hint: the
// naming footer advertises the initial-prompt field, and marks it once the
// field holds text. The aliasing half is the part worth pinning — the swap
// builds a copy, because writing the "✓" variant into the shared
// newInstanceMenuOptions slice would leak it into every later naming form,
// including ones with no prompt at all.
func TestMenuNewInstancePromptHintSwapsAndDoesNotAlias(t *testing.T) {
	m := NewMenu()
	m.SetState(StateNewInstance)
	m.SetSize(120, 1)

	if out := m.String(); !strings.Contains(out, "initial prompt") {
		t.Fatalf("new-instance footer missing the initial-prompt hint:\n%s", out)
	}

	m.SetNamingHasPrompt(true)
	if out := m.String(); !strings.Contains(out, "initial prompt ✓") {
		t.Fatalf("footer must mark an attached prompt:\n%s", out)
	}

	// A fresh menu must be back to the unmarked hint: if the swap had mutated
	// the package-level slice in place, this would still read "✓".
	fresh := NewMenu()
	fresh.SetState(StateNewInstance)
	fresh.SetSize(120, 1)
	if out := fresh.String(); strings.Contains(out, "initial prompt ✓") {
		t.Fatalf("the prompt-hint swap leaked into the shared options slice:\n%s", out)
	}
}

// TestMenuNewInstanceBackendHintSwapsAndDoesNotAlias is the #1933 twin of the
// test above, and it exists as its own test because the two swaps now share one
// copy of the options slice: a second swap written in place would leak a "✓" into
// every later naming form, and a swap that rebuilt from the shared slice would
// undo its sibling.
func TestMenuNewInstanceBackendHintSwapsAndDoesNotAlias(t *testing.T) {
	m := NewMenu()
	m.SetState(StateNewInstance)
	m.SetSize(120, 1)

	if out := m.String(); !strings.Contains(out, "backend") {
		t.Fatalf("new-instance footer missing the backend hint:\n%s", out)
	}
	if out := m.String(); strings.Contains(out, "backend ✓") {
		t.Fatalf("an unpicked backend must not be marked as attached:\n%s", out)
	}

	m.SetNamingBackend(true)
	if out := m.String(); !strings.Contains(out, "backend ✓") {
		t.Fatalf("footer must mark an explicitly picked backend:\n%s", out)
	}

	// Both optional fields marked at once: neither swap may drop the other.
	m.SetNamingHasPrompt(true)
	out := m.String()
	if !strings.Contains(out, "backend ✓") || !strings.Contains(out, "initial prompt ✓") {
		t.Fatalf("both field hints must survive together:\n%s", out)
	}

	fresh := NewMenu()
	fresh.SetState(StateNewInstance)
	fresh.SetSize(120, 1)
	if out := fresh.String(); strings.Contains(out, "backend ✓") {
		t.Fatalf("the backend-hint swap leaked into the shared options slice:\n%s", out)
	}
}

// TestMenuNewInstanceAccountHintSwapsAndDoesNotAlias is the #3844 twin of the two
// tests above. Three swaps now share one copy of the options slice, so the same
// two failures are back in play: a swap written in place leaks a "✓" into every
// later naming form, and a swap that rebuilds from the shared slice undoes its
// siblings.
func TestMenuNewInstanceAccountHintSwapsAndDoesNotAlias(t *testing.T) {
	m := NewMenu()
	m.SetState(StateNewInstance)
	m.SetSize(140, 1)

	if out := m.String(); !strings.Contains(out, "account") {
		t.Fatalf("new-instance footer missing the account hint:\n%s", out)
	}
	if out := m.String(); strings.Contains(out, "account ✓") {
		t.Fatalf("an unpicked account must not be marked as attached:\n%s", out)
	}

	m.SetNamingAccount(true)
	if out := m.String(); !strings.Contains(out, "account ✓") {
		t.Fatalf("footer must mark a session scoped to a credential account:\n%s", out)
	}

	// All three optional fields marked at once: no swap may drop another.
	m.SetNamingHasPrompt(true)
	m.SetNamingBackend(true)
	out := m.String()
	for _, want := range []string{"account ✓", "backend ✓", "initial prompt ✓"} {
		if !strings.Contains(out, want) {
			t.Fatalf("every field hint must survive together, missing %q:\n%s", want, out)
		}
	}

	fresh := NewMenu()
	fresh.SetState(StateNewInstance)
	fresh.SetSize(140, 1)
	if out := fresh.String(); strings.Contains(out, "account ✓") {
		t.Fatalf("the account-hint swap leaked into the shared options slice:\n%s", out)
	}
}

// TestMenuNewInstanceShedsAccountHintFirst pins where #3844's hint sits in the
// drop list. Six hints take the naming row to 112 cells, so it has to shed
// somewhere — and it sheds FIRST, ahead of the backend hint the same rule put
// ahead of the prompt hint: it is the newest optional field, so dropping it is the
// only drop that takes nothing away from a user who already had it. The field
// still WORKS at every width, and the help overlay names it whatever the bar can
// fit.
func TestMenuNewInstanceShedsAccountHintFirst(t *testing.T) {
	for _, tc := range []struct {
		width                                int
		wantAccount, wantBackend, wantPrompt bool
	}{
		{200, true, true, true},
		{112, true, true, true},
		{110, false, true, true},
		{95, false, true, true},
		{88, false, false, true},
		{70, false, false, false},
	} {
		m := NewMenu()
		m.SetState(StateNewInstance)
		m.SetSize(tc.width, 1)
		out := m.String()

		for _, probe := range []struct {
			label string
			want  bool
		}{
			{"account", tc.wantAccount},
			{"backend", tc.wantBackend},
			{"initial prompt", tc.wantPrompt},
		} {
			if got := strings.Contains(out, probe.label); got != probe.want {
				t.Fatalf("width %d: %s hint present=%v, want %v:\n%s", tc.width, probe.label, got, probe.want, out)
			}
		}
		for _, want := range []string{"enter submit name", "tab change program", "esc cancel"} {
			if !strings.Contains(out, want) {
				t.Fatalf("width %d dropped the load-bearing hint %q:\n%s", tc.width, want, out)
			}
		}
		for i, line := range strings.Split(out, "\n") {
			if got := lipgloss.Width(line); got > tc.width {
				t.Fatalf("width %d: hint row line %d is %d cells wide:\n%s", tc.width, i, got, out)
			}
		}
	}
}

// TestMenuNewInstanceShedsBackendHintBeforeThePromptHint pins the shed ORDER the
// #1933 hint forced. Five hints take the naming row to ~92 cells, so an
// 80-column bar can advertise exactly one of the two optional fields, and #1936
// already committed that it would be the prompt: taking an affordance away from
// users who have it is worse than a new field arriving unadvertised at that one
// width. `esc cancel` — the only advertised way out of the form — survives every
// width, which is the property the drop list exists for at all (#1083).
func TestMenuNewInstanceShedsBackendHintBeforeThePromptHint(t *testing.T) {
	// 93 is where the full five-hint row starts fitting; below it the backend
	// hint sheds first and the prompt hint holds down to ~71.
	for _, tc := range []struct {
		width                   int
		wantBackend, wantPrompt bool
	}{
		{200, true, true},
		{120, true, true},
		{95, true, true},
		{88, false, true},
		{80, false, true},
		{70, false, false},
	} {
		m := NewMenu()
		m.SetState(StateNewInstance)
		m.SetSize(tc.width, 1)
		out := m.String()

		if got := strings.Contains(out, "backend"); got != tc.wantBackend {
			t.Fatalf("width %d: backend hint present=%v, want %v:\n%s", tc.width, got, tc.wantBackend, out)
		}
		if got := strings.Contains(out, "initial prompt"); got != tc.wantPrompt {
			t.Fatalf("width %d: prompt hint present=%v, want %v:\n%s", tc.width, got, tc.wantPrompt, out)
		}
		for _, want := range []string{"enter submit name", "tab change program", "esc cancel"} {
			if !strings.Contains(out, want) {
				t.Fatalf("width %d dropped the load-bearing hint %q:\n%s", tc.width, want, out)
			}
		}
		for i, line := range strings.Split(out, "\n") {
			if got := lipgloss.Width(line); got > tc.width {
				t.Fatalf("width %d: hint row line %d is %d cells wide:\n%s", tc.width, i, got, out)
			}
		}
	}
}

// (removed) TestMenuRemoteInstanceOmitsUnsupportedTabKeys — obsolete after
// #1592 Phase 4 PR7: the remote HookBackend now reports full parity
// (TabManagement=true), so a remote instance surfaces the t/w tab keys exactly
// like a local one. The "remote omits unsupported tab keys" behavior it guarded
// no longer exists.

// #2399: the hint row joins fragments on one line, so it takes the repo-wide
// " · " separator (CLAUDE.md copy conventions) rather than the " • " it used to
// render. Asserted on the real rendered row, not on the package var, so a future
// renderer that stops using `separator` cannot quietly reintroduce a bullet.
//
// The bullet check is scoped to what the menu itself emits: a hint's own DESC
// could legitimately contain one, and this row is the only thing under test.
func TestMenuJoinsHintsWithMiddleDot(t *testing.T) {
	m := NewMenu()
	m.SetInstance(readyUIInstance())
	m.SetSize(100, 1)

	out := m.String()
	if !strings.Contains(out, " · ") {
		t.Fatalf("hint row must join fragments with the middle dot separator:\n%s", out)
	}
	if strings.Contains(out, "•") {
		t.Fatalf("hint row still renders a bullet separator (#2399):\n%s", out)
	}
}

// The hint row is shed by WIDTH (hintDropOrder), so the separator's cell cost is
// load-bearing: one cell wider and some terminal size silently loses a hint that
// used to fit. U+00B7 and U+2022 are both East Asian Ambiguous and measure one
// cell, so the swap is free — but "measures the same" is exactly the kind of
// assumption that is true until a width table changes, so it is pinned here
// rather than reasoned about in a comment alone.
func TestMenuSeparatorIsWidthNeutral(t *testing.T) {
	if got := lipgloss.Width(separator); got != 3 {
		t.Fatalf("separator measures %d cells, want 3 — a wider separator sheds hints "+
			"at widths that used to fit (#2399/#1083)", got)
	}
	if got, want := lipgloss.Width(separator), lipgloss.Width(" • "); got != want {
		t.Fatalf("separator is %d cells but the bullet it replaced was %d; the drop order "+
			"was tuned against the old width", got, want)
	}
}

// The narrowest supported terminal is where a width regression would show first,
// so the row is checked there too: it must still fit its bar, and must not have
// been pushed onto the bullet-free path by simply dropping every hint.
func TestMenuMiddleDotFitsAtEightyColumns(t *testing.T) {
	m := NewMenu()
	m.SetInstance(readyUIInstance())
	m.SetSize(80, 1)

	out := m.String()
	if !strings.Contains(out, " · ") {
		t.Fatalf("80-column hint row must still join fragments with the middle dot:\n%s", out)
	}
	if strings.Contains(out, "•") {
		t.Fatalf("80-column hint row still renders a bullet separator (#2399):\n%s", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if w := lipgloss.Width(line); w > 80 {
			t.Fatalf("hint row overflows an 80-column bar at %d cells:\n%s", w, out)
		}
	}
}

func TestMenuNormalWidthSurfacesTabAndPaneManagement(t *testing.T) {
	m := NewMenu()
	m.SetInstance(readyUIInstance())
	m.SetSize(110, 1)

	out := m.String()
	for _, want := range []string{
		"D delete session",
		"t new tab",
		"w del tab",
		"1-9/g go",
		"s open pane",
		"tab focus",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("normal-width footer missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "S keep preview") {
		t.Fatalf("normal-width footer must not advertise keep preview without a preview:\n%s", out)
	}

	m.SetSplitPaneAvailable(true)
	if out = m.String(); !strings.Contains(out, "S keep preview") {
		t.Fatalf("normal-width footer missing keep-preview hint while preview is active:\n%s", out)
	}
}

func TestMenuSelftestWidthKeepsSelectedRowAndTabPaneHints(t *testing.T) {
	m := NewMenu()
	m.SetInstance(readyUIInstance())
	m.SetSize(110, 1)

	out := m.String()
	for _, want := range []string{
		"n new",
		"D delete session",
		"t new tab",
		"w del tab",
		"1-9/g go",
		"s open pane",
		"tab focus",
		"? help",
		"q quit",
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("selftest-width footer missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "↵ interact") {
		t.Fatalf("selftest-width footer should drop interact before tree-focus/selected-row/tab/pane hints:\n%s", out)
	}
}

// TestMenuPaneHintsFollowFocus pins the #1088/#1419 hint model: tree focus
// advertises the open-pane verb with the instance actions; split-pane is
// advertised only while a preview exists to commit; a focused
// workspace pane gets its own option set — attach/scroll on its binding,
// pane switching, open-pane, hide-pane.
func TestMenuPaneHintsFollowFocus(t *testing.T) {
	local := readyUIInstance()
	m := NewMenu()
	m.SetInstance(local)
	// The pane-focus `s` gate follows the STORE's selected instance
	// (SetOpenPaneTarget), not the row-target above; in the coherent case this
	// test models they are the same instance.
	m.SetOpenPaneTarget(local)

	has := func(want keys.KeyName) bool {
		for _, k := range m.options {
			if k == want {
				return true
			}
		}
		return false
	}

	m.SetFocusRegion(layout.RegionTree)
	if !has(keys.KeyOpenPane) || has(keys.KeySplitPane) || has(keys.KeyHidePane) {
		t.Errorf("tree focus must advertise open pane, not split/hide without a preview; options=%v", m.options)
	}
	if !has(keys.KeyNewTab) || !has(keys.KeyKill) {
		t.Errorf("tree focus keeps the instance actions; options=%v", m.options)
	}
	m.SetSplitPaneAvailable(true)
	if !has(keys.KeySplitPane) {
		t.Errorf("tree focus must advertise keep preview while a preview can be committed; options=%v", m.options)
	}
	m.SetSplitPaneAvailable(false)

	m.SetFocusRegion(layout.PaneRegion(7))
	// A SECOND visible pane, which is what makes ←/→ meaningful: with one pane
	// focusAdjacentPane has nowhere to move focus and the pair is gated off.
	m.SetPaneCycleAvailable(true)
	if !has(keys.KeyOpenPane) || has(keys.KeySplitPane) || !has(keys.KeyHidePane) ||
		!has(keys.KeyPanePrev) || !has(keys.KeyPaneNext) || !has(keys.KeyEnter) {
		t.Errorf("a focused pane must advertise pane focus/open/hide + attach, not split without a preview; options=%v", m.options)
	}
	if has(keys.KeyNewTab) {
		t.Errorf("pane focus swaps to the pane option set; options=%v", m.options)
	}
	m.SetSplitPaneAvailable(true)
	if !has(keys.KeySplitPane) {
		t.Errorf("a focused pane must advertise keep preview while a preview can be committed; options=%v", m.options)
	}
}

// TestMenuPaneFocusOpenPaneGatesOnSelection pins the footer-honesty fix for
// the pane-focus context. `s` (open pane) resolves the store's selected
// instance regardless of which region holds focus (handleOpenPane in
// app/handle_panes.go), so a focused pane alone does NOT make it live: on cold
// start the auto-opened pane never selects a sidebar row (#1099), leaving the
// selection nil and `s` to refuse "No session under the cursor". Per the #2935
// doctrine the bar must not advertise a key that cannot fire from the state it
// is shown in. The pane-focus footer therefore gates `s` on the STORE's
// selection (fed via SetOpenPaneTarget — what handleOpenPane resolves — NOT the
// tree's row-scoped m.instance) so live and lost/dead selections offer `s`; a
// nil selection and an archived selection (whose pane surface is gone) do not.
// Enter/o/x act on the focused pane's OWN binding and stay advertised
// unconditionally — they degrade honestly even with no selection.
func TestMenuPaneFocusOpenPaneGatesOnSelection(t *testing.T) {
	has := func(m *Menu, want keys.KeyName) bool {
		for _, k := range m.options {
			if k == want {
				return true
			}
		}
		return false
	}

	// Cold-start shape: pane focused, no selection at all (the cursor rests on
	// the Instances header by design — launch never auto-selects a row).
	m := NewMenu()
	m.SetFocusRegion(layout.PaneRegion(7))
	if has(m, keys.KeyOpenPane) {
		t.Errorf("pane focus with no selection must NOT advertise `s` — handleOpenPane refuses with no instance; options=%v", m.options)
	}
	if !has(m, keys.KeyEnter) || !has(m, keys.KeyAttach) || !has(m, keys.KeyHidePane) {
		t.Errorf("pane focus with no selection must keep Enter/o/x — they act on the focused pane, not the selection; options=%v", m.options)
	}

	// A live selection resolves `s` → advertise it, even when the tree's
	// row-scoped target (m.instance) is nil. That is the header case the review
	// on this PR caught: cursor moves onto a section header, RowVerbTarget
	// returns nil for a live binding, but the store keeps the selection and `s`
	// still opens it. The gate must follow the store selection — not the row
	// target — or ordinary navigation hides a working affordance.
	m.SetInstance(nil)
	m.SetOpenPaneTarget(readyUIInstance())
	if !has(m, keys.KeyOpenPane) {
		t.Errorf("pane focus with a live selection but a nil row target must still advertise `s`; options=%v", m.options)
	}

	// An archived selection cannot hold a pane (pruneDeadPanes reaps it) and
	// handleOpenPane refuses it — must NOT advertise `s`, mirroring the
	// instance-row resting menu.
	archived := &session.Instance{ID: "archived-id"}
	archived.SetStatusForTest(session.Archived)
	m.SetOpenPaneTarget(archived)
	if has(m, keys.KeyOpenPane) {
		t.Errorf("pane focus with an archived selection must NOT advertise `s` — its pane surface is gone; options=%v", m.options)
	}
	if !has(m, keys.KeyEnter) || !has(m, keys.KeyAttach) || !has(m, keys.KeyHidePane) {
		t.Errorf("pane focus with an archived selection must still keep Enter/o/x; options=%v", m.options)
	}

	// A lost/dead resting selection keeps its fallback pane surface, so `s`
	// works there and the footer must say so (#5260) — for both focus contexts.
	for _, status := range []session.Status{session.Lost, session.Dead} {
		resting := &session.Instance{ID: "resting-id"}
		resting.SetStatusForTest(status)
		m.SetOpenPaneTarget(resting)
		if !has(m, keys.KeyOpenPane) {
			t.Errorf("pane focus with a %v selection must advertise `s` — its fallback pane still renders; options=%v", status, m.options)
		}
	}

	// Clearing the selection again drops `s` — the gate is live, not latched.
	m.SetOpenPaneTarget(nil)
	if has(m, keys.KeyOpenPane) {
		t.Errorf("pane focus must drop `s` again once the selection clears; options=%v", m.options)
	}
}

// TestMenuProjectsFocusFooterIsHonest pins the #1620 fix: with the bottom
// Projects section focused, the footer advertises exactly the section's live
// affordances — Enter switch and `/` search — plus the cross-region
// focus/help/quit. It must NOT fall through to the instance verbs (n new,
// D kill, s open pane), which are all no-ops there now, so the footer never
// advertises a key that does nothing.
func TestMenuProjectsFocusFooterIsHonest(t *testing.T) {
	m := NewMenu()
	m.SetInstance(readyUIInstance())
	m.SetFocusRegion(layout.RegionProjects)
	// A row under the cursor, which is what makes Enter and `D` live at all.
	// The empty section is the same honesty question one state further out and
	// has its own test: handleProjectsFocus consumes both as no-ops with no rows.
	m.SetProjectRowsAvailable(true)

	has := func(want keys.KeyName) bool {
		for _, k := range m.options {
			if k == want {
				return true
			}
		}
		return false
	}

	if !has(keys.KeySwitchProjectRow) || !has(keys.KeySearch) {
		t.Errorf("Projects focus must advertise switch + search; options=%v", m.options)
	}
	if !has(keys.KeyTab) || !has(keys.KeyHelp) || !has(keys.KeyQuit) {
		t.Errorf("Projects focus keeps the focus/help/quit chrome; options=%v", m.options)
	}
	for _, leak := range []keys.KeyName{keys.KeyNew, keys.KeyKill, keys.KeyOpenPane, keys.KeyNewTab} {
		if has(leak) {
			t.Errorf("Projects focus must not advertise instance verb %v (it is a no-op there); options=%v", leak, m.options)
		}
	}

	m.SetSize(120, 1)
	out := m.String()
	if !strings.Contains(out, "search") || !strings.Contains(out, "switch") {
		t.Fatalf("Projects footer must render switch + search:\n%s", out)
	}
	if strings.Contains(out, "new") {
		t.Fatalf("Projects footer must not render the instance 'new' verb:\n%s", out)
	}
}

func TestMenuNarrowPaneFocusDoesNotShowHideWithoutOpen(t *testing.T) {
	m := NewMenu()
	m.SetInstance(readyUIInstance())
	// A live selection is in scope (the pane-focus `s` gate reads it), so the
	// recovery/open action stays advertised alongside `x hide pane`.
	m.SetOpenPaneTarget(readyUIInstance())
	m.SetFocusRegion(layout.PaneRegion(7))
	m.SetSize(80, 1)

	out := m.String()
	if strings.Contains(out, "hide pane") && !strings.Contains(out, "open pane") {
		t.Fatalf("narrow pane footer must not show hide without the recovery/open action:\n%s", out)
	}
}

// TestMenuCollapsesTheScrollPairIntoOneHint is #2580 item 1. Both scroll
// bindings carry the identical desc "scroll pane", so the row spent 44 cells
// saying one thing twice — `ctrl+u scroll pane · ctrl+d scroll pane` — in
// a row that sheds hints by width. The pair renders as one chip, the form the
// help overlay already uses for it.
func TestMenuCollapsesTheScrollPairIntoOneHint(t *testing.T) {
	m := NewMenu()
	m.SetInstance(readyUIInstance())
	m.SetScrollAvailable(true)
	m.SetSize(200, 1)

	out := xansi.Strip(m.String())
	if got := strings.Count(out, "scroll pane"); got != 1 {
		t.Fatalf("the scroll description renders %d times, want 1:\n%s", got, out)
	}
	if !strings.Contains(out, "ctrl+u/ctrl+d scroll pane") {
		t.Fatalf("the pair must render as one chip:\n%s", out)
	}
}

// The chip's key glyphs come from the effective bindings, so a [keys] rebind
// shows through — the reason this is a renderer pairing rather than a pinned
// helpLabel, which only covers the default binding.
func TestMenuScrollChipFollowsRebinds(t *testing.T) {
	t.Cleanup(func() {
		if err := keys.ApplyOverrides(nil); err != nil {
			t.Fatalf("restoring default keymap: %v", err)
		}
	})
	if err := keys.ApplyOverrides(map[string][]string{
		"scroll_up":   {"ctrl+b"},
		"scroll_down": {"ctrl+f"},
	}); err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}

	m := NewMenu()
	m.SetInstance(readyUIInstance())
	m.SetScrollAvailable(true)
	m.SetSize(200, 1)

	out := xansi.Strip(m.String())
	if !strings.Contains(out, "ctrl+b/ctrl+f scroll pane") {
		t.Fatalf("the chip must name the effective bindings:\n%s", out)
	}
}

// Collapsing the pair must not cost either key its click target: the cells
// under each glyph still press that key.
func TestMenuScrollChipKeepsBothClickZones(t *testing.T) {
	m := NewMenu()
	reg := zones.NewRegistry()
	m.SetZoneRegistry(reg)
	m.SetOrigin(layout.Point{})
	m.SetInstance(readyUIInstance())
	m.SetScrollAvailable(true)
	m.SetSize(200, 1)

	reg.Reset()
	line := strings.Split(xansi.Strip(m.String()), "\n")[0]

	for _, want := range []string{"ctrl+u", "ctrl+d"} {
		r, ok := reg.Find(zones.StatusHint(want))
		if !ok {
			t.Fatalf("no click zone for %q; got %v", want, reg.IDs())
		}
		if got := cellSlice(line, r.X, r.X+r.W); got != want {
			t.Fatalf("the %q zone covers %q, want the key's own glyph", want, got)
		}
	}
}

// tabbedUIInstance builds a Ready-status instance whose three-tab roster clears
// the move-tab chip's TabCount() >= 3 gate (ui/menu.go). readyUIInstance leaves
// Tabs nil, so its TabCount() is 0 and the move-tab pair never renders — useless
// for the move-tab chip tests below, which set Tabs explicitly the way the
// session-package tab tests do. A bare Instance falls back to LocalBackend's
// capabilities, so the TabManagement half of the gate is already satisfied.
func tabbedUIInstance(t *testing.T) *session.Instance {
	t.Helper()
	i := &session.Instance{ID: "tab-test-session"}
	i.SetStatusForTest(session.Ready)
	i.Tabs = []*session.Tab{{ID: "a"}, {ID: "b"}, {ID: "c"}}
	return i
}

// TestMenuCollapseMoveTabPairIntoOneHint mirrors the scroll pair's collapse test:
// with the default < / > bindings and three movable tabs, the pair advertises as
// ONE "</> move tab" chip. It pins the default (no override) shape the
// suppression tests below must degrade cleanly from — the fix must not regress
// the normal two-key collapse.
func TestMenuCollapseMoveTabPairIntoOneHint(t *testing.T) {
	m := NewMenu()
	m.SetInstance(tabbedUIInstance(t))
	m.SetSize(200, 1)

	out := xansi.Strip(m.String())
	if got := strings.Count(out, "move tab"); got != 1 {
		t.Fatalf("the move-tab description renders %d times, want 1:\n%s", got, out)
	}
	if !strings.Contains(out, "</> move tab") {
		t.Fatalf("the move-tab pair must collapse into one chip:\n%s", out)
	}
}

// TestMoveTabChipNoDanglingSlashOnPartnerSuppress: a valid [keys] override
// rebinds quit onto ">", move_tab_right's only default, so keys.buildMaps
// suppresses move_tab_right to zero active keys (Help().Key == ""). The footer
// must NOT collapse the pair over the empty partner glyph — it must show the
// surviving "< move tab" single-key chip, not the malformed "</ move tab" with
// its dangling slash. Pins the partner direction; the leading-direction
// sibling below pins the other half of the fix. Dispatch is unaffected; this
// is a rendering-only defect.
func TestMoveTabChipNoDanglingSlashOnPartnerSuppress(t *testing.T) {
	t.Cleanup(func() {
		if err := keys.ApplyOverrides(nil); err != nil {
			t.Fatalf("restoring default keymap: %v", err)
		}
	})
	// Cross-action: rebinding quit to ">" takes move_tab_right's only default.
	if err := keys.ApplyOverrides(map[string][]string{"quit": {">"}}); err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}
	m := NewMenu()
	m.SetInstance(tabbedUIInstance(t))
	m.SetSize(200, 1)

	out := xansi.Strip(m.String())
	if strings.Contains(out, "/ move tab") {
		t.Fatalf("move-tab chip malforms with a dangling slash over the empty partner:\n%s", out)
	}
	if !strings.Contains(out, "< move tab") {
		t.Fatalf("the surviving direction must render as a single-key '< move tab' chip:\n%s", out)
	}
	if got := strings.Count(out, "move tab"); got != 1 {
		t.Fatalf("the move-tab chip must render once, got %d:\n%s", got, out)
	}
	// The override took effect: quit now fires on ">", advertised as "> quit".
	if !strings.Contains(out, "> quit") {
		t.Fatalf("the quit override must still be advertised:\n%s", out)
	}
}

// TestMoveTabChipNoDanglingSlashOnLeadingSuppress pins the leading direction,
// which a partner-only guard misses. Rebinding new_tab onto "<" (move_tab_left's
// only default) suppresses the LEADING half: the pair still collapses over the
// now-empty leading glyph, yielding "/> move tab". This test fails on a fix that
// only checks the partner is non-empty and passes only when the empty leading
// half is skipped entirely before the collapse decision.
func TestMoveTabChipNoDanglingSlashOnLeadingSuppress(t *testing.T) {
	t.Cleanup(func() {
		if err := keys.ApplyOverrides(nil); err != nil {
			t.Fatalf("restoring default keymap: %v", err)
		}
	})
	// new_tab = "<" takes move_tab_left's only default.
	if err := keys.ApplyOverrides(map[string][]string{"new_tab": {"<"}}); err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}
	m := NewMenu()
	m.SetInstance(tabbedUIInstance(t))
	m.SetSize(200, 1)

	out := xansi.Strip(m.String())
	if strings.Contains(out, "/> move tab") {
		t.Fatalf("move-tab chip malforms with a dangling slash over the empty leading half:\n%s", out)
	}
	if !strings.Contains(out, "> move tab") {
		t.Fatalf("the surviving direction must render as a single-key '> move tab' chip:\n%s", out)
	}
	if got := strings.Count(out, "move tab"); got != 1 {
		t.Fatalf("the move-tab chip must render once, got %d:\n%s", got, out)
	}
}

// TestMoveTabChipAbsentsWhenBothHalvesSuppress pins the both-suppressed direction:
// "<" taken by new_tab and ">" taken by quit leave neither move-tab key live. The
// chip must disappear entirely (not a bare "/ move tab"), and the row must close
// up cleanly between its tab-group neighbours with a single separator.
func TestMoveTabChipAbsentsWhenBothHalvesSuppress(t *testing.T) {
	t.Cleanup(func() {
		if err := keys.ApplyOverrides(nil); err != nil {
			t.Fatalf("restoring default keymap: %v", err)
		}
	})
	if err := keys.ApplyOverrides(map[string][]string{"new_tab": {"<"}, "quit": {">"}}); err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}
	m := NewMenu()
	m.SetInstance(tabbedUIInstance(t))
	m.SetSize(200, 1)

	out := xansi.Strip(m.String())
	if got := strings.Count(out, "move tab"); got != 0 {
		t.Fatalf("with both move-tab halves suppressed the chip must not render, got %d:\n%s", got, out)
	}
	// The surviving tab-group chips remain and close up with one separator — no
	// dangling separator where the move-tab chip used to sit.
	if !strings.Contains(out, "rename tab") || !strings.Contains(out, "1-9/g go") {
		t.Fatalf("the tab-group neighbours must still render:\n%s", out)
	}
	if strings.Contains(out, "rename tab ·  1-9/g go") {
		t.Fatalf("the row must not leave a double separator where the move-tab chip was:\n%s", out)
	}
}

// The next two cover the pre-existing scroll pair (in hintPairs since the
// scroll pair was introduced), which has the identical latent defect — a valid
// override that fully suppresses one scroll half must collapse cleanly too.

// TestScrollChipNoDanglingSlashOnPartnerSuppress: archive = "ctrl+d" takes
// scroll_down's only default, suppressing the partner. The chip must degrade to
// "ctrl+u scroll pane", not "ctrl+u/ scroll pane".
func TestScrollChipNoDanglingSlashOnPartnerSuppress(t *testing.T) {
	t.Cleanup(func() {
		if err := keys.ApplyOverrides(nil); err != nil {
			t.Fatalf("restoring default keymap: %v", err)
		}
	})
	if err := keys.ApplyOverrides(map[string][]string{"archive": {"ctrl+d"}}); err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}
	m := NewMenu()
	m.SetInstance(readyUIInstance())
	m.SetScrollAvailable(true)
	m.SetSize(200, 1)

	out := xansi.Strip(m.String())
	if strings.Contains(out, "/ scroll pane") {
		t.Fatalf("scroll chip malforms with a dangling slash over the empty partner:\n%s", out)
	}
	if !strings.Contains(out, "ctrl+u scroll pane") {
		t.Fatalf("the surviving direction must render as a single-key chip:\n%s", out)
	}
	if got := strings.Count(out, "scroll pane"); got != 1 {
		t.Fatalf("the scroll chip must render once, got %d:\n%s", got, out)
	}
}

// TestScrollChipNoDanglingSlashOnLeadingSuppress: up = "ctrl+u" takes
// scroll_up's only default, suppressing the leading half. The chip must degrade
// to "ctrl+d scroll pane", not "/ctrl+d scroll pane".
func TestScrollChipNoDanglingSlashOnLeadingSuppress(t *testing.T) {
	t.Cleanup(func() {
		if err := keys.ApplyOverrides(nil); err != nil {
			t.Fatalf("restoring default keymap: %v", err)
		}
	})
	if err := keys.ApplyOverrides(map[string][]string{"up": {"ctrl+u"}}); err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}
	m := NewMenu()
	m.SetInstance(readyUIInstance())
	m.SetScrollAvailable(true)
	m.SetSize(200, 1)

	out := xansi.Strip(m.String())
	if strings.Contains(out, "/ctrl+d scroll pane") {
		t.Fatalf("scroll chip malforms with a dangling slash over the empty leading half:\n%s", out)
	}
	if !strings.Contains(out, "ctrl+d scroll pane") {
		t.Fatalf("the surviving direction must render as a single-key chip:\n%s", out)
	}
	if got := strings.Count(out, "scroll pane"); got != 1 {
		t.Fatalf("the scroll chip must render once, got %d:\n%s", got, out)
	}
}

// The footer must not offer a key that cannot fire from the state it is shown
// in. menu.go already gates several — `S keep preview` on a live preview (#1419),
// the scroll pair on a truthful history owner, tab verbs on TabManagement,
// retry/handoff on a limit wall — and the whole tree row on StateEmpty. These
// two were the ungated ones, and each is a documented no-op in the state it was
// still advertised in.

// ←/→ move focus between VISIBLE panes; focusAdjacentPane returns early below
// two of them, so with one pane open the pair does nothing at all.
func TestMenuHidesPaneCycleWithNothingToCycleTo(t *testing.T) {
	m := NewMenu()
	m.SetInstance(readyUIInstance())
	m.SetFocusRegion(layout.PaneRegion(1))
	m.SetSize(200, 1)

	out := xansi.Strip(m.String())
	if strings.Contains(out, "prev pane") || strings.Contains(out, "next pane") {
		t.Fatalf("one visible pane has nowhere to move focus to:\n%s", out)
	}

	m.SetPaneCycleAvailable(true)
	out = xansi.Strip(m.String())
	if !strings.Contains(out, "prev pane") || !strings.Contains(out, "next pane") {
		t.Fatalf("a second visible pane makes the pair live and it must be offered:\n%s", out)
	}
}

// Enter and `D` in the Projects section act on the CURSOR'S ROW.
// handleProjectsFocus consumes both as no-ops when SelectedProject reports
// false, which is every time the section is empty.
func TestMenuHidesProjectRowVerbsWithNoRows(t *testing.T) {
	m := NewMenu()
	m.SetFocusRegion(layout.RegionProjects)
	m.SetSize(200, 1)

	out := xansi.Strip(m.String())
	if strings.Contains(out, "switch") || strings.Contains(out, "delete project") {
		t.Fatalf("an empty Projects section has no row for these to act on:\n%s", out)
	}
	// The section is still escapable and searchable — gating the row verbs must
	// not strand the user in it.
	for _, want := range []string{"search", "focus", "help", "quit"} {
		if !strings.Contains(out, want) {
			t.Fatalf("the way out of the section must survive; missing %q:\n%s", want, out)
		}
	}

	m.SetProjectRowsAvailable(true)
	out = xansi.Strip(m.String())
	if !strings.Contains(out, "switch") || !strings.Contains(out, "delete project") {
		t.Fatalf("with a row under the cursor both verbs are live and must be offered:\n%s", out)
	}
}

// The gate must not disturb the row's group styling/separators, which are
// computed from indices into the option slice.
func TestMenuProjectsRowStaysWellFormedWhenGated(t *testing.T) {
	for _, rows := range []bool{false, true} {
		m := NewMenu()
		m.SetFocusRegion(layout.RegionProjects)
		m.SetProjectRowsAvailable(rows)
		m.SetSize(200, 1)

		out := xansi.Strip(m.String())
		if strings.Contains(out, "  │") || strings.Contains(out, "│  ·") {
			t.Fatalf("rows=%v: dangling separator in the hint row:\n%s", rows, out)
		}
		if strings.HasPrefix(strings.TrimSpace(out), "·") || strings.HasPrefix(strings.TrimSpace(out), "│") {
			t.Fatalf("rows=%v: the row must not open with a separator:\n%s", rows, out)
		}
	}
}
