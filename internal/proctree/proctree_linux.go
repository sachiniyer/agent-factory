//go:build linux

package proctree

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The Linux backend reads /proc. See proctree.go for the contract every
// backend owes its callers; the short version is that "cannot read" must never
// be reported as "nothing there".

// clkTck is the kernel clock-tick rate (_SC_CLK_TCK) used to convert /proc
// stat fields to seconds. It is 100 on every mainstream Linux configuration;
// Go's runtime makes the same assumption. Only used for approximate CPU/age
// reporting, never for identity checks.
const clkTck = 100

// snapshot reads every /proc/<pid>/stat once, then stamps each entry with a
// wall-clock start time derived from the single /proc/uptime read below.
//
// Boot time is resolved ONCE per snapshot rather than per process: it is the
// same instant for all of them, and re-reading it per entry would let a
// snapshot's processes disagree about when the machine booted.
//
// AN UNREADABLE /proc/uptime IS NOT FATAL, and that is deliberate. A procfs
// mounted `subset=pid` still serves /proc/<pid>/stat, so bootTime falls back to
// the kernel's CLOCK_BOOTTIME. Only if both sources fail does StartedAt remain
// zero; the process table and identity data still come back, while consumers
// report that age-dependent checks are UNKNOWN.
func snapshot() (map[int]Process, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, fmt.Errorf("reading /proc: %w", err)
	}
	booted, bootErr := bootTime()
	procs := make(map[int]Process, len(entries))
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		p, err := readProc(pid)
		if err != nil {
			// Exited between ReadDir and the stat read, or exited already and
			// is waiting to be collected (ErrProcessExited). A zombie has no
			// children of its own — the kernel reparents them when a process
			// exits, not when it is collected — so dropping it here loses no
			// descendant, and keeping it would only hand the reapers a corpse
			// to kill and then wait for. Skip.
			continue
		}
		if bootErr == nil {
			p.StartedAt = booted.Add(time.Duration(float64(p.StartID) / clkTck * float64(time.Second)))
		}
		procs[pid] = p
	}
	return procs, nil
}

// uptimePath is /proc/uptime, indirected so tests can reproduce a procfs that
// does not serve it (subset=pid) without mounting one.
var uptimePath = "/proc/uptime"

var bootIDPath = "/proc/sys/kernel/random/boot_id"
var pidNamespacePath = "/proc/self/ns/pid"

func pidNamespaceID() (string, error) {
	info, err := os.Stat(pidNamespacePath)
	if err != nil {
		return "", fmt.Errorf("reading PID namespace %s: %w", pidNamespacePath, err)
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Ino == 0 {
		return "", fmt.Errorf("reading PID namespace %s: missing inode identity", pidNamespacePath)
	}
	return fmt.Sprintf("pidns:%x:%x", uint64(stat.Dev), stat.Ino), nil
}

func bootID() (string, error) {
	data, err := os.ReadFile(bootIDPath)
	if err == nil {
		id := strings.TrimSpace(string(data))
		if id == "" {
			return "", fmt.Errorf("reading %s: empty boot id", bootIDPath)
		}
		return id, nil
	}

	// A procfs mounted with subset=pid deliberately hides /proc/sys while
	// keeping /proc/<pid>, including namespace handles, available. The PID
	// namespace inode is stable across daemon restarts in that environment and
	// prevents records from a different container namespace from authorizing a
	// signal. It is not globally unique across host reboots, so destructive
	// users must pair this fallback with identity read from the live process.
	namespaceID, namespaceErr := pidNamespaceID()
	if namespaceErr != nil {
		return "", errors.Join(
			fmt.Errorf("reading %s: %w", bootIDPath, err),
			namespaceErr,
		)
	}
	return namespaceID, nil
}

// bootTime returns the wall-clock instant the machine booted. /proc/uptime is
// the ordinary source; CLOCK_BOOTTIME is the equivalent kernel clock available
// when procfs is mounted subset=pid and hides the global uptime file.
func bootTime() (time.Time, error) {
	uptime, procErr := procUptime()
	if procErr == nil {
		return time.Now().Add(-uptime), nil
	}

	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return time.Time{}, errors.Join(procErr, fmt.Errorf("reading CLOCK_BOOTTIME: %w", err))
	}
	uptime = time.Duration(ts.Sec)*time.Second + time.Duration(ts.Nsec)
	return time.Now().Add(-uptime), nil
}

func procUptime() (time.Duration, error) {
	data, err := os.ReadFile(uptimePath)
	if err != nil {
		return 0, fmt.Errorf("reading %s: %w", uptimePath, err)
	}
	fields := strings.Fields(string(data))
	if len(fields) == 0 {
		return 0, errors.New("malformed /proc/uptime")
	}
	uptime, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, fmt.Errorf("malformed /proc/uptime: %w", err)
	}
	return time.Duration(uptime * float64(time.Second)), nil
}

// readProc parses /proc/<pid>/stat. Format: `pid (comm) state ppid ...`.
// Comm may itself contain spaces and ')' — the parse anchors on the LAST ')'.
//
// A zombie is reported as ErrProcessExited rather than returned as a Process
// (#2103). The state field is the ONLY thing that distinguishes a corpse here:
// a zombie keeps its stat entry, its ppid, its session id and — the part that
// defeated the identity check — its unchanging start time, so PID+StartID match
// perfectly for a process that has already exited.
//
// StartedAt is deliberately left zero here: it needs boot time, which is a
// per-snapshot fact rather than a per-process one. snapshot() fills it in.
func readProc(pid int) (Process, error) {
	p, _, err := readProcStat(pid)
	return p, err
}

// readProcStat is readProc plus the process group id, stat field 5, taken
// from the same read so the two describe one instance. groupMembers uses it.
func readProcStat(pid int) (Process, int, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return Process{}, 0, err
	}
	return parseStat(pid, data)
}

// pfKthread is PF_KTHREAD from include/linux/sched.h, the task flag the kernel
// sets on every kernel thread. Its value has not changed since it was added.
const pfKthread = 0x00200000

// parseStat is readProcStat's parse of one /proc/<pid>/stat line, separate so
// a test can pin it on lines no live process on the runner would produce.
func parseStat(pid int, data []byte) (Process, int, error) {
	open := bytes.IndexByte(data, '(')
	close_ := bytes.LastIndexByte(data, ')')
	if open < 0 || close_ < open || close_+2 > len(data) {
		return Process{}, 0, fmt.Errorf("malformed stat for pid %d", pid)
	}
	comm := string(data[open+1 : close_])
	fields := strings.Fields(string(data[close_+2:]))
	// fields[0] is stat field 3 (state); stat field N lives at fields[N-3].
	const (
		idxPPID  = 4 - 3
		idxPGRP  = 5 - 3
		idxSID   = 6 - 3
		idxFlags = 9 - 3
		idxStart = 22 - 3
	)
	if len(fields) <= idxStart {
		return Process{}, 0, fmt.Errorf("truncated stat for pid %d", pid)
	}
	// Z is the zombie state; X/x is EXIT_DEAD, the sliver between the two halves
	// of teardown. Neither will ever run again or answer a signal.
	switch fields[0] {
	case "Z", "X", "x":
		return Process{}, 0, ErrProcessExited
	}
	ppid, err := strconv.Atoi(fields[idxPPID])
	if err != nil {
		return Process{}, 0, fmt.Errorf("bad ppid for pid %d: %w", pid, err)
	}
	pgrp, err := strconv.Atoi(fields[idxPGRP])
	if err != nil {
		return Process{}, 0, fmt.Errorf("bad pgrp for pid %d: %w", pid, err)
	}
	sid, err := strconv.Atoi(fields[idxSID])
	if err != nil {
		return Process{}, 0, fmt.Errorf("bad sid for pid %d: %w", pid, err)
	}
	flags, err := strconv.ParseUint(fields[idxFlags], 10, 64)
	if err != nil {
		return Process{}, 0, fmt.Errorf("bad flags for pid %d: %w", pid, err)
	}
	start, err := strconv.ParseUint(fields[idxStart], 10, 64)
	if err != nil {
		return Process{}, 0, fmt.Errorf("bad starttime for pid %d: %w", pid, err)
	}
	return Process{
		PID:          pid,
		PPID:         ppid,
		SID:          sid,
		StartID:      start,
		Comm:         comm,
		KernelThread: flags&pfKthread != 0,
	}, pgrp, nil
}

// readCPUTime returns pid's cumulative user+system CPU from /proc/<pid>/stat
// fields 14 and 15.
func readCPUTime(pid int) (time.Duration, error) {
	u, s, _, _, err := readCPUTimes(pid)
	if err != nil {
		return 0, err
	}
	return ticksToDuration(u + s), nil
}

// readCPUTimeWithChildren adds pid's cutime and cstime (fields 16 and 17): the
// CPU the kernel folded into this process at wait() for children it already
// reaped — immune to a worker exiting between samples, which is the caller
// CPUTimeIncludingChildren serves.
func readCPUTimeWithChildren(pid int) (time.Duration, error) {
	u, s, cu, cs, err := readCPUTimes(pid)
	if err != nil {
		return 0, err
	}
	return ticksToDuration(u + s + cu + cs), nil
}

// readCPUClock is readCPUTimeWithChildren plus the starttime in the same
// /proc/<pid>/stat parse — and unlike parseStat it does NOT filter zombies:
// a zombie's stat still answers and its clock is final, which is exactly
// the "exited but unreaped" evidence the idle-pause probe needs.
func readCPUClock(pid int) (ProcClock, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ProcClock{}, err
	}
	close_ := bytes.LastIndexByte(data, ')')
	if close_ < 0 || close_+2 > len(data) {
		return ProcClock{}, fmt.Errorf("malformed stat for pid %d", pid)
	}
	fields := strings.Fields(string(data[close_+2:]))
	// stat field N lives at fields[N-3]: 14 utime, 15 stime, 16 cutime,
	// 17 cstime, 22 starttime.
	const (
		idxUtime  = 14 - 3
		idxStime  = 15 - 3
		idxCutime = 16 - 3
		idxCstime = 17 - 3
		idxStart  = 22 - 3
	)
	if len(fields) <= idxStart {
		return ProcClock{}, fmt.Errorf("truncated stat for pid %d", pid)
	}
	var u, s, cu, cs, start uint64
	for idx, dst := range map[int]*uint64{
		idxUtime: &u, idxStime: &s, idxCutime: &cu, idxCstime: &cs, idxStart: &start,
	} {
		if *dst, err = strconv.ParseUint(fields[idx], 10, 64); err != nil {
			return ProcClock{}, fmt.Errorf("bad stat field %d for pid %d: %w", idx+3, pid, err)
		}
	}
	return ProcClock{StartID: start, CPU: ticksToDuration(u + s + cu + cs), Kids: ticksToDuration(cu + cs)}, nil
}

func readCPUTimes(pid int) (utime, stime, cutime, cstime uint64, err error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, 0, 0, 0, err
	}
	close_ := bytes.LastIndexByte(data, ')')
	if close_ < 0 || close_+2 > len(data) {
		return 0, 0, 0, 0, fmt.Errorf("malformed stat for pid %d", pid)
	}
	fields := strings.Fields(string(data[close_+2:]))
	// stat field N lives at fields[N-3]; 14 is utime, 15 stime, 16 cutime,
	// 17 cstime.
	const (
		idxUtime  = 14 - 3
		idxStime  = 15 - 3
		idxCutime = 16 - 3
		idxCstime = 17 - 3
	)
	if len(fields) <= idxCstime {
		return 0, 0, 0, 0, fmt.Errorf("truncated stat for pid %d", pid)
	}
	if utime, err = strconv.ParseUint(fields[idxUtime], 10, 64); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("bad utime for pid %d: %w", pid, err)
	}
	if stime, err = strconv.ParseUint(fields[idxStime], 10, 64); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("bad stime for pid %d: %w", pid, err)
	}
	if cutime, err = strconv.ParseUint(fields[idxCutime], 10, 64); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("bad cutime for pid %d: %w", pid, err)
	}
	if cstime, err = strconv.ParseUint(fields[idxCstime], 10, 64); err != nil {
		return 0, 0, 0, 0, fmt.Errorf("bad cstime for pid %d: %w", pid, err)
	}
	return utime, stime, cutime, cstime, nil
}

func ticksToDuration(ticks uint64) time.Duration {
	return time.Duration(float64(ticks) / clkTck * float64(time.Second))
}

// readUID returns the uid owning pid, from the ownership of its /proc
// directory. That directory is owned by the process's effective uid, which for
// every process af inspects (nothing here is setuid) is also its real uid.
func readUID(pid int) (int, bool) {
	fi, err := os.Stat(fmt.Sprintf("/proc/%d", pid))
	if err != nil {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return int(st.Uid), true
}

// readEnviron reads /proc/<pid>/environ and splits it on its NUL separators.
//
// Linux needs no permission gate of its own (compare the darwin backend, which
// does): /proc/<pid>/environ is mode 0400 owned by the process, so a refusal
// arrives honestly as EACCES rather than as a silently empty result. The error
// is wrapped in ErrEnvUnreadable so callers classify it as "could not read"
// rather than "not set" — the distinction the reaping paths turn on.
func readEnviron(pid int) ([]string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", pid))
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrEnvUnreadable, err)
	}
	return splitNUL(data), nil
}

// readArgv reads /proc/<pid>/cmdline, whose NUL separators preserve the argv
// boundaries a spaced binary path depends on (#1214).
func readArgv(pid int) ([]string, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
	if err != nil {
		return nil, err
	}
	argv := splitNUL(data)
	if len(argv) == 0 {
		// Kernel threads, zombies, and live processes mid-execve or mid-exit
		// have an empty cmdline (see ErrNoArgv for each, and for how long).
		// Nothing to classify yet; say so rather than returning a zero-length
		// argv that reads as a successful parse. ErrNoArgv is never a
		// classification. ErrNoArgv's doc says what each caller does with it.
		return nil, fmt.Errorf("%w: pid %d", ErrNoArgv, pid)
	}
	return argv, nil
}

// splitNUL splits a NUL-separated /proc blob, dropping the trailing empty
// element left by the final NUL terminator.
func splitNUL(data []byte) []string {
	parts := strings.Split(string(data), "\x00")
	for len(parts) > 0 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	if len(parts) == 0 {
		return nil
	}
	return parts
}

// readWorkingDir reads pid's cwd from /proc/<pid>/cwd. The symlink is readable
// only by the process owner (or root), so a foreign process reports false —
// the honest unknown, which WorkingDir's caller handles as "cannot resolve".
func readWorkingDir(pid int) (string, bool) {
	procPath := fmt.Sprintf("/proc/%d/cwd", pid)
	dir, err := os.Readlink(procPath)
	if err != nil {
		return "", false
	}
	if !strings.HasSuffix(dir, procDeletedSuffix) {
		return dir, true
	}
	sameNamespace, known := sameMountNamespace(pid)
	if !known || !sameNamespace {
		// Readlink describes the cwd in the target's mount namespace, while
		// os.Stat(dir) would resolve it in ours. If those namespaces differ (or
		// cannot be compared), preserve the literal spelling: a missed match is
		// safer than rewriting a genuine suffix-named directory.
		return linuxWorkingDirPath(dir, nil, false), true
	}
	cwdInfo, err := os.Stat(procPath)
	if err != nil {
		return "", false
	}
	return linuxWorkingDirPath(dir, cwdInfo, true), true
}

const procDeletedSuffix = " (deleted)"

func sameMountNamespace(pid int) (same, known bool) {
	target, err := os.Stat(fmt.Sprintf("/proc/%d/ns/mnt", pid))
	if err != nil {
		return false, false
	}
	self, err := os.Stat("/proc/self/ns/mnt")
	if err != nil {
		return false, false
	}
	return os.SameFile(target, self), true
}

// SameFileView reports whether pid provably sees the same filesystem af
// does: the same mount namespace (/proc/<pid>/ns/mnt's identity against
// ours) and the same root (/proc/<pid>/root's dentry against ours) — a
// mount namespace can hold a chroot, so both proofs are required (#7695).
// Only on both is a socket path spelling the kernel recorded in that
// process's view guaranteed to name the same file af's own filesystem walk
// would reach. Any failed read is false, never same: a holder whose view
// cannot be established is an unknown, and the row it holds stays a
// possible owner. Identity is per dentry and namespace inode, both
// view-independent kernel facts — procfs answers them for the target's
// view without interpreting it.
func SameFileView(pid int) bool {
	if same, known := sameMountNamespace(pid); !known || !same {
		return false
	}
	target, err := os.Stat(fmt.Sprintf("/proc/%d/root", pid))
	if err != nil {
		return false
	}
	self, err := os.Stat("/proc/self/root")
	if err != nil {
		return false
	}
	return os.SameFile(target, self)
}

// linuxWorkingDirPath removes procfs's annotation from an unlinked cwd. The
// suffix is ambiguous because it is also legal in a real filename, so an
// existing path is preserved only when it has the cwd's device/inode identity.
// It strips only when the target demonstrably shares our mount namespace,
// because otherwise this process cannot interpret an absolute path from there.
// This matters when an unlinked "worktree" coexists with an unrelated real
// "worktree (deleted)" sibling: existence alone would misidentify the latter as
// the cwd. When a literal suffix-named directory is itself unlinked, procfs
// appends a second suffix and this removes only the kernel-owned one.
func linuxWorkingDirPath(path string, cwdInfo os.FileInfo, sameMountNamespace bool) string {
	if !strings.HasSuffix(path, procDeletedSuffix) || !sameMountNamespace {
		return path
	}
	pathInfo, err := os.Stat(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return path
	}
	if err == nil && os.SameFile(pathInfo, cwdInfo) {
		return path
	}
	return strings.TrimSuffix(path, procDeletedSuffix)
}

func openWorkingDir(pid int) (*os.File, string, bool) {
	directory, err := os.Open(fmt.Sprintf("/proc/%d/cwd", pid))
	if err != nil {
		return nil, "", false
	}
	path, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", directory.Fd()))
	if err != nil {
		_ = directory.Close()
		return nil, "", false
	}
	return directory, path, true
}
