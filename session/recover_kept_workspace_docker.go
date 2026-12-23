package session

import (
	"context"
	"crypto/sha256"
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
	Running bool              `json:"running"`
	Labels  map[string]string `json:"labels"`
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
	out, err := p.docker(dockerShortStepTimeout, "inspect", "--format",
		`{"running":{{.State.Running}},"labels":{{json .Config.Labels}},"mounts":{{json .Mounts}}}`, p.containerID)
	if err != nil {
		lower := strings.ToLower(string(out)) // podman words it in lower case
		if strings.Contains(lower, "no such container") || strings.Contains(lower, "no such object") {
			return nil
		}
		return keptWorkVerdict(title, nil, err, force)
	}
	// The answer is the last line: a CLI warning before it is not JSON.
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	var state dockerKeptState
	if jerr := json.Unmarshal([]byte(strings.TrimSpace(lines[len(lines)-1])), &state); jerr != nil {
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
	return p.checkStoppedContainer(title, script, force, state.Labels[dockerSessionLabel], state.Labels[dockerHomeLabel])
}

// dockerKeptName is the one image tag and container name a session's check
// uses on its af home, so an attempt replaces the last one's leftovers rather
// than adding to them.
func dockerKeptName(slug, home string) string {
	sum := sha256.Sum256([]byte(home))
	tag := strings.Trim(Slugify(slug), ".-")
	if len(tag) > 100 {
		tag = tag[:100]
	}
	return tag + "-" + hex.EncodeToString(sum[:4])
}

// removeKeptLeftovers removes the session's check container and every image
// labelled as its check, found by label rather than by an ID the CLI may never
// have printed. It reports whether all of them are gone.
func (p *dockerProvisioner) removeKeptLeftovers(name, slug, home string) bool {
	if _, err := p.docker(dockerKeptCleanupTimeout, "rm", "-f", name); err != nil {
		if out, _ := p.docker(dockerShortStepTimeout, "ps", "-aq", "--filter", "name=^"+name+"$"); strings.TrimSpace(string(out)) != "" {
			return false
		}
	}
	out, err := p.docker(dockerShortStepTimeout, "images", "-q", "--filter", "label="+dockerKeptCheckLabel,
		"--filter", "label="+dockerSessionLabel+"="+slug, "--filter", "label="+dockerHomeLabel+"="+home)
	if err != nil {
		return false
	}
	for _, id := range strings.Fields(string(out)) {
		if _, err := p.docker(dockerKeptCleanupTimeout, "rmi", "-f", id); err != nil {
			return false
		}
	}
	return true
}

// checkStoppedContainer runs the check in a throwaway copy of the stopped
// container, under one fixed name per session, and removes the copy and its
// image whatever happens. The copy holds what the container held (its layer
// and its config) until then; nothing of the session is passed in.
func (p *dockerProvisioner) checkStoppedContainer(title, script, force, slug, home string) error {
	name := "af-kept-check-" + dockerKeptName(slug, home)
	image := "af-kept-check:" + dockerKeptName(slug, home)
	if !p.removeKeptLeftovers(name, slug, home) {
		return keptWorkVerdict(title, nil, fmt.Errorf("the last check's copy of the container could not be removed"), force)
	}
	defer p.removeKeptLeftovers(name, slug, home)
	if _, err := p.docker(keptWorkCheckTimeout, "commit", "--change", "LABEL "+dockerKeptCheckLabel+"=1", p.containerID, image); err != nil {
		return keptWorkVerdict(title, nil, fmt.Errorf("snapshot of the stopped container: %w", err), force)
	}
	out, err := p.docker(keptWorkCheckTimeout, "run", "--rm", "--name", name, "--label", dockerSessionLabel+"=",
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
