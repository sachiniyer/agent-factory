package daemon

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/sachiniyer/agent-factory/agentproto"
	"github.com/sachiniyer/agent-factory/session"
)

const (
	testP256dh = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	testAuth   = "BTBZMqHH6r4Tts7J_aSIgg"
)

func notifyServer(t *testing.T) (*controlServer, *notifyHarness) {
	h := newNotifyHarness(t)
	return &controlServer{manager: &Manager{webNotify: h.n}}, h
}

func subscribeBody(endpoint string) string {
	return fmt.Sprintf(`{"endpoint":%q,"keys":{"p256dh":%q,"auth":%q}}`, endpoint, testP256dh, testAuth)
}

func TestNotificationsRoutes_NeverReachableWithASandboxCredential(t *testing.T) {
	for _, p := range []string{"/v1/NotificationsKey", "/v1/NotificationsSubscribe", "/v1/NotificationsUnsubscribe", "/v1/NotificationsTest"} {
		assert.Falsef(t, sandboxAllowedPath(p), "%s must refuse a sandbox's callback credential", p)
	}
}

func TestNotificationsKey_IsStable(t *testing.T) {
	cs, _ := notifyServer(t)
	var first, second NotificationsKeyResponse
	dataInto(t, decodeEnvelope(t, doHTTP(cs, http.MethodPost, "/v1/NotificationsKey", `{}`)), &first)
	dataInto(t, decodeEnvelope(t, doHTTP(cs, http.MethodPost, "/v1/NotificationsKey", `{}`)), &second)
	require.Len(t, first.PublicKey, 87, "65 octets, base64url without padding")
	assert.Equal(t, first.PublicKey, second.PublicKey)
}

func TestNotificationsSubscribe_RefusesUnsafeEndpointsWithoutEchoingThem(t *testing.T) {
	cs, h := notifyServer(t)
	for _, endpoint := range []string{
		"http://push.example.net/secret-token",
		"https://127.0.0.1/secret-token",
		"https://[::ffff:169.254.169.254]/secret-token",
		"https://100.100.100.100/secret-token",
		"https://user:pw@push.example.net/secret-token",
	} {
		env := decodeEnvelope(t, doHTTP(cs, http.MethodPost, "/v1/NotificationsSubscribe", subscribeBody(endpoint)))
		require.NotNilf(t, env.Error, "%s accepted", endpoint)
		assert.NotContains(t, env.Error.Message, "secret-token")
	}
	_, err := h.n.store.filePath()
	require.NoError(t, err)
	h.n.mu.Lock()
	assert.False(t, h.n.active, "a refused subscription turns nothing on")
	h.n.mu.Unlock()
}

func TestNotificationsSubscribe_IsIdempotentAndBounded(t *testing.T) {
	cs, h := notifyServer(t)
	body := subscribeBody("https://push.example.net/a")
	require.Nil(t, decodeEnvelope(t, doHTTP(cs, http.MethodPost, "/v1/NotificationsSubscribe", body)).Error)
	created := h.state().Devices[0].CreatedAt
	h.now = h.now.Add(time.Hour)
	require.Nil(t, decodeEnvelope(t, doHTTP(cs, http.MethodPost, "/v1/NotificationsSubscribe", body)).Error)
	devices := h.state().Devices
	require.Len(t, devices, 1)
	assert.True(t, devices[0].CreatedAt.Equal(created), "re-subscribing on every app open keeps the opt-in time")

	for i := 1; i < maxWebNotifyDevices; i++ {
		require.Nil(t, decodeEnvelope(t, doHTTP(cs, http.MethodPost, "/v1/NotificationsSubscribe",
			subscribeBody(fmt.Sprintf("https://push.example.net/d%d", i)))).Error)
	}
	env := decodeEnvelope(t, doHTTP(cs, http.MethodPost, "/v1/NotificationsSubscribe", subscribeBody("https://push.example.net/one-too-many")))
	require.NotNil(t, env.Error)
	assert.Len(t, h.state().Devices, maxWebNotifyDevices)
}

func TestNotificationsTest_ReachesOnlyTheAskingDevice(t *testing.T) {
	cs, h := notifyServer(t)
	for _, e := range []string{"https://push.example.net/mine", "https://push.example.net/other"} {
		require.Nil(t, decodeEnvelope(t, doHTTP(cs, http.MethodPost, "/v1/NotificationsSubscribe", subscribeBody(e))).Error)
	}
	var resp NotificationsTestResponse
	dataInto(t, decodeEnvelope(t, doHTTP(cs, http.MethodPost, "/v1/NotificationsTest", `{"endpoint":"https://push.example.net/mine"}`)), &resp)
	assert.True(t, resp.Sent)
	sends := h.push.sends()
	require.Len(t, sends, 1)
	assert.Equal(t, "https://push.example.net/mine", sends[0].endpoint)
	assert.True(t, sends[0].payload.Test)

	env := decodeEnvelope(t, doHTTP(cs, http.MethodPost, "/v1/NotificationsTest", `{"endpoint":"https://push.example.net/unknown-secret"}`))
	require.NotNil(t, env.Error)
	assert.NotContains(t, env.Error.Message, "unknown-secret")
	assert.Len(t, h.push.sends(), 1)
}

func TestNotificationsUnsubscribe_TurnsTheDeviceOff(t *testing.T) {
	cs, h := notifyServer(t)
	require.Nil(t, decodeEnvelope(t, doHTTP(cs, http.MethodPost, "/v1/NotificationsSubscribe", subscribeBody("https://push.example.net/a"))).Error)
	require.Nil(t, decodeEnvelope(t, doHTTP(cs, http.MethodPost, "/v1/NotificationsUnsubscribe", `{"endpoint":"https://push.example.net/a"}`)).Error)
	assert.Empty(t, h.state().Devices)
	h.raise("s1", "alpha", "look", "")
	h.flush()
	assert.Empty(t, h.push.sends(), "with no device left, nothing is sent")
}

// TestPublishEvent_FeedsTheNotifier pins the one place a request is seen: the
// row fan-out every attention setter already publishes through.
func TestPublishEvent_FeedsTheNotifier(t *testing.T) {
	h := newNotifyHarness(t)
	h.device("phone")
	m := &Manager{events: newEventsHub(), webNotify: h.n}
	att := &session.Attention{Reason: "look", SetAt: h.now.Add(time.Minute)}
	m.publishEvent(agentproto.EventSessionUpdated, session.InstanceData{ID: "s1", Title: "alpha", Attention: att})
	h.n.mu.Lock()
	_, pending := h.n.pending["s1"]
	h.n.mu.Unlock()
	assert.True(t, pending)

	m.publishEvent(agentproto.EventSessionUpdated, &session.InstanceData{ID: "s1", Title: "alpha"})
	h.n.mu.Lock()
	_, pending = h.n.pending["s1"]
	h.n.mu.Unlock()
	assert.False(t, pending, "a row published without its request withdraws it")
}
