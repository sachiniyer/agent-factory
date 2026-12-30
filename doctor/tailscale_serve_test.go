package doctor

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/config"
)

// The JSON below is the shape of `tailscale serve status --json`: an
// ipn.ServeConfig (tailscale.com/ipn/serve.go), with TCP keyed by port and Web
// by "host:port". The host is a tailnet name the row must never print.

const tsHost = "box.tail1234.ts.net"

func serveJSON(ports ...string) []byte {
	tcp, web := []string{}, []string{}
	for _, p := range ports {
		tcp = append(tcp, `"`+p+`":{"HTTPS":true}`)
		web = append(web, `"`+tsHost+`:`+p+`":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:`+p+`"}}}`)
	}
	return []byte(`{"TCP":{` + strings.Join(tcp, ",") + `},"Web":{` + strings.Join(web, ",") + `}}`)
}

func tabPortRow(t *testing.T, pool string, out []byte, err error) *CheckResult {
	t.Helper()
	report := &Report{}
	cfg := &config.Config{ListenAddr: "127.0.0.1:8443", TabOriginPorts: pool}
	checkTailscaleServe(report, cfg, func() ([]byte, error) { return out, err })
	var row *CheckResult
	for i := range report.Checks {
		c := report.Checks[i]
		require.Equal(t, "tab ports", c.Name)
		require.Nil(t, row, "one row at most")
		require.NotEqual(t, StatusFail, c.Status, "never a FAIL")
		require.False(t, c.Problem, "advisory: it never drives the exit code")
		require.NotContains(t, c.Detail+c.Remediation, "tail1234", "never the tailnet host")
		row = &c
	}
	return row
}

func TestTabPortsAllServed(t *testing.T) {
	row := tabPortRow(t, "9100-9102", serveJSON("8443", "9100", "9101", "9102"), nil)
	require.NotNil(t, row)
	require.Equal(t, StatusPass, row.Status)
}

func TestTabPortsSomeMissing(t *testing.T) {
	row := tabPortRow(t, "9100-9104,9110", serveJSON("8443", "9101"), nil)
	require.Equal(t, StatusWarn, row.Status)
	require.Contains(t, row.Detail, "not 5 of 6 ports")
	require.Contains(t, row.Remediation,
		"for p in 9100 $(seq 9102 9104) 9110; do tailscale serve --bg --https=$p 127.0.0.1:$p; done")
}

func TestTabPortsUIServedOverTCPForwardAndHTTP(t *testing.T) {
	out := []byte(`{"TCP":{"80":{"HTTP":true}},"Foreground":{"x":{"Web":{"` + tsHost +
		`:80":{"Handlers":{"/":{"Proxy":"8443"}}}}}}}`)
	row := tabPortRow(t, "9100", out, nil)
	require.Contains(t, row.Remediation, "for p in 9100; do tailscale serve --bg --http=$p 127.0.0.1:$p; done")
}

func TestTabPortsDefaultPoolNeedsAnExplicitOne(t *testing.T) {
	row := tabPortRow(t, "", serveJSON("8443"), nil)
	require.Equal(t, StatusWarn, row.Status)
	require.Contains(t, row.Detail, "default tab-origin pool")
	require.Contains(t, row.Remediation, "af config set network.tab_origin_ports 9100-9119")
	require.Contains(t, row.Remediation, "$(seq 9100 9119)")
}

func TestTabPortsSilent(t *testing.T) {
	for name, tc := range map[string]struct {
		pool string
		out  []byte
		err  error
	}{
		"UI not served":   {"9100", serveJSON("9100"), nil},
		"pool off":        {"off", serveJSON("8443"), nil},
		"bad pool":        {"80", serveJSON("8443"), nil},
		"no binary":       {"9100", nil, exec.ErrNotFound},
		"timeout":         {"9100", nil, context.DeadlineExceeded},
		"malformed JSON":  {"9100", []byte(`{"TCP":`), nil},
		"unknown shape":   {"9100", []byte(`[1,2]`), nil},
		"no serve config": {"9100", []byte(`{}`), nil},
	} {
		t.Run(name, func(t *testing.T) {
			require.Nil(t, tabPortRow(t, tc.pool, tc.out, tc.err))
		})
	}
}

// The default probe is bounded: a wedged tailscale is killed on the deadline.
func TestExecTailscaleServeStatusBounded(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	_, err := execTailscaleServeStatus()
	require.True(t, errors.Is(err, exec.ErrNotFound), "no binary: %v", err)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "tailscale"), []byte("#!/bin/sh\nexec sleep 30\n"), 0o755))
	t.Setenv("PATH", dir+":/bin:/usr/bin")
	old := tailscaleServeTimeout
	tailscaleServeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { tailscaleServeTimeout = old })
	start := time.Now()
	_, err = execTailscaleServeStatus()
	require.Error(t, err)
	require.Less(t, time.Since(start), 10*time.Second)
}

// The advice is the web UI's own line (web/src/tab_origin.ts serveCommand and
// SUGGESTED_POOL); this keeps the two from drifting apart.
func TestTabPortsAdviceMatchesWebUI(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "web", "src", "tab_origin.ts"))
	require.NoError(t, err)
	require.Contains(t, string(src), "`for p in ${parts.join(\" \")}; do tailscale serve --bg ${flag}=$p 127.0.0.1:$p; done`")
	require.Contains(t, string(src), "`$(seq ${lo} ${hi})`")
	require.Contains(t, string(src), `const SUGGESTED_POOL = "`+suggestedTabPool+`"`)
}

// A pool port counts only on the web UI's scheme (Codex P2 on #8949): the
// daemon gives a pool port the scheme the web UI was opened with.
func TestTabPortsSchemeMustMatchTheWebUI(t *testing.T) {
	out := []byte(`{"TCP":{"8443":{"HTTPS":true},"9100":{"HTTP":true},"9101":{"HTTPS":true}},"Web":{` +
		`"` + tsHost + `:8443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8443"}}},` +
		`"` + tsHost + `:9100":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:9100"}}},` +
		`"` + tsHost + `:9101":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:9101"}}}}}`)
	row := tabPortRow(t, "9100-9101", out, nil)
	require.Equal(t, StatusWarn, row.Status)
	require.Contains(t, row.Remediation, "for p in 9100; do tailscale serve --bg --https=$p")
}

// A pool port counts only when its root path reaches the local port's root
// (Codex P2 on #8949): the tab's origin and bootstrap URL live at the root.
func TestTabPortsRequireARootProxy(t *testing.T) {
	out := []byte(`{"TCP":{"8443":{"HTTPS":true},"9100":{"HTTPS":true},"9101":{"HTTPS":true},"9102":{"TCPForward":"127.0.0.1:9102","TerminateTLS":"x"}},"Web":{` +
		`"` + tsHost + `:8443":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:8443"}}},` +
		`"` + tsHost + `:9100":{"Handlers":{"/preview/":{"Proxy":"http://127.0.0.1:9100"}}},` +
		`"` + tsHost + `:9101":{"Handlers":{"/":{"Proxy":"http://127.0.0.1:9101/sub"}}}}}`)
	row := tabPortRow(t, "9100-9102", out, nil)
	require.Equal(t, StatusWarn, row.Status)
	require.Contains(t, row.Detail, "not 2 of 3 ports")
	require.Contains(t, row.Remediation, "for p in $(seq 9100 9101); do")
}

// Only a target on this machine is af (reviewer P3 on #8949): a serve that
// proxies to another box on the web UI's port is not af's web UI.
func TestTabPortsOnlyALocalTargetIsAF(t *testing.T) {
	for _, target := range []string{"http://192.168.1.5:8443", "box.lan:8443", "https://[2001:db8::1]:8443"} {
		out := []byte(`{"Web":{"` + tsHost + `:443":{"Handlers":{"/":{"Proxy":"` + target + `"}}}}}`)
		require.Nil(t, tabPortRow(t, "9100", out, nil), target)
		require.Nil(t, tabPortRow(t, "", out, nil), target)
	}
	for _, target := range []string{"http://127.0.0.1:8443", "http://LOCALHOST:8443", "[::1]:8443", "8443", "https+insecure://127.0.0.2:8443"} {
		out := []byte(`{"Web":{"` + tsHost + `:443":{"Handlers":{"/":{"Proxy":"` + target + `"}}}}}`)
		require.NotNil(t, tabPortRow(t, "9100", out, nil), target)
	}
	// listen_addr's own host counts as af too.
	report := &Report{}
	cfg := &config.Config{ListenAddr: "100.64.0.7:8443", TabOriginPorts: "9100"}
	out := []byte(`{"Web":{"` + tsHost + `:443":{"Handlers":{"/":{"Proxy":"http://100.64.0.7:8443"}}}}}`)
	checkTailscaleServe(report, cfg, func() ([]byte, error) { return out, nil })
	require.Len(t, report.Checks, 1)
}

// The default-pool row offers the quiet way out (reviewer P3 on #8949), and
// that command does silence it.
func TestTabPortsDefaultPoolOffersOff(t *testing.T) {
	row := tabPortRow(t, "", serveJSON("8443"), nil)
	require.Contains(t, row.Remediation, "af config set network.tab_origin_ports off to keep tabs on the shared address")
	require.Nil(t, tabPortRow(t, config.TabOriginPortsOff, serveJSON("8443"), nil))
}
