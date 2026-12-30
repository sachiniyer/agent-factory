package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/sachiniyer/agent-factory/config"
	"github.com/sachiniyer/agent-factory/internal/execgroup"
)

// The tab-port row (#8947): when `tailscale serve` forwards af's web UI but not
// every port of network.tab_origin_ports, tabs quietly fall back to the shared
// mirror. Read-only: af never changes the serve config, the row is advisory
// (never a FAIL, never a --fix finding), and it names ports only, never the
// tailnet host. No binary, an error, a timeout or an unknown shape says nothing.

var tailscaleServeTimeout = 3 * time.Second

// suggestedTabPool is the pool offered when none can be used, the same as the
// web UI's SUGGESTED_POOL (web/src/tab_origin.ts).
const suggestedTabPool = "9100-9119"

// serveStatus is the part of `tailscale serve status --json` read here: an
// ipn.ServeConfig (tailscale.com/ipn/serve.go). TCP is keyed by port; Web by
// "host:port", each mount proxying to e.g. "http://127.0.0.1:3000",
// "localhost:3000" or "3000". Foreground holds the configs of foreground
// `tailscale serve` sessions, in the same shape.
type serveStatus struct {
	TCP map[string]struct {
		HTTPS        bool
		TCPForward   string
		TerminateTLS string
	}
	Web map[string]struct {
		Handlers map[string]struct{ Proxy string }
	}
	Foreground map[string]*serveStatus
}

// execTailscaleServeStatus runs `tailscale serve status --json`, bounded.
func execTailscaleServeStatus() ([]byte, error) {
	path, err := exec.LookPath("tailscale")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), tailscaleServeTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "serve", "status", "--json")
	execgroup.Lead(cmd)
	cmd.WaitDelay = time.Second
	return execgroup.Output(cmd)
}

// targetPort is the local port a serve target forwards to, and whether it
// forwards to that port's root path. It is 0 unless the target is on this
// machine: a loopback host, localhost, listenHost (network.listen_addr's), or
// none (a bare port, which tailscale expands to 127.0.0.1).
func targetPort(target, listenHost string) (int, bool) {
	if _, rest, ok := strings.Cut(target, "://"); ok {
		target = rest
	}
	target, path, _ := strings.Cut(target, "/")
	if h, p, err := net.SplitHostPort(target); err == nil {
		if h = strings.ToLower(h); h != "" && h != listenHost && !config.IsLoopbackHostName(h) {
			return 0, false
		}
		target = p
	}
	n, _ := strconv.Atoi(target)
	return n, path == ""
}

// forwards records each {serve port, local port} pair served, true when the
// serve port's root path reaches the local port's root (a pool port's origin
// and bootstrap URL live at the root, daemon/tab_port_origin.go), and the
// serve ports that speak HTTPS (the daemon gives a pool port the web UI's own
// scheme, so a port served the other way cannot be used).
func (s *serveStatus) forwards(pairs map[[2]int]bool, https map[int]bool, listenHost string) {
	for k, h := range s.TCP {
		port, _ := strconv.Atoi(k)
		https[port] = https[port] || h.HTTPS || h.TerminateTLS != ""
		if t, _ := targetPort(h.TCPForward, listenHost); t != 0 {
			pairs[[2]int{port, t}] = true // a raw forward carries every path
		}
	}
	for hp, w := range s.Web {
		_, p, _ := net.SplitHostPort(hp)
		port, _ := strconv.Atoi(p)
		for mount, h := range w.Handlers {
			t, root := targetPort(h.Proxy, listenHost)
			key := [2]int{port, t}
			pairs[key] = pairs[key] || (root && mount == "/")
		}
	}
	for _, f := range s.Foreground {
		if f != nil {
			f.forwards(pairs, https, listenHost)
		}
	}
}

// serveCommandFor is web/src/tab_origin.ts's serveCommand for ascending ports.
func serveCommandFor(ports []int, https bool) string {
	flag, parts := "--http", []string{}
	if https {
		flag = "--https"
	}
	for i, j := 0, 0; i < len(ports); i = j + 1 {
		for j = i; j+1 < len(ports) && ports[j+1] == ports[j]+1; j++ {
		}
		part := strconv.Itoa(ports[i])
		if j > i {
			part = fmt.Sprintf("$(seq %d %d)", ports[i], ports[j])
		}
		parts = append(parts, part)
	}
	return fmt.Sprintf("for p in %s; do tailscale serve --bg %s=$p 127.0.0.1:$p; done", strings.Join(parts, " "), flag)
}

func checkTailscaleServe(report *Report, cfg *config.Config, status func() ([]byte, error)) {
	if cfg == nil || status == nil {
		return
	}
	listenHost, ui, _ := net.SplitHostPort(strings.TrimSpace(cfg.ListenAddr))
	uiPort, _ := strconv.Atoi(ui)
	spec := strings.TrimSpace(cfg.TabOriginPorts)
	pool, err := config.ParseTabOriginPorts(spec)
	if uiPort == 0 || err != nil || (spec != "" && len(pool) == 0) {
		return // no web UI; a bad pool has its own row; "off" has nothing to report
	}
	raw, err := status()
	var st serveStatus
	if err != nil || json.Unmarshal(raw, &st) != nil {
		return
	}
	pairs, https := map[[2]int]bool{}, map[int]bool{}
	st.forwards(pairs, https, strings.ToLower(listenHost))
	uiServed, uiHTTPS := false, false
	for pair := range pairs {
		if pair[1] == uiPort {
			uiServed, uiHTTPS = true, uiHTTPS || https[pair[0]]
		}
	}
	if !uiServed {
		return
	}
	const name = "tab ports"
	if spec == "" {
		suggested, _ := config.ParseTabOriginPorts(suggestedTabPool)
		report.Warn(sectionDaemon, name,
			"tailscale serve forwards the web UI, but the default tab-origin pool is offered only at a loopback address, so tabs there use the shared address",
			fmt.Sprintf("give each tab its own address: af config set network.tab_origin_ports %s, then %s; "+
				"or af config set network.tab_origin_ports off to keep tabs on the shared address",
				suggestedTabPool, serveCommandFor(suggested, uiHTTPS)), false)
		return
	}
	var missing []int
	for _, p := range pool {
		if !pairs[[2]int{p, p}] || https[p] != uiHTTPS {
			missing = append(missing, p)
		}
	}
	if len(missing) == 0 {
		report.Pass(sectionDaemon, name, "tailscale serve forwards the web UI and every port of network.tab_origin_ports")
		return
	}
	report.Warn(sectionDaemon, name,
		fmt.Sprintf("tailscale serve forwards the web UI but not %d of %d ports of network.tab_origin_ports, so those tabs use the shared address",
			len(missing), len(pool)),
		"expose the pool the way you expose af: "+serveCommandFor(missing, uiHTTPS), false)
}
