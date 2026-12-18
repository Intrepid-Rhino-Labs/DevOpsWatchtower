// Package push sends encoded batches to the collector over one kept-alive HTTP/2 connection.
package push

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire"
	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/wire/pb"
)

// ErrRejected means the collector refused the push as malformed. Sending it again cannot succeed.
var ErrRejected = errors.New("collector rejected the push")

type Client struct {
	// URL is the collector's base URL, such as https://watchtower.example.com.
	URL  string
	HTTP *http.Client
	// Token is the source token sent as a bearer token with each push.
	Token string
}

// NewClient speaks HTTP/2 only: over TLS for https URLs, and in the clear for http URLs.
func NewClient(baseURL string) *Client {
	var protocols http.Protocols
	if strings.HasPrefix(baseURL, "https://") {
		protocols.SetHTTP2(true)
	} else {
		protocols.SetUnencryptedHTTP2(true)
	}
	transport := &http.Transport{
		Protocols:           &protocols,
		ForceAttemptHTTP2:   true,
		MaxIdleConns:        1,
		IdleConnTimeout:     5 * time.Minute,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &Client{URL: strings.TrimSuffix(baseURL, "/"), HTTP: &http.Client{Transport: transport, Timeout: 30 * time.Second}}
}

// Push sends batches, each already encoded by wire.MarshalBatch, and returns the collector's ack.
func (c *Client) Push(ctx context.Context, source, stream string, batches [][]byte) (*pb.PushResponse, error) {
	return c.send(ctx, wire.EncodePush(source, stream, batches))
}

// PushGoodbye is Push with a goodbye for reason, which retires the source at the collector until it pushes
// without one.
func (c *Client) PushGoodbye(ctx context.Context, source, stream string, batches [][]byte, reason string) (*pb.PushResponse, error) {
	return c.send(ctx, wire.EncodePushGoodbye(source, stream, batches, reason))
}

func (c *Client) send(ctx context.Context, body []byte) (*pb.PushResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.URL+wire.IngestPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", wire.ContentType)
	req.Header.Set("Content-Encoding", wire.ContentEncoding)
	req.Header.Set("Authorization", "Bearer "+c.Token)
	res, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	switch {
	case res.StatusCode == http.StatusOK:
		return wire.DecodeResponse(data)
	case res.StatusCode == http.StatusBadRequest, res.StatusCode == http.StatusRequestEntityTooLarge,
		res.StatusCode == http.StatusUnsupportedMediaType:
		return nil, fmt.Errorf("%w: %s: %s", ErrRejected, res.Status, bytes.TrimSpace(data))
	default:
		return nil, fmt.Errorf("collector: %s: %s", res.Status, bytes.TrimSpace(data))
	}
}

// Enroll trades an enrollment code or a group key (whichever is set) for this source's token.
func Enroll(ctx context.Context, baseURL, code, groupKey, source string) (string, error) {
	body, err := json.Marshal(map[string]string{"code": code, "group_key": groupKey, "source": source})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(baseURL, "/")+"/api/v1/enroll", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if res.StatusCode != http.StatusOK {
		return "", fmt.Errorf("enroll: %s: %s", res.Status, bytes.TrimSpace(data))
	}
	var out struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(data, &out); err != nil || out.Token == "" {
		return "", fmt.Errorf("enroll: unexpected answer %q", data)
	}
	return out.Token, nil
}
