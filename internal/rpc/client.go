package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
)

// ErrNotConnected means that there was no connection to the agent, so it has
// received nothing and the call can be repeated safely.
var ErrNotConnected = errors.New("cannot connect to the agent")

// Client calls operations of the agent. It may be used concurrently; each Call
// has its own connection.
type Client struct {
	dial func(context.Context) (net.Conn, error)
}

func NewClient(socketPath string) *Client {
	return &Client{dial: func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socketPath)
	}}
}

func (c *Client) connect(ctx context.Context) (net.Conn, error) {
	conn, err := c.dial(ctx)
	if err != nil {
		if ctx.Err() != nil { // the reason why it failed
			err = ctx.Err()
		}
		return nil, fmt.Errorf("%w: %w", ErrNotConnected, err)
	}
	return conn, nil
}

// Ping reports whether the agent accepts connections, without asking it for
// anything. The error is ErrNotConnected.
func (c *Client) Ping(ctx context.Context) error {
	conn, err := c.connect(ctx)
	if err != nil {
		return err
	}
	return conn.Close()
}

// Call runs an operation and returns its result. It passes progress messages to
// p, which may be nil, from the calling goroutine.
//
// An error reported by the agent is an *Error. An error that is ErrNotConnected,
// to be found with errors.Is, means that nothing was sent. Any other error means
// that there was no usable answer, so a state-changing operation may or may not
// have run.
// Cancelling ctx closes the connection, which does not stop a state-changing
// operation that is already running.
func Call[Req, Resp any](ctx context.Context, c *Client, op string, req Req, p Progress) (Resp, error) {
	return CallWithin[Req, Resp](ctx, context.Background(), c, op, req, p)
}

// CallWithin is like Call, but takes the request back when start ends. If the agent
// has not started the operation by then, it never will, and says so: the error is an
// *Error with CodeNotStarted. Otherwise the answer comes as usual, until ctx ends.
func CallWithin[Req, Resp any](ctx, start context.Context, c *Client, op string, req Req, p Progress) (Resp, error) {
	var resp Resp
	result, err := c.call(ctx, start, op, req, p)
	var reported *Error
	switch {
	case errors.As(err, &reported):
		return resp, reported
	case err == nil:
		err = json.Unmarshal(result, &resp)
	case errors.Is(err, ErrNotConnected):
	case ctx.Err() != nil: // the reason why the connection broke
		err = ctx.Err()
	}
	if err != nil {
		var zero Resp
		return zero, fmt.Errorf("agent operation %s: %w", op, err)
	}
	return resp, nil
}

func (c *Client) call(ctx, start context.Context, op string, req any, p Progress) (json.RawMessage, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	line, err := json.Marshal(request{Op: op, Req: body})
	if err != nil {
		return nil, err
	}
	conn, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	defer context.AfterFunc(ctx, func() { conn.Close() })()

	// The agent may refuse a request before it has read all of it, so there
	// can be an answer although sending failed.
	_, sendErr := conn.Write(append(line, '\n'))
	defer context.AfterFunc(start, func() {
		if half, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = half.CloseWrite() // if the connection is gone, so is the answer
		} else {
			conn.Close()
		}
	})()
	for dec := json.NewDecoder(conn); ; {
		var r response
		if err := dec.Decode(&r); err != nil {
			if sendErr != nil {
				return nil, sendErr
			}
			if errors.Is(err, io.EOF) {
				err = errors.New("the agent closed the connection without an answer")
			}
			return nil, err
		}
		switch {
		case r.Error != nil:
			return nil, r.Error
		case r.Result != nil:
			return r.Result, nil
		case r.Progress == nil:
			return nil, errors.New("the agent sent an answer without content")
		case p != nil:
			p(*r.Progress)
		}
	}
}
