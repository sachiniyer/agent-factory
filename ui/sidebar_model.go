package ui

import (
	"fmt"
	"sort"
	"time"

	"github.com/sachiniyer/agent-factory/session"
	"github.com/sachiniyer/agent-factory/ui/layout"
	"github.com/sachiniyer/agent-factory/ui/layout/zones"
	"github.com/sachiniyer/agent-factory/ui/store"
	"github.com/sachiniyer/agent-factory/ui/tree"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
)

// SidebarSectionKind identifies the type of sidebar section. Since the layout
// cutover (#1024 PR 4) the left rail is the instances tree only — tasks moved
// to the automations strip and hooks behind an overlay — so Instances is the
// sole section; the kind survives on SidebarItem so selection reads stay
// structured.
type SidebarSectionKind int

const (
	SectionInstances SidebarSectionKind = iota
	// SectionArchived holds archived sessions (#1028) in a folder pinned at the
	// bottom of the rail, collapsed by default. Its rows are instance rows like
	// the Instances section's (ItemIndex is a projection index), but flat — an
	// archived session has no live tabs and is not attachable. The header is
	// hidden entirely when no session is archived, so the folder only appears
	// once there is something in it.
	SectionArchived
)

// SidebarItem represents one visible row in the sidebar. Within the Instances
// section a non-header row is either an instance row or — the tree dimension
// added by #1024 PR 3 — one of the instance's tab children (IsTab set,
// TabIndex the 0-based tab slot). For tab rows ItemIndex still identifies the
// parent instance, so "which instance is selected" reads uniformly off any
// non-header row.
type SidebarItem struct {
	Kind      SidebarSectionKind
	IsHeader  bool
	ItemIndex int // index within the section's children (instances/tasks)
	IsTab     bool
	TabIndex  int // 0-based tab slot; meaningful only when IsTab
	// Tree is the row's place in the session tree (#8899): its depth, and for
	// a session row with sessions below it, how many and whether they are
	// drawn. A tab row carries its session's mark.
	Tree tree.TreeMark
}

// SidebarSection holds state for one collapsible section.
type SidebarSection struct {
	Kind     SidebarSectionKind
	Title    string
	Expanded bool
}

// isInstanceRow reports whether item is a selectable instance row — a non-header
// row in either the Instances or Archived section (#1028). Both carry a
// projection ItemIndex; the difference is only which folder they render under.
func isInstanceRow(item SidebarItem) bool {
	return !item.IsHeader && (item.Kind == SectionInstances || item.Kind == SectionArchived)
}

// partitionByArchived splits projection indices into live and archived (#1028).
// Live rows keep the projection's stable order (root-first, then oldest-first by
// CreatedAt — see LessInstanceOrder). Archived rows are re-sorted NEWEST-created
// first (#1605): the archive folder reads as a most-recent-on-top history, the
// inverse of the live tree, rather than inheriting the oldest-first projection
// order. Only the archived group is reordered; the live partition is untouched.
// Title breaks a CreatedAt tie so the order is total and never jitters.
func partitionByArchived(instances []*session.Instance) (live, archived []int) {
	for i, inst := range instances {
		if inst != nil && inst.ShownArchived() {
			archived = append(archived, i)
		} else {
			live = append(live, i)
		}
	}
	sort.SliceStable(archived, func(a, b int) bool {
		ia, ib := instances[archived[a]], instances[archived[b]]
		if !ia.CreatedAt.Equal(ib.CreatedAt) {
			return ia.CreatedAt.After(ib.CreatedAt)
		}
		return ia.Title < ib.Title
	})
	return live, archived
}

var sectionHeaderStyle = lipgloss.NewStyle().
	Bold(true).
	Foreground(activeTheme.Ink)

var sectionHeaderSelectedStyle = lipgloss.NewStyle().
	Bold(true).
	Background(activeTheme.SurfaceRaised).
	Foreground(activeTheme.Ink)

var windowIndicatorStyle = lipgloss.NewStyle().
	Foreground(activeTheme.InkMuted)

var mainTitle = lipgloss.NewStyle().
	Background(activeTheme.Surface).
	Bold(true).Underline(true).Foreground(activeTheme.Ink)

// blurredTitle keeps context in ink when focus is elsewhere; the active
// heading alone has an underline.
var blurredTitle = lipgloss.NewStyle().
	Background(activeTheme.Surface).
	Foreground(activeTheme.Ink)

// Sidebar is the unified left navigation pane with collapsible sections. It is
// a VIEW over the store.Projection (#1024 PR 2): the instance/task/hook data —
// and the cross-pane selection — live in the store, written by the snapshot
// reconcile and the session-control handlers. The sidebar owns only its local
// UI state: the flattened row list, the cursor over it, expansion state, and
// the scroll window.
//
// Since #1024 PR 3 the Instances section is a TREE: each instance row carries
// its tabs as expandable children (the same slots the tab bar shows, via
// tree.TabLabels), and the cursor can rest on an instance row OR a tab row.
// Expansion policy: the display-selected instance auto-expands and every other
// instance collapses, keeping the row count ≈ instances + selected-instance
// tabs; h/← collapses the selected instance explicitly (treeCollapsed) until
// l/→ re-expands it or the selection moves on. Landing the cursor on a tab row
// drives the store's active tab, which is what retargets the content pane.
type Sidebar struct {
	proj *store.Projection

	sections     []SidebarSection
	visibleItems []SidebarItem
	selectedIdx  int
	// rowInstances is the instance list visibleItems was built from, copied at
	// that rebuild: every item's ItemIndex indexes it. The projection's own list
	// can change before the next rebuild, so this is what names the row the
	// cursor was on when syncFromStore decides where it goes next (#7229).
	rowInstances []*session.Instance

	// seenSig is the structure signature (structureSig) visibleItems was last
	// derived from. The store is written directly by event-loop handlers
	// without notifying the sidebar, so every public method lazily re-derives
	// via syncFromStore before touching the row list. A plain store version is
	// no longer enough (pre-PR 3 seenVersion): the tree's row STRUCTURE also
	// depends on per-instance state mutated in place without a version bump —
	// the selected instance's tab slots (an out-of-band tab create/close
	// reconciles tabs onto the same pointer) and its transient-ness (a kill
	// flips it to Deleting, force-collapsing it) — so those inputs are folded
	// into the signature. seenSelSeq tracks the store's SelectInstance
	// assertions the cursor has honored.
	seenSig    string
	seenSelSeq uint64

	// treeCollapsed is the display-selected instance whose tab children the
	// user explicitly collapsed (h/←). Matched by SESSION identity (sameSession:
	// the stable ID, pointer for a legacy id-less row) so a #765 same-title
	// kill+recreate swap — which mints a new instance and ID carrying the old
	// title — is detected and the override cleared, while a same-session pointer
	// replacement (instanceStartedMsg swapping a disk-built copy, #5651) keeps
	// the user's fold. Every newly selected instance starts auto-expanded
	// (collapse-by-default applies to non-selected instances).
	treeCollapsed *session.Instance

	// treeOpen holds the session rows unfolded in the session tree (#8899),
	// by stable id, for this run of the TUI; every parent starts folded.
	// treeVer counts its changes for structureSig.
	treeOpen map[string]bool
	treeVer  int

	// lastCursor* remember the identity of the last instance-section row the
	// cursor rested on (tab -1 = the instance row itself). The reconcile's #969
	// re-pin asserts only the instance; this memo restores the tab sub-selection
	// too. lastCursorInst is matched by row identity (store.SameRow), which
	// follows a same-title replacement but never the naming row's draft title
	// (#7060). Stable IDs carry same-session reorders; names cover the same-title
	// replacement domain plus agent/legacy ID-less tabs. Slot is only the final
	// fallback when the older memo has no usable identity.
	lastCursorInst       *session.Instance
	lastCursorInstanceID string
	lastCursorTabID      string
	lastCursorTabName    string
	lastCursorTab        int

	// scrollOffset is the index into visibleItems of the first rendered row
	// when the list is too tall for the allocation. It is adjusted lazily in
	// String() (rebuilds can shift indices between renders), scrolling
	// minimally so the selected row stays visible.
	scrollOffset int

	// renderedStart/renderedEnd bracket the visibleItems indices the fitted
	// window last put on screen — the only rows whose ▾ marker is visible.
	// RowVerbTarget's resting-binding fallback consults them rather than the
	// full item list: a bound row scrolled outside the window carries no ▾
	// marker on screen, so no row verb may resolve to it (#4755 review).
	// rebuildVisibleItems drops hasRendered because the bounds describe the
	// OLD list; RowVerbTarget refits on demand (ensureRenderedWindow) so the
	// check always answers against the rows the next frame will paint.
	renderedStart, renderedEnd int
	hasRendered                bool

	// filter is the rail status filter (#8449 TP-2, sidebar_filter.go): the
	// states whose rows the rail leaves out. Zero value hides nothing.
	filter railFilter
	// railPin is the archived row the cursor rests on, kept exempt from the
	// filter because pushSelection never records an archived row as the store
	// binding (it writes only live SectionInstances rows). SetSelectedInstance
	// pins its target before the rebuilds that run while the store still
	// selects the old row; afterCursorMove's maintainRailPin then keeps the
	// pin on the archived row the cursor landed on until the cursor leaves it
	// (or nil when the cursor is off archived rows), so a hidden archived pick
	// survives the syncs the pick handler itself fires.
	railPin *session.Instance
	// railReleased is a store binding SetRailStatesShown took the exemption
	// from (#8580): the cursor rested on a pinned archived row while the user
	// switched off the state of the live row still bound behind it. The row
	// leaves the rail but stays bound for the workspace; pushSelection clears
	// the mark once the cursor binds a row again.
	railReleased *session.Instance

	// Rendering
	renderer *tree.InstanceRenderer
	height   int
	width    int
	focused  bool

	// projectName is the active project's display name (repo basename), shown
	// in the title chip so the rail always names which project is in view after
	// an in-place project switch (#1461). Empty falls back to "Agent Factory".
	projectName string
	// projectColor is the active project's registry colour (#rrggbb), drawn
	// as a swatch before projectName in the title chip (#8449 TP-11). Empty
	// draws none.
	projectColor string

	// rect is the pane's screen rect (SetRect); zone registration needs the
	// absolute origin, not just the size.
	rect layout.Rect
	// zones is the shared mouse hit-test registry (#1024 R4). String()
	// registers a rect per interactive row every frame; nil (ui unit tests
	// that never wire a registry) skips registration.
	zones *zones.Registry
}

// NewSidebar creates a new sidebar rendering the given projection.
func NewSidebar(proj *store.Projection) *Sidebar {
	s := &Sidebar{
		proj: proj,
		sections: []SidebarSection{
			{Kind: SectionInstances, Title: "Sessions", Expanded: true},
			// Archived (#1028): pinned last, collapsed by default. Rendered only
			// when it holds archived sessions (rebuildVisibleItems skips the empty
			// folder).
			{Kind: SectionArchived, Title: "Archived", Expanded: false},
		},
		renderer:      tree.NewInstanceRenderer(),
		lastCursorTab: -1,
	}
	s.rebuildVisibleItems()
	s.seenSig = s.structureSig()
	return s
}

// SetSize sets the display dimensions.
func (s *Sidebar) SetSize(width, height int) {
	s.width = width
	s.height = height
	s.renderer.SetWidth(s.contentWidth())
	// The fitted window assumes the old allocation — a resize can move the
	// bound row across the fold without any rebuild. Mark it stale so the
	// next RowVerbTarget refits before answering (#4755 review).
	s.hasRendered = false
}

// SetNamingPlaceholder threads the autocreate-name shadow text (#2470) from the
// app's naming state down to the row renderer: while inst is being named with an
// empty title, its row shows text as muted placeholder. (nil, "") clears it.
func (s *Sidebar) SetNamingPlaceholder(inst *session.Instance, text string) {
	s.renderer.SetNamePlaceholder(inst, text)
}

// SetNamingTitleRejectedCheck threads the create form's armed predicate
// (#8026) down to the row renderer: each paint asks whether the row is the
// naming row with its refused title still armed for replace-on-type, and
// marks it if so. The predicate reads the app's flag under its own guard, so
// a render off the event loop stays race-free.
func (s *Sidebar) SetNamingTitleRejectedCheck(f func(*session.Instance) bool) {
	s.renderer.SetNamingTitleRejectedCheck(f)
}

// SetNowForTest replaces the session row renderer's wall clock. Production
// leaves the clock installed by NewSidebar intact.
func (s *Sidebar) SetNowForTest(now func() time.Time) {
	s.renderer.SetNowForTest(now)
}

// contentWidth is the effective row width inside the sidebar allocation: the
// full width minus the 2-cell row padding the row styles add. This replaces
// the pre-cutover AdjustPreviewWidth 0.9 buffer (#1024 PR 4) — the tree gets
// its whole rect.
func (s *Sidebar) contentWidth() int {
	w := s.width - 2
	if w < 0 {
		w = 0
	}
	return w
}

// SetRect implements layout.Pane.
func (s *Sidebar) SetRect(r layout.Rect) {
	s.rect = r
	s.SetSize(r.W, r.H)
}

// SetZoneRegistry wires the shared mouse hit-test registry (#1024 R4).
func (s *Sidebar) SetZoneRegistry(reg *zones.Registry) {
	s.zones = reg
}

// Focused implements layout.Pane.
func (s *Sidebar) Focused() bool { return s.focused }

// Focus implements layout.Pane.
func (s *Sidebar) Focus() { s.focused = true }

// Blur implements layout.Pane.
func (s *Sidebar) Blur() { s.focused = false }

// SetProjectName sets the active project's display name shown in the title chip
// (#1461). Empty restores the default "Agent Factory" label.
func (s *Sidebar) SetProjectName(name string) { s.projectName = name }

// SetProjectColor sets the active project's colour, painted as a ■ swatch
// beside the name in the title chip (#8449 TP-11). Empty, an invalid value, or
// a colourless terminal (NO_COLOR) draws no swatch. The swatch only ever rides
// a project name: the "Agent Factory" fallback chip never shows one.
func (s *Sidebar) SetProjectColor(color string) { s.projectColor = color }

// ProjectName returns the active project's display name set by SetProjectName
// (empty in registry mode, where the title chip falls back to "Agent Factory").
// Read-only accessor for tests that assert the sidebar chip follows a project
// switch or, symmetrically, a delete-of-active-project re-scope that clears it.
func (s *Sidebar) ProjectName() string { return s.projectName }

// ProjectColor returns the colour set by SetProjectColor: a read-only accessor
// for tests that assert the title chip's swatch follows the active project.
func (s *Sidebar) ProjectColor() string { return s.projectColor }

// HandleKey implements layout.Pane. Tree navigation stays routed through the
// root model's global bindings in PR 4 (the keys also work when the workspace
// pane has focus); per-pane routing arrives with the split (#1024 PR 5).
func (s *Sidebar) HandleKey(tea.KeyMsg) (tea.Cmd, bool) { return nil, false }

// View implements layout.Pane.
func (s *Sidebar) View() string { return s.String() }

// structureSig fingerprints every input the flattened row list is derived
// from: the store version (instance list, tasks, selection binding) plus the
// tree-structural per-instance state that mutates in place without a version
// bump — the selected instance's identity, tab-slot count, and expandability —
// and the explicit collapse override. See the seenSig field.
func (s *Sidebar) structureSig() string {
	selTitle := ""
	slots := 0
	expandable := false
	if inst := s.proj.GetSelectedInstance(); inst != nil {
		selTitle = inst.Title
		slots = len(tree.TabLabels(inst))
		expandable = tree.Expandable(inst)
	}
	// Fold in the archived partition (#1028): a status flip to/from Archived
	// changes which folder a row belongs to but does NOT bump the projection
	// Version (it mutates an existing instance in place), so without this the
	// sidebar would not re-partition until the next structural change. The
	// archived index set — stable within a projection order — uniquely
	// identifies the partition, so it catches both a single archive/restore and
	// a same-count swap.
	_, archived := partitionByArchived(s.proj.GetInstances())
	return fmt.Sprintf("%d|%s|%d|%t|%s|%v|%s|%s",
		s.proj.Version(), selTitle, slots, expandable, collapsedKey(s.treeCollapsed), archived, s.railFilterSig(), s.treeSig())
}

// instanceExpanded reports whether inst's tab children are currently shown:
// the display-selected instance auto-expands (matched by row identity,
// store.SameRow, so a #765 same-title swap keeps the subtree open while a
// session whose title the naming row merely spells does not, #7060) unless it
// is transient or the user explicitly collapsed it. The collapse override is
// keyed by session identity so a same-title kill+recreate swap (new ID) drops
// it — the old session's fold cannot pass through to the replacement — while a
// pointer swap of the same session keeps it. Everything else is collapsed — the
// keep-row-count-manageable default for non-selected instances.
func (s *Sidebar) instanceExpanded(inst *session.Instance) bool {
	if !s.proj.SameRow(s.proj.GetSelectedInstance(), inst) {
		return false
	}
	return tree.Expandable(inst) && !sameSession(s.treeCollapsed, inst)
}

// sameSession reports whether a and b are the same logical session: the same
// pointer, or the same non-empty stable ID. A legacy pre-#1195 row carries ID ""
// and is only ever its own pointer, so two id-less instances never match.
func sameSession(a, b *session.Instance) bool {
	if a == nil || b == nil {
		return false
	}
	return a == b || (a.ID != "" && a.ID == b.ID)
}

// collapsedKey is the structure-signature form of the collapse override: the
// session identity, so a same-session pointer replacement does not look like a
// structural change.
func collapsedKey(inst *session.Instance) string {
	switch {
	case inst == nil:
		return ""
	case inst.ID != "":
		return "id:" + inst.ID
	default:
		return fmt.Sprintf("%p", inst)
	}
}
