package auth

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/thepaulm/tentaicle/internal/terminal"
)

const authVersion byte = 2
const authGrant byte = 1
const authLease byte = 2
const authReady byte = 3

// AuthorizeAgent runs before the first terminal-start frame. Its expected grant
// comes from authenticated signaling, and fingerprint comes from actual DTLS.
func AuthorizeAgent(ctx context.Context, wire terminal.Wire, token string, keys map[string]string, origin, user, agent, connection, fingerprint string) (context.Context, terminal.Wire, context.CancelFunc, error) {
	claims, err := VerifyGrant(token, keys, origin)
	if err != nil || claims.Kind != "grant" || claims.User != user || claims.Agent != agent || claims.Connection != connection || claims.Fingerprint != fingerprint {
		return nil, nil, nil, ErrDenied
	}
	setup, cancelSetup := context.WithTimeout(ctx, 10*time.Second)
	defer cancelSetup()
	frame, err := wire.Receive(setup)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(frame) < 3 || frame[0] != authVersion || frame[1] != authGrant || string(frame[2:]) != token {
		return nil, nil, nil, ErrDenied
	}
	ctx, cancel := context.WithCancel(ctx)
	guard := &authorizedWire{Wire: wire, origin: origin, keys: keys, claims: claims, cancel: cancel, updated: make(chan struct{}, 1)}
	guard.expires.Store(localExpiry(claims.Expires))
	guard.signedExpiry.Store(claims.Expires)
	if err := wire.Send(setup, []byte{authVersion, authReady}); err != nil {
		cancel()
		return nil, nil, nil, err
	}
	go guard.watch(ctx)
	return ctx, guard, cancel, nil
}

type authorizedWire struct {
	terminal.Wire
	origin       string
	keys         map[string]string
	claims       Claims
	expires      atomic.Int64
	signedExpiry atomic.Int64
	cancel       context.CancelFunc
	updated      chan struct{}
}

func localExpiry(expiry int64) int64 { return min(expiry, time.Now().Add(LeaseLifetime).Unix()) }

func (w *authorizedWire) Drain(ctx context.Context) error {
	if d, ok := w.Wire.(interface{ Drain(context.Context) error }); ok {
		return d.Drain(ctx)
	}
	return nil
}

func (w *authorizedWire) checkExpiry() error {
	if time.Now().Unix() >= w.expires.Load() {
		w.cancel()
		return errors.New("connection authorization expired")
	}
	return nil
}

func (w *authorizedWire) Send(ctx context.Context, frame []byte) error {
	if err := w.checkExpiry(); err != nil {
		return err
	}
	return w.Wire.Send(ctx, frame)
}

func (w *authorizedWire) Receive(ctx context.Context) ([]byte, error) {
	for {
		if err := w.checkExpiry(); err != nil {
			return nil, err
		}
		frame, err := w.Wire.Receive(ctx)
		if err != nil {
			return nil, err
		}
		if err := w.checkExpiry(); err != nil {
			return nil, err
		}
		if len(frame) == 0 || frame[0] != authVersion {
			return frame, nil
		}
		if len(frame) < 3 || frame[1] != authLease {
			return nil, ErrDenied
		}
		lease, err := VerifyGrant(string(frame[2:]), w.keys, w.origin)
		if err != nil || lease.Kind != "lease" || !SameConnection(w.claims, lease) {
			return nil, ErrDenied
		}
		// In particular, replay under clock skew must not repeatedly move a
		// locally capped expiry forward without a new coordinator permission.
		if lease.Expires <= w.signedExpiry.Load() {
			continue
		}
		w.signedExpiry.Store(lease.Expires)
		w.expires.Store(localExpiry(lease.Expires))
		select {
		case w.updated <- struct{}{}:
		default:
		}
	}
}
func (w *authorizedWire) watch(ctx context.Context) {
	for {
		delay := time.Until(time.Unix(w.expires.Load(), 0))
		if delay <= 0 {
			w.cancel()
			return
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-w.updated:
			timer.Stop()
		case <-timer.C:
		}
	}
}
func AuthorizeClient(ctx context.Context, wire terminal.Wire, token string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := wire.Send(ctx, append([]byte{authVersion, authGrant}, []byte(token)...)); err != nil {
		return err
	}
	frame, err := wire.Receive(ctx)
	if err != nil {
		return err
	}
	if len(frame) != 2 || frame[0] != authVersion || frame[1] != authReady {
		return ErrDenied
	}
	return nil
}
func (c *Client) RenewConnection(ctx context.Context, wire terminal.Wire, grant Claims, keys map[string]string) error {
	return c.renewConnectionEvery(ctx, wire, grant, keys, LeaseInterval)
}

func (c *Client) renewConnectionEvery(ctx context.Context, wire terminal.Wire, grant Claims, keys map[string]string, interval time.Duration) error {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		var reply struct {
			Lease string `json:"lease"`
		}
		if err := c.Authenticated(ctx, "POST", "/v1/auth/lease", map[string]string{"connection_id": grant.Connection}, &reply); err != nil {
			return err
		}
		lease, err := VerifyGrant(reply.Lease, keys, c.Origin)
		if err != nil || lease.Kind != "lease" || !SameConnection(grant, lease) {
			return ErrDenied
		}
		if err := wire.Send(ctx, append([]byte{authVersion, authLease}, []byte(reply.Lease)...)); err != nil {
			return err
		}
	}
}
