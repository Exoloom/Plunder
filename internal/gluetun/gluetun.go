// Package gluetun reads the VPN's forwarded port from gluetun's HTTP control server, so the torrent
// client can accept incoming peer connections.
package gluetun

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// Candidates are the control URLs gluetun usually answers on: localhost when Plunder shares
// gluetun's network (network_mode: service:gluetun), else the container name.
var Candidates = []string{"http://127.0.0.1:8000", "http://gluetun:8000"}

const readTimeout = 5 * time.Second

type Client struct {
	baseURL string
	apiKey  string
	http    *http.Client
}

func New(baseURL, apiKey string) *Client {
	return &Client{baseURL: baseURL, apiKey: apiKey, http: &http.Client{}}
}

// ForwardedPort returns the first forwarded port, or 0 if gluetun has none yet.
func (c *Client) ForwardedPort(ctx context.Context) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	var body struct {
		Port  int   `json:"port"`
		Ports []int `json:"ports"`
	}
	if err := c.get(ctx, "/v1/portforward", &body); err != nil {
		return 0, err
	}
	if len(body.Ports) > 0 && body.Ports[0] != 0 {
		return body.Ports[0], nil
	}
	return body.Port, nil
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+path, nil)
	if err != nil {
		return err
	}
	if c.apiKey != "" {
		req.Header.Set("X-API-Key", c.apiKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("gluetun refused the API key (HTTP %d): give it access to GET %s in gluetun's control server auth config", resp.StatusCode, path)
	default:
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Detect returns the first of urls where gluetun's control server answers, or "" if none does. An
// answer that needs an API key still counts: gluetun is there, the key comes next.
func Detect(ctx context.Context, urls []string) string {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	found := make([]bool, len(urls))
	var wg sync.WaitGroup
	for i, u := range urls {
		wg.Go(func() {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u+"/v1/portforward", nil)
			if err != nil {
				return
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			switch resp.StatusCode {
			case http.StatusUnauthorized, http.StatusForbidden:
				found[i] = true
			case http.StatusOK:
				var body struct {
					Port *int `json:"port"`
				}
				found[i] = json.NewDecoder(resp.Body).Decode(&body) == nil && body.Port != nil
			}
		})
	}
	wg.Wait()
	for i, ok := range found {
		if ok {
			return urls[i]
		}
	}
	return ""
}
