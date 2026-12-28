package forestry

import (
	"context"
	"net/url"
	"time"

	"github.com/AbrahamCete/natura2000-cli/internal/iepnb"
)

// Client searches the forestry layers through the shared hardened IEPNB client, which owns the
// transport, redirect, retry, response-size, and loopback-override rules.
type Client struct {
	wfs  *iepnb.Client
	pace func(context.Context) error
}

// Option configures a Client.
type Option func(*Client)

// WithPacer runs fn before every upstream request, after all input validation. An error from fn
// is returned unchanged and no request is sent.
func WithPacer(fn func(context.Context) error) Option {
	return func(c *Client) { c.pace = fn }
}

// New wraps the shared IEPNB client.
func New(wfs *iepnb.Client, opts ...Option) *Client {
	c := &Client{wfs: wfs}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// Loopback reports whether the client is configured to use a loopback override.
func (c *Client) Loopback() bool { return c.wfs.LocalTestOverride() }

func withDefaultTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, ok := ctx.Deadline(); ok {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, DefaultTimeout)
}

func (c *Client) get(ctx context.Context, query url.Values, label string) ([]byte, error) {
	if c.pace != nil {
		if err := c.pace(ctx); err != nil {
			return nil, err
		}
	}
	return c.wfs.FetchWFS(ctx, WFSPath, query, label, owsException)
}

func (c *Client) now() time.Time { return c.wfs.Now() }
