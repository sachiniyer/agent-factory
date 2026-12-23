package daemon

import (
	"context"
	"errors"

	"github.com/sachiniyer/agent-factory/internal/webpush"
)

// The web-notification routes (#8796). Same authentication as every other
// mutation; none is sandboxAllowed, so a sandbox's callback credential is
// refused before any of them runs. A request or error never echoes an
// endpoint or key.

type NotificationsKeyRequest struct{}

type NotificationsKeyResponse struct {
	// PublicKey is the VAPID applicationServerKey, base64url, uncompressed.
	PublicKey string `json:"public_key"`
}

type NotificationsSubscribeRequest struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256dh string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

type NotificationsSubscribeResponse struct{}

type NotificationsUnsubscribeRequest struct {
	Endpoint string `json:"endpoint"`
}

type NotificationsUnsubscribeResponse struct{}

type NotificationsTestRequest struct {
	Endpoint string `json:"endpoint"`
}

type NotificationsTestResponse struct {
	Sent bool `json:"sent"`
	// Error is a fixed class ("timeout", "refused address", …) when not sent.
	Error string `json:"error,omitempty"`
}

var (
	errNotificationsTooMany  = errors.New("too many devices have notifications on; turn them off on one first")
	errNotificationsUnknown  = errors.New("this device does not have notifications on")
	errNotificationsDisabled = errors.New("web notifications are not available")
)

func (s *controlServer) notifier() (*webNotifier, error) {
	if s.manager == nil || s.manager.webNotify == nil {
		return nil, errNotificationsDisabled
	}
	return s.manager.webNotify, nil
}

func (s *controlServer) notificationsKey(_ context.Context, _ NotificationsKeyRequest, resp *NotificationsKeyResponse) error {
	if err := s.requireMutationAdmission(); err != nil {
		return err
	}
	n, err := s.notifier()
	if err != nil {
		return err
	}
	keys, err := n.keys()
	if err != nil {
		return err
	}
	resp.PublicKey = keys.PublicKey()
	return nil
}

func (s *controlServer) notificationsSubscribe(_ context.Context, req NotificationsSubscribeRequest, _ *NotificationsSubscribeResponse) error {
	if err := s.requireMutationAdmission(); err != nil {
		return err
	}
	n, err := s.notifier()
	if err != nil {
		return err
	}
	sub := webpush.Subscription{Endpoint: req.Endpoint, P256dh: req.Keys.P256dh, Auth: req.Keys.Auth}
	if err := sub.Validate(); err != nil {
		return err
	}
	return n.subscribe(sub)
}

func (s *controlServer) notificationsUnsubscribe(_ context.Context, req NotificationsUnsubscribeRequest, _ *NotificationsUnsubscribeResponse) error {
	if err := s.requireMutationAdmission(); err != nil {
		return err
	}
	n, err := s.notifier()
	if err != nil {
		return err
	}
	n.removeDevice(req.Endpoint)
	return nil
}

func (s *controlServer) notificationsTest(_ context.Context, req NotificationsTestRequest, resp *NotificationsTestResponse) error {
	if err := s.requireMutationAdmission(); err != nil {
		return err
	}
	n, err := s.notifier()
	if err != nil {
		return err
	}
	res, err := n.sendTest(req.Endpoint)
	if err != nil {
		return err
	}
	resp.Sent = res.Err == nil
	if res.Err != nil {
		resp.Error = res.Err.Error()
	}
	return nil
}

// subscribe adds a device, or refreshes its keys keeping its created_at, so an
// app that re-subscribes on every open does not reset what counts as news.
func (n *webNotifier) subscribe(sub webpush.Subscription) error {
	n.mu.Lock()
	loaded := n.loaded
	n.mu.Unlock()
	if !loaded {
		if _, err := n.load(); err != nil {
			return err
		}
	}
	var devices int
	err := n.store.locked(func(st *webNotifyState) (bool, error) {
		for i := range st.Devices {
			if st.Devices[i].Endpoint == sub.Endpoint {
				if st.Devices[i].Subscription == sub {
					devices = len(st.Devices)
					return false, nil
				}
				st.Devices[i].Subscription = sub
				devices = len(st.Devices)
				return true, nil
			}
		}
		if len(st.Devices) >= maxWebNotifyDevices {
			return false, errNotificationsTooMany
		}
		st.Devices = append(st.Devices, webNotifyDevice{Subscription: sub, CreatedAt: n.now().UTC()})
		devices = len(st.Devices)
		return true, nil
	})
	if err != nil {
		return err
	}
	n.setActive(devices)
	return nil
}

// sendTest sends one test notification to the asking device only, once, from
// the request's goroutine. It holds no lock while sending.
func (n *webNotifier) sendTest(endpoint string) (webpush.Result, error) {
	var dev *webNotifyDevice
	if err := n.store.locked(func(st *webNotifyState) (bool, error) {
		for i := range st.Devices {
			if st.Devices[i].Endpoint == endpoint {
				d := st.Devices[i]
				dev = &d
			}
		}
		return false, nil
	}); err != nil {
		return webpush.Result{}, err
	}
	if dev == nil {
		return webpush.Result{}, errNotificationsUnknown
	}
	sender, err := n.sender()
	if err != nil {
		return webpush.Result{}, err
	}
	payload := webNotifyPayload{V: 1, Test: true, Title: "Agent Factory", Body: "Notifications are on for this device.", Badge: n.badge()}
	n.mu.Lock()
	stop := n.stop
	n.mu.Unlock()
	res := n.deliverOnce(sender, *dev, mustJSON(payload), stop)
	return res, nil
}
