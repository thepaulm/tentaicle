// Package transport adapts bounded, reliable WebRTC messages to context-aware I/O.
package transport

import (
	"context"
	"errors"
	"time"

	"github.com/pion/webrtc/v4"
)

const MaxFrameSize = 16 * 1024

// Channel has one receive consumer and serializes its senders. It never logs data.
type Channel struct {
	dc     *webrtc.DataChannel
	ctx    context.Context
	cancel context.CancelFunc
	frames chan []byte
	space  chan struct{}
	sender chan struct{}
}

func NewChannel(ctx context.Context, dc *webrtc.DataChannel, fail func(error)) *Channel {
	ctx, cancel := context.WithCancel(ctx)
	c := &Channel{dc: dc, ctx: ctx, cancel: cancel, frames: make(chan []byte, 4), space: make(chan struct{}, 1), sender: make(chan struct{}, 1)}
	dc.SetBufferedAmountLowThreshold(32 * 1024)
	dc.OnBufferedAmountLow(func() {
		select {
		case c.space <- struct{}{}:
		default:
		}
	})
	dc.OnMessage(func(message webrtc.DataChannelMessage) {
		if message.IsString || len(message.Data) == 0 || len(message.Data) > MaxFrameSize {
			fail(errors.New("invalid terminal frame"))
			cancel()
			return
		}
		data := append([]byte(nil), message.Data...)
		// A full bounded queue applies SCTP receive backpressure. Cancellation
		// unblocks callbacks before the peer connection is closed.
		select {
		case c.frames <- data:
		case <-ctx.Done():
		}
	})
	return c
}

func (c *Channel) Close() { c.cancel() }

func (c *Channel) Receive(ctx context.Context) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if c.ctx.Err() != nil {
		return nil, errors.New("terminal channel closed")
	}
	select {
	case data := <-c.frames:
		return data, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.ctx.Done():
		return nil, errors.New("terminal channel closed")
	}
}

func (c *Channel) Send(ctx context.Context, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.ctx.Err() != nil {
		return errors.New("terminal channel closed")
	}
	if len(data) == 0 || len(data) > MaxFrameSize {
		return errors.New("terminal frame exceeds transport bounds")
	}
	select {
	case c.sender <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.ctx.Done():
		return errors.New("terminal channel closed")
	}
	defer func() { <-c.sender }()
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.ctx.Err() != nil {
		return errors.New("terminal channel closed")
	}
	for c.dc.BufferedAmount()+uint64(len(data)) > 64*1024 {
		select {
		case <-c.space:
		case <-ctx.Done():
			return ctx.Err()
		case <-c.ctx.Done():
			return errors.New("terminal channel closed")
		}
	}
	return c.dc.Send(data)
}

func (c *Channel) Drain(ctx context.Context) error {
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for c.dc.BufferedAmount() != 0 {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return ctx.Err()
		case <-c.ctx.Done():
			return errors.New("terminal channel closed")
		}
	}
	return nil
}
