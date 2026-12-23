package session

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"strings"
	"time"
)

// The docker half of the kept-workspace check (#8737): a container stopped by
// docker stop, a docker daemon restart or an OOM stop keeps /workspace in its
// writable layer, which the replacement's `docker rm -f` deletes.

// dockerKeptCheckLabel marks the throwaway image and container the check of a
// stopped container makes, so the orphan sweep removes any a crash leaves.
const dockerKeptCheckLabel = "af.kept-check"

// dockerKeptCleanupTimeout bounds each removal of the check's throwaways; it
// runs on a fresh context, so it still runs after the check's own ran out.
var dockerKeptCleanupTimeout = 30 * time.Second

// dockerKeptEnvPath is the only environment the check's script runs with: a
// committed image carries the session's environment, which the check must not.
const dockerKeptEnvPath = "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

type dockerKeptState struct {
	Running bool `json:"running"`
	Mounts  []struct {
		Destination string `json:"Destination"`
	} `json:"mounts"`
}

// refuseReplacingUnsavedWork is the container's kept-workspace check: a
// running container is asked with docker exec; a stopped one is committed to
// a throwaway image and the check runs in a container of it with no network,
// no mounts and no session environment. A container that no longer exists, or
// one already reaped, is gone.
func (p *dockerProvisioner) refuseReplacingUnsavedWork(title, force string) error {
	p.reapMu.Lock()
	reaped := p.reaped
	p.reapMu.Unlock()
	if reaped || p.containerID == "" {
		return nil
	}
	out, err := p.docker(dockerShortStepTimeout, "inspect", "--format", `{"running":{{.State.Running}},"mounts":{{json .Mounts}}}`, p.containerID)
	if err != nil {
		if strings.Contains(string(out), "No such container") || strings.Contains(string(out), "No such object") {
			return nil
		}
		return keptWorkVerdict(title, nil, err, force)
	}
	var state dockerKeptState
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(string(out))), &state); jerr != nil {
		return keptWorkVerdict(title, nil, jerr, force)
	}
	script := keptWorkScriptAt(dockerWorkspaceDir)
	if state.Running {
		out, err = p.docker(keptWorkCheckTimeout, "exec", p.containerID, "env", "-i", dockerKeptEnvPath, "sh", "-c", script)
		return keptWorkVerdict(title, out, err, force)
	}
	// A volume or bind mount over the workspace (or the worktree beside it) is
	// not in a commit, so a snapshot cannot tell whether it is clean.
	for _, m := range state.Mounts {
		dst := path.Clean(m.Destination)
		if dst == "/" || dst == dockerWorkspaceDir || strings.HasPrefix(dst, dockerWorkspaceDir+"/") {
			return keptWorkVerdict(title, []byte("UNREADABLE "+dst+" (a mount a snapshot cannot read)\n"+keptWorkMarker+"\n"), nil, force)
		}
	}
	return p.checkStoppedContainer(title, script, force)
}

// checkStoppedContainer runs the check in a throwaway copy of the stopped
// container, and removes the copy and its image whatever happens.
func (p *dockerProvisioner) checkStoppedContainer(title, script, force string) error {
	suffix := make([]byte, 6)
	_, _ = rand.Read(suffix)
	name := "af-kept-check-" + hex.EncodeToString(suffix)
	out, err := p.docker(keptWorkCheckTimeout, "commit", "--change", "LABEL "+dockerKeptCheckLabel+"=1", p.containerID)
	image := strings.TrimSpace(string(out))
	if err != nil || image == "" {
		// An image a timed-out commit still made carries the label, so the
		// orphan sweep removes it.
		return keptWorkVerdict(title, nil, fmt.Errorf("snapshot of the stopped container: %w", err), force)
	}
	defer func() {
		_, _ = p.docker(dockerKeptCleanupTimeout, "rm", "-f", name)
		_, _ = p.docker(dockerKeptCleanupTimeout, "rmi", "-f", image)
	}()
	out, err = p.docker(keptWorkCheckTimeout, "run", "--rm", "--name", name, "--label", dockerKeptCheckLabel+"=1",
		"--network", "none", "--entrypoint", "sh", image, "-c", `exec env -i `+dockerKeptEnvPath+` sh -c "$0"`, script)
	return keptWorkVerdict(title, out, err, force)
}

// sweepKeptCheckLeftovers removes check containers and images a crash left
// behind on this home's engine.
func sweepKeptCheckLeftovers(env []string, homeID string) {
	filter := []string{"--filter", "label=" + dockerKeptCheckLabel, "--filter", "label=" + dockerHomeLabel + "=" + homeID}
	for _, list := range [][]string{
		append([]string{"ps", "-aq"}, filter...),
		append([]string{"images", "-q"}, filter...),
	} {
		ctx, cancel := context.WithTimeout(context.Background(), dockerShortStepTimeout)
		out, err := dockerExec(ctx, env, list...)
		cancel()
		if err != nil {
			continue
		}
		remove := []string{"rm", "-f"}
		if list[0] == "images" {
			remove = []string{"rmi", "-f"}
		}
		for _, id := range strings.Fields(string(out)) {
			ctx, cancel := context.WithTimeout(context.Background(), dockerKeptCleanupTimeout)
			_, _ = dockerExec(ctx, env, append(remove, id)...)
			cancel()
		}
	}
}
