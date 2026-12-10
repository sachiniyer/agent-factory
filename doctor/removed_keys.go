package doctor

import (
	"fmt"

	"github.com/sachiniyer/agent-factory/config"
)

// checkRemovedRootAgentKeys surfaces the #8247 removal where a user who never
// edits config actually looks. The [root_agent]/root_agents keys a file may
// still hold are inert — the loader ignores them and warns once into the
// agent-factory log — so without a row here the only way to learn about the
// migration is to have read the release notes. One WARN per file, each naming
// the remedy that makes the warning stop: af config migrate. Advisory only —
// inert keys are not an unhealthy state, so the row must not drive exit 1.
func checkRemovedRootAgentKeys(ctx *scanContext, report *Report) {
	resolve := ctx.opts.removedRootAgentKeyFiles
	if resolve == nil {
		resolve = config.RemovedRootAgentKeyFiles
	}
	files, err := resolve()
	if err != nil {
		report.Warn(sectionConfig, "removed root-agent keys", err.Error(),
			"check the project registry under the af home, then run af config migrate", false)
		return
	}
	for _, path := range files {
		report.Warn(sectionConfig, "removed root-agent keys",
			fmt.Sprintf("%s still holds removed root-agent keys; they are ignored on load", path),
			"run af config migrate", false)
	}
}
