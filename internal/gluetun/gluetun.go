// Package gluetun reads the VPN's forwarded port from gluetun's HTTP control server, so the
// torrent client can listen on it and accept incoming peer connections.
package gluetun

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

type Client struct {
	baseURL string
	apiKey  string
	http    *http.Client
	log     *slog.Logger
}

func New(baseURL, apiKey string, log *slog.Logger) *Client {
	return &Client{baseURL: baseURL, apiKey: apiKey, http: &http.Client{Timeout: 5 * time.Second}, log: log}
}

// ForwardedPort returns the first forwarded port, or 0 if port forwarding isn't up yet.
func (c *Client) ForwardedPort(ctx context.Context) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/v1/portforward", nil)
	if err != nil {
		return 0, err
	}
	if c.apiKey != "" {
		req.Header.Set("X-API-Key", c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return 0, fmt.Errorf("HTTP %d: set Plunder's gluetun API key setting and give that key access to GET /v1/portforward in gluetun's control server auth config", resp.StatusCode)
	default:
		return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var body struct {
		Port  int   `json:"port"`
		Ports []int `json:"ports"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return 0, err
	}
	if len(body.Ports) > 0 && body.Ports[0] != 0 {
		return body.Ports[0], nil
	}
	return body.Port, nil
}

// WaitForPort polls until gluetun reports a forwarded port or ctx ends.
func (c *Client) WaitForPort(ctx context.Context) (int, error) {
	lastLog := time.Time{}
	for {
		port, err := c.ForwardedPort(ctx)
		if err == nil && port != 0 {
			return port, nil
		}
		if time.Since(lastLog) > 30*time.Second {
			lastLog = time.Now()
			if err != nil {
				c.log.Warn("waiting for gluetun forwarded port", "err", err)
			} else {
				c.log.Info("waiting for gluetun forwarded port (is VPN_PORT_FORWARDING=on?)")
			}
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
}

// ErrPortChanged is returned by Watch when the forwarded port moves away from the one in use.
var ErrPortChanged = errors.New("gluetun forwarded port changed")

// Watch returns ErrPortChanged once the forwarded port differs from current. The torrent library
// can't change its listen port at runtime, so the caller exits and the container restarts.
func (c *Client) Watch(ctx context.Context, current int) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		port, err := c.ForwardedPort(ctx)
		if err != nil {
			c.log.Debug("checking gluetun forwarded port", "err", err)
			continue
		}
		if port != 0 && port != current {
			c.log.Warn("gluetun forwarded port changed; restarting", "old", current, "new", port)
			return ErrPortChanged
		}
	}
}
