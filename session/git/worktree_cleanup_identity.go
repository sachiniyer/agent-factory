package git

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const cleanupGenerationXattr = "user.agent-factory.cleanup-generation"

var cleanupGenerationInstall = installCleanupGeneration
var cleanupGenerationRead = unix.Fgetxattr

type cleanupPathInspection struct {
	identity   pathIdentity
	generation string
	empty      bool
}

func inspectRelocationCleanupIdentity(path string) (cleanupPathInspection, error) {
	return inspectRelocationCleanupPath(path, false)
}

func inspectFinalizingCleanupIdentity(path string) (cleanupPathInspection, error) {
	return inspectRelocationCleanupPath(path, true)
}

func inspectRelocationCleanupPath(path string, inspectEmpty bool) (cleanupPathInspection, error) {
	base, err := relocationPathIdentity(path)
	if err != nil {
		return cleanupPathInspection{}, err
	}
	parentPath := filepath.Dir(path)
	name := filepath.Base(path)
	parent, _, err := openDirectoryPathFollowingLinks(parentPath, "cleanup identity parent")
	if err != nil {
		return cleanupPathInspection{}, err
	}
	defer parent.Close()
	directory, _, err := openDirectoryAt(parent, name, path, "cleanup identity root")
	if err != nil {
		return cleanupPathInspection{}, err
	}
	defer directory.Close()
	opened, err := identityFromFile(directory)
	if err != nil {
		return cleanupPathInspection{}, err
	}
	named, err := identityAt(parent, name)
	if err != nil || !base.same(opened) || !base.same(named) {
		return cleanupPathInspection{}, unverifiedCleanupError(
			"cleanup path %s changed while its durable generation was inspected", path,
		)
	}
	generation, err := cleanupGenerationFromFile(directory)
	if err != nil {
		return cleanupPathInspection{}, err
	}
	empty := false
	if inspectEmpty {
		names, err := directoryNames(directory, path)
		if err != nil {
			return cleanupPathInspection{}, err
		}
		empty = len(names) == 0
	}
	return cleanupPathInspection{identity: opened, generation: generation, empty: empty}, nil
}

func boundedRelocationCleanupIdentity(path string) (cleanupPathInspection, error) {
	return boundedRelocationCleanupInspection(path, inspectRelocationCleanupIdentity)
}

func boundedFinalizingCleanupIdentity(path string) (cleanupPathInspection, error) {
	return boundedRelocationCleanupInspection(path, inspectFinalizingCleanupIdentity)
}

// cleanupInspectionFlight dedupes concurrent cleanup-identity inspections of
// one path and latches after a deadline so retries cannot accumulate workers
// against a stalled mount — the same per-path fence boundedRepoGoneOriginProbe
// and boundedPointerCheck carry (#6267). The worker's raw syscalls are not
// context-aware, so the latch — refuse new callers until the stuck worker
// finally returns and unpublishes itself — is the containment.
//
// The two inspection kinds share one map keyed by path alone: their results
// differ only in the `empty` field, which a caller joining the other kind's
// healthy flight may read as "not verified empty" — the fail-closed answer
// for a removal check — while every other field names the same path's
// identity.
type cleanupInspectionFlight struct {
	done       chan struct{}
	inspection cleanupPathInspection
	err        error
	// timedOut distinguishes a healthy shared in-flight probe from a worker
	// which already exceeded an outer deadline and remains fenced until exit.
	timedOut bool
}

var cleanupInspectionFlights = struct {
	sync.Mutex
	byPath map[string]*cleanupInspectionFlight
}{byPath: make(map[string]*cleanupInspectionFlight)}

func boundedRelocationCleanupInspection(
	path string,
	inspect func(string) (cleanupPathInspection, error),
) (cleanupPathInspection, error) {
	cleanupInspectionFlights.Lock()
	if active := cleanupInspectionFlights.byPath[path]; active != nil {
		if active.timedOut {
			cleanupInspectionFlights.Unlock()
			return cleanupPathInspection{}, fmt.Errorf(
				"cleanup identity check at %s is still running after an earlier deadline: %w",
				path, context.DeadlineExceeded,
			)
		}
		cleanupInspectionFlights.Unlock()
		return waitForCleanupInspectionFlight(path, active)
	}
	flight := &cleanupInspectionFlight{done: make(chan struct{})}
	cleanupInspectionFlights.byPath[path] = flight
	cleanupInspectionFlights.Unlock()
	go func() {
		flight.inspection, flight.err = inspect(path)
		cleanupInspectionFlights.Lock()
		if cleanupInspectionFlights.byPath[path] == flight {
			delete(cleanupInspectionFlights.byPath, path)
		}
		close(flight.done)
		cleanupInspectionFlights.Unlock()
	}()
	return waitForCleanupInspectionFlight(path, flight)
}

func waitForCleanupInspectionFlight(path string, flight *cleanupInspectionFlight) (cleanupPathInspection, error) {
	timer := time.NewTimer(relocationIdentityTimeout.Load())
	defer timer.Stop()
	select {
	case <-flight.done:
		return flight.inspection, flight.err
	case <-timer.C:
		cleanupInspectionFlights.Lock()
		if cleanupInspectionFlights.byPath[path] == flight {
			flight.timedOut = true
			cleanupInspectionFlights.Unlock()
			return cleanupPathInspection{}, fmt.Errorf(
				"timed out after %s while checking cleanup identity at %s: %w",
				relocationIdentityTimeout.Load(), path, context.DeadlineExceeded,
			)
		}
		cleanupInspectionFlights.Unlock()
		<-flight.done
		return flight.inspection, flight.err
	}
}

type cleanupGenerationInstallFlight struct {
	done           chan struct{}
	generation     string
	err            error
	afterUnpublish func()
}

var cleanupGenerationInstallFlights = struct {
	sync.Mutex
	byPath map[string]*cleanupGenerationInstallFlight
}{byPath: make(map[string]*cleanupGenerationInstallFlight)}

var cleanupGenerationInstallAfterUnpublish = func() {}

func boundedCleanupGenerationInstall(path string, expected pathIdentity) (string, error) {
	cleanupGenerationInstallFlights.Lock()
	if cleanupGenerationInstallFlights.byPath[path] != nil {
		cleanupGenerationInstallFlights.Unlock()
		return "", fmt.Errorf(
			"cleanup generation installation for %s is still running after an earlier deadline: %w",
			path, context.DeadlineExceeded,
		)
	}
	flight := &cleanupGenerationInstallFlight{
		done: make(chan struct{}), afterUnpublish: cleanupGenerationInstallAfterUnpublish,
	}
	cleanupGenerationInstallFlights.byPath[path] = flight
	cleanupGenerationInstallFlights.Unlock()
	install := cleanupGenerationInstall // seam read at spawn: the flight may be abandoned
	go func() {
		flight.generation, flight.err = install(path, expected)
		cleanupGenerationInstallFlights.Lock()
		if cleanupGenerationInstallFlights.byPath[path] == flight {
			delete(cleanupGenerationInstallFlights.byPath, path)
		}
		close(flight.done)
		cleanupGenerationInstallFlights.Unlock()
		flight.afterUnpublish()
	}()
	timer := time.NewTimer(relocationIdentityTimeout.Load())
	defer timer.Stop()
	select {
	case <-flight.done:
		return flight.generation, flight.err
	case <-timer.C:
		cleanupGenerationInstallFlights.Lock()
		if cleanupGenerationInstallFlights.byPath[path] != flight {
			cleanupGenerationInstallFlights.Unlock()
			<-flight.done
			return flight.generation, flight.err
		}
		cleanupGenerationInstallFlights.Unlock()
		return "", fmt.Errorf(
			"timed out after %s while installing cleanup generation at %s: %w",
			relocationIdentityTimeout.Load(), path, context.DeadlineExceeded,
		)
	}
}

func installCleanupGeneration(path string, expected pathIdentity) (string, error) {
	parentPath := filepath.Dir(path)
	name := filepath.Base(path)
	parent, _, err := openDirectoryPathFollowingLinks(parentPath, "cleanup generation parent")
	if err != nil {
		return "", err
	}
	defer parent.Close()
	directory, _, err := openDirectoryAt(parent, name, path, "cleanup generation root")
	if err != nil {
		return "", err
	}
	defer directory.Close()
	opened, err := identityFromFile(directory)
	if err != nil {
		return "", err
	}
	named, err := identityAt(parent, name)
	if err != nil || !expected.same(opened) || !expected.same(named) {
		return "", unverifiedCleanupError("cleanup path %s changed before its generation was installed", path)
	}
	if generation, err := cleanupGenerationFromFile(directory); err == nil {
		if err := directory.Sync(); err != nil {
			return "", fmt.Errorf("make existing cleanup identity durable on %s: %w", path, err)
		}
		return generation, nil
	} else if !isXattrVanished(err) {
		return "", fmt.Errorf("inspect existing cleanup identity on %s: %w", path, err)
	}
	random := make([]byte, 16)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate cleanup identity for %s: %w", path, err)
	}
	generation := hex.EncodeToString(random)
	if err := setCleanupGenerationCreate(int(directory.Fd()), cleanupGenerationXattr, []byte(generation)); err != nil {
		if !errors.Is(err, unix.EEXIST) {
			return "", fmt.Errorf("store cleanup identity on %s: %w", path, err)
		}
	}
	generation, err = cleanupGenerationFromFile(directory)
	if err != nil {
		return "", fmt.Errorf("verify stored cleanup identity on %s: %w", path, err)
	}
	if err := directory.Sync(); err != nil {
		return "", fmt.Errorf("make cleanup identity durable on %s: %w", path, err)
	}
	return generation, nil
}

func cleanupGenerationFromFile(directory *os.File) (string, error) {
	size, err := cleanupGenerationRead(int(directory.Fd()), cleanupGenerationXattr, nil)
	if err != nil {
		return "", fmt.Errorf("read durable cleanup generation: %w", err)
	}
	if size <= 0 || size > 128 {
		return "", fmt.Errorf("durable cleanup generation has invalid size %d", size)
	}
	value := make([]byte, size)
	read, err := cleanupGenerationRead(int(directory.Fd()), cleanupGenerationXattr, value)
	if err != nil {
		return "", fmt.Errorf("read durable cleanup generation: %w", err)
	}
	if read != size || read <= 0 {
		return "", fmt.Errorf(
			"durable cleanup generation changed size while it was read: queried %d bytes, read %d",
			size, read,
		)
	}
	if !validCleanupGeneration(value[:read]) {
		return "", fmt.Errorf("durable cleanup generation is not a 32-character lowercase hexadecimal value")
	}
	return string(value[:read]), nil
}

func validCleanupGeneration(value []byte) bool {
	if len(value) != 32 {
		return false
	}
	for _, digit := range value {
		if (digit < '0' || digit > '9') && (digit < 'a' || digit > 'f') {
			return false
		}
	}
	return true
}

func validatedCleanupPathIdentity(path, expectedGeneration string) (pathIdentity, error) {
	if expectedGeneration == "" {
		return pathIdentity{}, fmt.Errorf("cleanup record has no durable directory generation")
	}
	inspection, err := boundedRelocationCleanupIdentity(path)
	if err != nil {
		return pathIdentity{}, err
	}
	if inspection.generation != expectedGeneration {
		return pathIdentity{}, unverifiedCleanupError(
			"cleanup path %s has a different durable directory generation", path,
		)
	}
	return inspection.identity, nil
}

func requireCleanupPathIdentity(path string, expected pathIdentity, expectedGeneration string) error {
	identity, err := validatedCleanupPathIdentity(path, expectedGeneration)
	if err != nil {
		return err
	}
	if !expected.same(identity) {
		return unverifiedCleanupError("cleanup path %s has a different filesystem identity", path)
	}
	return nil
}
