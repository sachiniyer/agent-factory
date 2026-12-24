//go:build linux

package proctree

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// RowMatch is the caller's verdict on one bound filesystem path the kernel's
// unix-socket table spells (#7695): certain — it names the queried socket;
// possible — the comparison cannot decide (a deleted component of either
// spelling may have been an alias, #7562); none — provably a different socket.
// Two further verdicts defer the answer to the row's HOLDER, which the sweep
// names only after attribution: mismatch — the caller's own filesystem view
// proves a different socket, but the holder may have bound it in a different
// mount view, so the holder decides (#7695 R1); relative — the spelling is
// not absolute, so the caller's filesystem cannot place it and the holder's
// working directory may (#7695 R2).
type RowMatch int

const (
	RowMatchNone RowMatch = iota
	RowMatchPossible
	RowMatchCertain
	RowMatchMismatch
	RowMatchRelative
)

// PendingRow is a bound-path table row the match deferred to its holder:
// the holder's filesystem view may place a spelling af's proved elsewhere
// (PendingMismatch), or the holder's working directory may place a relative
// spelling af cannot (PendingRelative). The sweep names its holders the way
// it names any row's — an fd-table scan — and leaves the verdict to the
// caller: a holder af cannot name, or whose view cannot be established, is
// a possible owner, never a rule-out.
type PendingRow struct {
	Inode    string
	Spelling string
	Kind     PendingKind
	Holders  []int // attributed holders; empty = unattributed
}

// PendingKind is what a pending row waits on.
type PendingKind int

const (
	// PendingMismatch: af's filesystem proves the spelling names a different
	// socket; it may be ruled out only when every attributed holder provably
	// shares af's mount namespace and root.
	PendingMismatch PendingKind = iota
	// PendingRelative: the spelling is relative; a holder's working directory
	// may resolve it to the queried path.
	PendingRelative
)

// UnixSocketSweep is what the kernel's own unix-socket tables say about which
// same-uid processes hold a socket bound to a queried path (#7695). It
// answers the socket-absent probe's ownership question without consulting a
// task's title: a socket bound to a filesystem path is a row in the socket
// table of the network namespace it was bound in — with its bound spelling
// and inode, surviving an unlink of the file — so the tables themselves,
// grouped by netns across every live same-uid process, decide who could hold
// it. A process is ruled out by the complete table of its netns: any socket
// it can hold appears there whether or not its fd table is readable —
// measured on Linux 6.17, a non-dumpable same-uid process's
// /proc/<pid>/net/unix reads in full even though /proc/<pid>/fd and
// /proc/<pid>/exe refuse. "Complete" is a proof, not a single read: the
// table is not a snapshot, and a read torn by churn can skip a live row, so
// only a read stableNetUnixTable proved whole may rule anything out. No
// process becomes a possible owner without a positive tie to the path.
type UnixSocketSweep struct {
	// Bound maps a pid to the kernel's own spelling of a socket it holds
	// whose path is certainly the queried one — a positive tie.
	Bound map[int]string
	// Uncertain maps a pid to a bound spelling whose match the caller could
	// neither prove nor disprove — a possible tie, never a certain one.
	Uncertain map[int]string
	// UnattributedBound counts certain-match rows whose holder no same-uid
	// pid could be named for: an other-uid, non-dumpable, out-of-pidns,
	// SCM_RIGHTS-buffered, or raced-away holder. A tie whose holder cannot
	// be named.
	UnattributedBound int
	// UnattributedUncertain is UnattributedBound for possible-match rows.
	UnattributedUncertain int
	// Uncovered lists live same-uid pids whose network namespace could not
	// be determined and whose own socket table could not be read — the
	// processes the negative cannot be proved for. It does not include
	// pids proved to have exited (a zombie holds no sockets: readProc's
	// Z/X answer, or the kernel's ESRCH however the read met it) or kernel
	// threads (no userspace sockets, and same-uid only to an af that runs
	// as root).
	Uncovered []int
	// Unprobed is true when the sweep itself could not run at all.
	Unprobed bool
	// Unsettled counts socket tables that were read but never proved whole:
	// the table changed under every read stableNetUnixTable could spend on
	// it (#8831). Nobody in such a netns is ruled out — a determinate empty
	// needs Unsettled == 0 as much as an empty Uncovered — and it is kept
	// apart from Uncovered so the caller can say the socket is held back by
	// churn, not by a process it could not read.
	Unsettled int
	// UnsettledPending lists, sorted, the listener paths of connections
	// still waiting to be accepted in the last read of an unsettled table.
	// A read holding one is never proved whole, so a listener that never
	// accepts keeps its table unsettled for good; the caller names the path
	// so the user can find that listener, rather than wait for churn to end.
	UnsettledPending []string

	// Pending lists the rows match deferred to holder evidence — a spelling
	// af's own filesystem proved elsewhere, or one it cannot place — each
	// with the holders attribution named. The caller decides each one;
	// nothing here has already counted it.
	Pending []PendingRow
	// ScanComplete is false when the fd-table attribution did not provably
	// walk every same-uid pid's whole table — a spent sweep budget, a
	// refused open or link, a listing that stopped early: the holder lists
	// are then partial, and a pending row may not be ruled out — the
	// binder nobody reached could be the one whose view differs.
	ScanComplete bool

	// SameUID counts the live same-uid pids enumerated; Netns the distinct
	// covered network namespaces; Gone the enumerated pids proved to have
	// exited mid-sweep; Rows the bound-path rows match was asked about.
	SameUID int
	Netns   int
	Gone    int
	Rows    int
}

// socketSweepBudget bounds the whole sweep, so the fd-table attribution walk
// it ends with gets whatever the enumeration and table parses left over. The
// path that pays the fd scan is already the rare one — it runs only when a
// bound row exists — and its answer degrades to unattributed, never to
// unclaimed, when the budget is spent.
const socketSweepBudget = 45 * time.Millisecond

// socketSweepScanWorkers bounds the fd-scan parallelism: the work is pure
// syscall latency, so a small pool covers the 800-pid case a serial walk
// (~85 ms measured at 275 pids, ~29 ms) could not.
const socketSweepScanWorkers = 8

// matchedRow is one bound-path table row the caller's match accepted, keyed
// by socket inode. kind is the match's own verdict: certain and possible
// rows are decided; mismatch and relative rows wait on the holder evidence
// Pending carries.
type matchedRow struct {
	kind     rowKind
	spelling string
}

// rowKind is what a matched row already knows.
type rowKind int

const (
	rowPossible rowKind = iota
	rowCertain
	rowMismatch
	rowRelative
)

// netnsKey is the identity of a process's network namespace: the
// (device, inode) pair of its /proc/<pid>/net/unix file. /proc/<pid>/ns/net
// would name the same namespace but is unreadable where this stat succeeds
// (measured on Linux 6.17 for a non-dumpable same-uid process), so it is not
// the key.
type netnsKey struct{ dev, ino uint64 }

// UnixSocketOwnerSweep censuses which same-uid processes hold a unix socket
// bound to a queried path, from the kernel's socket tables (#7695). match is
// asked once per bound-path table row — every row with a Path column,
// '@'-led ones included, since a verbatim filesystem spelling "@name" is
// indistinguishable from an abstract address and only the match can decide.
//
// The determinate "nobody holds it" — an empty result with no Uncovered, no
// Unsettled and Unprobed false — rests on coverage: every netns a live
// same-uid process can occupy produced a complete parse of a read proved
// whole. A live pid whose netns cannot be named and whose own table cannot
// be read is uncovered, and a table that changed under every read is
// unsettled; one proved gone, or a kernel thread, can hold nothing either
// way.
//
// Attribution scans every live same-uid pid's fd table rather than only the
// pids grouped under a matched row's netns: an SCM_RIGHTS-passed descriptor
// lets a process in one netns hold a socket bound in another, and the scan
// is the only witness to that.
func UnixSocketOwnerSweep(match func(boundPath string) RowMatch) UnixSocketSweep {
	s := UnixSocketSweep{Bound: map[int]string{}, Uncertain: map[int]string{}}
	start := time.Now()
	ents, err := os.ReadDir("/proc")
	if err != nil {
		s.Unprobed = true
		return s
	}
	uid := os.Getuid()
	var settle settleBudget
	groups := map[netnsKey][]int{}
	// loosePids are live same-uid pids with no netns key: ones whose table
	// read directly (covered — each entry in looseTables) and ones it could
	// not (uncovered). Attribution scans them all: each could hold a matched
	// inode in a netns the sweep cannot name for it.
	var loosePids []int
	var looseTables []looseTable
	for _, e := range ents {
		pid, perr := strconv.Atoi(e.Name())
		if perr != nil || pid <= 0 {
			continue
		}
		procDir := "/proc/" + e.Name()
		fi, serr := os.Stat(procDir)
		if serr != nil {
			continue // vanished before its uid could be read: holds nothing now
		}
		st, ok := fi.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != uid {
			continue
		}
		s.SameUID++ // every same-uid entry the census had to classify
		nfi, nerr := os.Stat(procDir + "/net/unix")
		if nerr != nil {
			data, rerr := stableNetUnixTable(procDir+"/net/unix", &settle)
			if rerr == nil {
				// Covered: the table read even though its key could not be
				// statted. The netns cannot be named, so the rows live under
				// a per-pid key and attribution scans every unplaced pid.
				loosePids = append(loosePids, pid)
				looseTables = append(looseTables, looseTable{data: data, pids: []int{pid}})
				continue
			}
			if errors.Is(rerr, errNetUnixUnsettled) {
				s.noteUnsettled(rerr)
				loosePids = append(loosePids, pid)
				continue
			}
			p, lerr := readProc(pid)
			switch {
			case errors.Is(lerr, ErrProcessExited),
				errors.Is(lerr, syscall.ESRCH),
				errors.Is(lerr, os.ErrNotExist) && errors.Is(syscall.Kill(pid, 0), syscall.ESRCH):
				// A zombie's net directory is empty and it holds nothing:
				// proved gone, ruled out like a pid the table read watched
				// exit. The kernel's ESRCH is the same proof however the
				// /proc read met it — ENOENT still wants kill(pid,0) to
				// agree, since hidepid can fake an absent entry (#7695 R3).
				s.Gone++
			case lerr != nil:
				s.Uncovered = append(s.Uncovered, pid)
			case p.KernelThread:
				// Covered by fiat: a kernel thread binds no unix sockets.
			default:
				s.Uncovered = append(s.Uncovered, pid)
				loosePids = append(loosePids, pid)
			}
			continue
		}
		nst, ok := nfi.Sys().(*syscall.Stat_t)
		if !ok {
			s.Uncovered = append(s.Uncovered, pid)
			loosePids = append(loosePids, pid)
			continue
		}
		key := netnsKey{uint64(nst.Dev), nst.Ino}
		groups[key] = append(groups[key], pid)
	}

	// matchedInodes collects every table row match accepted, by socket
	// inode (sockfs inodes are unique system-wide, so two netns spellings
	// for one socket cannot collide). Attribution runs below.
	matchedInodes := map[string]matchedRow{}
	for _, pids := range groups {
		var data []byte
		var rerr error
		for _, pid := range pids {
			data, rerr = stableNetUnixTable(fmt.Sprintf("/proc/%d/net/unix", pid), &settle)
			if rerr == nil {
				break
			}
			if !errors.Is(rerr, os.ErrNotExist) && !errors.Is(rerr, syscall.ESRCH) {
				break // a real failure; ENOENT/ESRCH mean this member died — try the next
			}
		}
		if errors.Is(rerr, errNetUnixUnsettled) {
			// Read, but never provably whole: nobody in this netns is ruled
			// out, and the sweep says why (#8831). Its pids are still scanned.
			s.noteUnsettled(rerr)
			loosePids = append(loosePids, pids...)
			continue
		}
		if rerr != nil {
			s.Uncovered = append(s.Uncovered, pids...)
			loosePids = append(loosePids, pids...)
			continue
		}
		s.Netns++
		s.addRows(data, pids, match, matchedInodes)
	}
	for _, lt := range looseTables {
		s.Netns++
		s.addRows(lt.data, lt.pids, match, matchedInodes)
	}
	if len(matchedInodes) == 0 {
		return s
	}

	// Attribution: scan every live same-uid pid's fd table for
	// socket:[inode] links naming the matched inodes. A pid that holds one
	// is Bound when its row was certain, Uncertain when merely possible —
	// Bound wins when both. A row no fd table names stays unattributed.
	// Mismatch and relative rows are not bucketed here at all: they leave
	// with their holders in Pending, for the caller to decide.
	deadline := start.Add(socketSweepBudget)
	var scanPids []int
	for _, pids := range groups {
		scanPids = append(scanPids, pids...)
	}
	scanPids = append(scanPids, loosePids...)
	certain, possible, holders, complete := socketInodeHolders(scanPids, matchedInodes, deadline)
	s.ScanComplete = complete
	for pid, spelling := range certain {
		s.Bound[pid] = spelling
	}
	for pid, spelling := range possible {
		if _, ok := s.Bound[pid]; !ok {
			s.Uncertain[pid] = spelling
		}
	}
	for ino, row := range matchedInodes {
		if row.kind == rowMismatch {
			s.Pending = append(s.Pending, PendingRow{
				Inode: ino, Spelling: row.spelling, Kind: PendingMismatch, Holders: holders[ino],
			})
			continue
		}
		if row.kind == rowRelative {
			s.Pending = append(s.Pending, PendingRow{
				Inode: ino, Spelling: row.spelling, Kind: PendingRelative, Holders: holders[ino],
			})
			continue
		}
		if len(holders[ino]) > 0 {
			continue
		}
		if row.kind == rowCertain {
			s.UnattributedBound++
		} else {
			s.UnattributedUncertain++
		}
	}
	return s
}

// noteUnsettled counts one table no read could prove whole, and keeps the
// paths of the waiting connections that held its last read back.
func (s *UnixSocketSweep) noteUnsettled(err error) {
	s.Unsettled++
	var ue *netUnixUnsettledError
	if !errors.As(err, &ue) {
		return
	}
	for _, p := range ue.pending {
		if !slices.Contains(s.UnsettledPending, p) {
			s.UnsettledPending = append(s.UnsettledPending, p)
		}
	}
	slices.Sort(s.UnsettledPending)
}

// looseTable is a socket table read for a pid whose netns key could not be
// statted, with the pids the table was read for (and so covers).
type looseTable struct {
	data []byte
	pids []int
}

// addRows parses one socket table and adds each row match accepted to the
// sweep's matched-inode set. A table that fails to parse is "could not
// tell", never "no bound rows": its pids are uncovered.
func (s *UnixSocketSweep) addRows(data []byte, pids []int, match func(string) RowMatch, matched map[string]matchedRow) {
	rows, err := parseNetUnixBoundRows(data)
	if err != nil {
		s.Uncovered = append(s.Uncovered, pids...)
		return
	}
	for _, row := range rows {
		s.Rows++
		switch m := match(row.path); m {
		case RowMatchNone:
		case RowMatchMismatch:
			matched[row.inode] = matchedRow{kind: rowMismatch, spelling: row.path}
		case RowMatchRelative:
			matched[row.inode] = matchedRow{kind: rowRelative, spelling: row.path}
		case RowMatchCertain:
			matched[row.inode] = matchedRow{kind: rowCertain, spelling: row.path}
		default:
			matched[row.inode] = matchedRow{kind: rowPossible, spelling: row.path}
		}
	}
}

// readNetUnix reads one /proc/<pid>/net/unix table: os.ReadFile, as a
// package var so a test can script the torn reads a churning table gives.
var readNetUnix = os.ReadFile

// SetNetUnixReadForTest stands read in for every socket-table read the
// sweep makes, so a caller's verdict test can feed it a torn reading — the
// kernel's churn is not a fixture a test can stage reliably (#8831). restore
// puts the kernel's reads back.
func SetNetUnixReadForTest(read func(path string) ([]byte, error)) (restore func()) {
	prev := readNetUnix
	readNetUnix = read
	return func() { readNetUnix = prev }
}

// netUnixStableReads bounds the reads stableNetUnixTable spends looking for
// a pair that proves the earlier read whole. Measured on a development host
// with ~37 sessions (757 rows, load 14): 779 of 817 trials settled on the
// second read, 34 on the third, 4 on the fourth, none failed (#8831).
const netUnixStableReads = 4

// netUnixSettleBudget is the time one sweep may spend on re-reads, across
// every table it reads; it starts at the sweep's first re-read. The first
// read of each table is the one the sweep always made. A re-read the budget
// no longer allows leaves the table unsettled — claimed, as a sweep out of
// time always is — so the proof adds at most this budget, plus the one read
// already under way when it runs out, to a sweep.
const netUnixSettleBudget = 15 * time.Millisecond

// settleBudget is one sweep's netUnixSettleBudget, started on first use.
// Tables are read one after another, so it needs no lock.
type settleBudget struct{ deadline time.Time }

// allows reports whether one more re-read fits the budget.
func (b *settleBudget) allows() bool {
	if b.deadline.IsZero() {
		b.deadline = time.Now().Add(netUnixSettleBudget)
		return true
	}
	return time.Now().Before(b.deadline)
}

// errNetUnixUnsettled: no read of the table could be proved whole. A
// *netUnixUnsettledError is this error, carrying what held the last read
// back.
var errNetUnixUnsettled = errors.New("/proc/net/unix: the table changed under every read, so no read can be proved whole")

// netUnixUnsettledError is errNetUnixUnsettled with the paths of the
// pending connections the last read held: a read with one can never be the
// proved read, so when they are still there at the end, they — not churn —
// are what kept the table unsettled, and the caller names them.
type netUnixUnsettledError struct{ pending []string }

func (e *netUnixUnsettledError) Error() string {
	if len(e.pending) == 0 {
		return errNetUnixUnsettled.Error()
	}
	return errNetUnixUnsettled.Error() + "; a connection is still waiting to be accepted on " + strings.Join(e.pending, ", ")
}

func (e *netUnixUnsettledError) Is(target error) bool { return target == errNetUnixUnsettled }

// stableNetUnixTable reads a socket table and returns a read that provably
// skipped no row, or an error — never a read that may have (#8831).
//
// /proc/net/unix is not a snapshot. The kernel emits it one seq_file buffer
// (about a page) per read() and, at each read(), resumes by POSITION: a hash
// bucket and a count of rows into it (unix_seq_start and unix_from_bucket in
// net/unix/af_unix.c). A row that leaves a bucket between two read() calls,
// ahead of the resume point, shifts every later row of that bucket back by
// one, and the first of them is never emitted. That row can be a live
// listener: measured on Linux 6.1 with ~4000 sockets churning in the netns,
// one held listener in about 10^4 was missing from a read, and the sweep
// answered "nobody holds it" for a path whose binder was alive.
//
// A skip leaves a witness. The row R whose departure caused it sat ahead of
// the resume point, so the torn read had already emitted it; and R cannot
// read the same afterwards: closed, its inode is gone; rehashed by bind()
// or autobind, its Path column changed from empty (a socket binds once, and
// nothing moves it back). So a read A every one of whose (inode, path) rows
// reappears in a later read B lost nothing to churn — PROVIDED each of A's
// keys names one socket, so that its reappearance is R's own and not a
// twin's. Every row with a nonzero inode does: the inode is the sockfs
// inode, unique among live sockets short of a 2^32 get_next_ino wrap.
//
// A row with inode 0 does not. It is a connection waiting in a listener's
// queue: unix_stream_connect creates the server-side socket with no struct
// socket until accept() grafts one, so sock_i_ino() prints 0, beside the
// listener's own path. Two waiting connections to one listener print the
// same (0, path), and one can leave — accepted, then closed; or released
// with its listener — while the other keeps its key alive in B. That was
// reproduced on Linux 6.1: a torn read missing a live listener whose every
// key reappeared in the next read (#8832 review). So a read holding any
// inode-0 row is never A; the table is read again. Inode-0 rows in B are
// harmless: B only has to show A's keys. The Num column (the socket's
// address) cannot stand in for the inode: the slab reuses a freed address
// at once, and an unprivileged reader sees it zeroed.
//
// Rows added in B do not matter: an insertion lands at a bucket's head and
// repeats a row, it never hides one. A table that never yields such a pair
// within netUnixStableReads, or within the sweep's settle budget, is
// errNetUnixUnsettled — naming the pending connections, if the last read
// still held one — and the sweep counts it Unsettled: a possible owner,
// never a determinate empty. A listener that never accepts leaves its
// waiting connection there for good, and the table with it unsettled:
// the safe side, and the refusal names that listener's path.
func stableNetUnixTable(path string, budget *settleBudget) ([]byte, error) {
	prev, err := readNetUnix(path)
	if err != nil {
		return nil, err
	}
	prevRows, prevPending, err := netUnixRowKeys(prev)
	if err != nil {
		return nil, err
	}
	for range netUnixStableReads - 1 {
		if !budget.allows() {
			return nil, &netUnixUnsettledError{pending: prevPending}
		}
		cur, err := readNetUnix(path)
		if err != nil {
			return nil, err
		}
		curRows, curPending, err := netUnixRowKeys(cur)
		if err != nil {
			return nil, err
		}
		if len(prevPending) == 0 && rowsReappear(prevRows, curRows) {
			return prev, nil
		}
		prev, prevRows, prevPending = cur, curRows, curPending
	}
	return nil, &netUnixUnsettledError{pending: prevPending}
}

// netUnixRowKeys returns every row of a socket table as an (inode, path)
// key — unbound rows included, since an unbound socket shares the buckets a
// skip happens in — and the sorted, distinct paths of its inode-0 rows, the
// connections still waiting to be accepted, which no read may be proved
// whole with. A malformed table is an error, as in parseNetUnixBoundRows.
func netUnixRowKeys(data []byte) (keys map[string]bool, pending []string, err error) {
	lines := strings.Split(string(data), "\n")
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "Num") {
		return nil, nil, errors.New("/proc/net/unix: unexpected header")
	}
	keys = make(map[string]bool, len(lines))
	for _, line := range lines[1:] {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields, rest := leadingFields(line, 7)
		if len(fields) < 7 {
			return nil, nil, fmt.Errorf("/proc/net/unix: short row %q", line)
		}
		if fields[6] == "0" && !slices.Contains(pending, rest) {
			pending = append(pending, rest)
		}
		keys[fields[6]+"\x00"+rest] = true
	}
	slices.Sort(pending)
	return keys, pending, nil
}

// rowsReappear reports whether every key of a is in b.
func rowsReappear(a, b map[string]bool) bool {
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// netUnixBoundRow is one filesystem-bound row of a /proc/<pid>/net/unix
// table: `Num RefCount Protocol Flags Type St Inode [Path]`.
type netUnixBoundRow struct {
	inode     string
	path      string
	listening bool
}

// parseNetUnixBoundRows returns every row whose Path column is non-empty.
// Bound rows of every state count — a bound socket that never listened
// still holds the path — with the __SO_ACCEPTCON flag kept for logging.
// '@'-led rows are kept too: an abstract socket's printed "@name" is
// indistinguishable from a filesystem path spelled "@name" verbatim, and a
// filesystem row that is missed is a bound owner nobody counted — the
// false negative the sweep exists to prevent (#7695). The caller's match
// decides every row; an abstract name passes it only for a path spelled
// the same, which is as possible a tie as it is a certain one. Anything
// not shaped like the table is an error, so a format change reads
// "could not tell".
func parseNetUnixBoundRows(data []byte) ([]netUnixBoundRow, error) {
	lines := strings.Split(string(data), "\n")
	if len(lines) == 0 || !strings.HasPrefix(lines[0], "Num") {
		return nil, errors.New("/proc/net/unix: unexpected header")
	}
	var rows []netUnixBoundRow
	for _, line := range lines[1:] {
		if strings.TrimSpace(line) == "" {
			continue
		}
		fields, rest := leadingFields(line, 7)
		if len(fields) < 7 {
			return nil, fmt.Errorf("/proc/net/unix: short row %q", line)
		}
		if rest == "" {
			continue
		}
		flags, err := strconv.ParseUint(fields[3], 16, 32)
		if err != nil {
			return nil, fmt.Errorf("/proc/net/unix: bad flags in row %q", line)
		}
		rows = append(rows, netUnixBoundRow{
			inode:     fields[6],
			path:      rest,
			listening: flags&soAcceptConnLinux != 0,
		})
	}
	return rows, nil
}

// socketInodeHolders scans /proc/<pid>/fd for socket:[inode] links naming
// rows' inodes, returning the pids holding a certain-match inode, the pids
// holding only a possible-match one, and the holder lists every matched
// inode built — the list is what Pending reports for a row the match
// deferred. complete is true only when every pid's fd table was walked; a
// truncated scan names fewer holders and a pending row is never ruled out
// on it. The walk is chunked and deadline-bound like listenerHolders': an
// fd that raced away is skipped, and an unreadable fd table or a spent
// budget just names fewer holders — never unproves a bound row, which
// stands on the table alone.
func socketInodeHolders(pids []int, rows map[string]matchedRow, deadline time.Time) (certain, possible map[int]string, holders map[string][]int, complete bool) {
	certain, possible, holders = map[int]string{}, map[int]string{}, map[string][]int{}
	complete = true
	var mu sync.Mutex
	var wg sync.WaitGroup
	work := make(chan int, len(pids))
	for _, pid := range pids {
		work <- pid
	}
	close(work)
	worker := func() {
		defer wg.Done()
		for pid := range work {
			if time.Now().After(deadline) {
				mu.Lock()
				complete = false
				mu.Unlock()
				return
			}
			ok := scanPidSocketInodes(pid, rows, deadline, func(inode string, row matchedRow) {
				mu.Lock()
				if !slices.Contains(holders[inode], pid) {
					holders[inode] = append(holders[inode], pid)
				}
				if row.kind == rowCertain {
					certain[pid] = row.spelling
				} else if row.kind == rowPossible {
					if _, ok := certain[pid]; !ok {
						possible[pid] = row.spelling
					}
				}
				mu.Unlock()
			})
			if !ok {
				// A table only partly walked can hide the very holder
				// whose view differs — the holder lists are partial.
				mu.Lock()
				complete = false
				mu.Unlock()
			}
		}
	}
	for range min(socketSweepScanWorkers, len(pids)) {
		wg.Add(1)
		go worker()
	}
	wg.Wait()
	return certain, possible, holders, complete
}

// scanPidSocketInodes readlinks one pid's fd table, chunked, reporting each
// held inode rows names. Every matched inode is reported, never just the
// first: one process holds every socket to the same path — a listener and
// each connection accepted on it share the bound spelling — and an unmarked
// inode counts as an unattributed bound row, a false "holder nobody could
// name" over a socket whose holder was found.
//
// The result is true only when the walk is provably exhaustive — the whole
// table listed and every listed link answered. A vanished table is still
// complete: a pid gone before its directory opened, and an fd gone before
// its link read, hold nothing now. Anything else that hides an answer —
// a refused open, a refused link, a listing that stopped early, a spent
// deadline — is false, and the caller's holder list may be short exactly
// the binder whose view it needed.
func scanPidSocketInodes(pid int, rows map[string]matchedRow, deadline time.Time, found func(inode string, row matchedRow)) (complete bool) {
	fdDir, err := os.Open(fmt.Sprintf("/proc/%d/fd", pid))
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	defer fdDir.Close()
	complete = true
	for {
		if time.Now().After(deadline) {
			return false
		}
		fds, rerr := fdDir.ReadDir(256)
		for _, fd := range fds {
			target, lerr := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", pid, fd.Name()))
			if lerr != nil {
				// A raced-away fd holds nothing; a live fd that refuses
				// its link could be the socket — the walk is partial.
				if !errors.Is(lerr, os.ErrNotExist) {
					complete = false
				}
				continue
			}
			ino, ok := strings.CutPrefix(target, "socket:[")
			if !ok {
				continue
			}
			ino, ok = strings.CutSuffix(ino, "]")
			if !ok {
				continue
			}
			if row, ok := rows[ino]; ok {
				found(ino, row)
			}
		}
		if errors.Is(rerr, io.EOF) {
			return complete
		}
		if rerr != nil {
			return false // the listing stopped early — fds it never named may hold the socket
		}
	}
}
