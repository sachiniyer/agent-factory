package config

import (
	"sync"

	"github.com/sachiniyer/agent-factory/log"
)

// network.preview_listen_addr is retired (#8972). It bound a second listener
// that served each VS Code tab on its own *.localhost name; VS Code tabs now use
// a port of network.tab_origin_ports, else the shared address, so the key does
// nothing. For one release it is still accepted, in files and by `af config
// set`/`unset`, with a warning, so a config that sets it keeps loading, also
// with the pool off. The release after, it moves to removedConfigKeys.

// RetiredPreviewListenAddrMessage is the warning for the retired key: on load,
// once per source, and on every `af config set` that leaves it non-empty.
const RetiredPreviewListenAddrMessage = "network.preview_listen_addr no longer does anything: VS Code tabs use a port of " +
	"network.tab_origin_ports (#8972) · remove it with `af config unset network.preview_listen_addr`"

// retiredPreviewListenAddrWarned memoizes the once-per-source load warning.
var retiredPreviewListenAddrWarned sync.Map

// warnRetiredPreviewListenAddr logs the load warning once per source when the
// decoded config still sets the retired key, in either spelling.
func warnRetiredPreviewListenAddr(cfg *Config, source string) {
	if cfg == nil || cfg.PreviewListenAddr == "" {
		return
	}
	if _, seen := retiredPreviewListenAddrWarned.LoadOrStore(source, struct{}{}); seen {
		return
	}
	log.WarningLog.Printf("%s: %s", source, RetiredPreviewListenAddrMessage)
}
