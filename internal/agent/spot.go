package agent

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

// IMDS is EC2's instance metadata service.
const IMDS = "http://169.254.169.254"

// SpotEvery is how often the agent asks for a spot interruption notice. AWS gives two minutes' warning.
const SpotEvery = 5 * time.Second

// Spot polls EC2's instance metadata, with IMDSv2 session tokens, for a spot interruption notice.
type Spot struct {
	// URL is the metadata service's base URL: IMDS, or a stand-in in tests.
	URL   string
	HTTP  *http.Client
	Every time.Duration

	token string
}

var errNotEC2 = errors.New("no instance metadata service")

func (s *Spot) newToken(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, s.URL+"/latest/api/token", nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "21600")
	res, err := s.HTTP.Do(req)
	if err != nil {
		return errors.Join(errNotEC2, err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 4096))
	if res.StatusCode != http.StatusOK || len(body) == 0 {
		return errNotEC2
	}
	s.token = strings.TrimSpace(string(body))
	return nil
}

// notice asks once whether AWS has scheduled this instance's interruption.
func (s *Spot) notice(ctx context.Context) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.URL+"/latest/meta-data/spot/instance-action", nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("X-aws-ec2-metadata-token", s.token)
	res, err := s.HTTP.Do(req)
	if err != nil {
		return false, err
	}
	defer res.Body.Close()
	io.Copy(io.Discard, io.LimitReader(res.Body, 4096))
	switch res.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	case http.StatusUnauthorized:
		s.token = ""
	}
	return false, errors.New("metadata: " + res.Status)
}

// Watch calls onNotice once when an interruption notice appears. It returns then, when ctx ends, or at
// once when there is no metadata service, which means the host is not on EC2.
func (s *Spot) Watch(ctx context.Context, onNotice func()) {
	if s.HTTP == nil {
		s.HTTP = &http.Client{Timeout: 2 * time.Second}
	}
	every := s.Every
	if every <= 0 {
		every = SpotEvery
	}
	if err := s.newToken(ctx); err != nil {
		return
	}
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if s.token == "" && s.newToken(ctx) != nil {
			continue
		}
		if found, err := s.notice(ctx); err == nil && found {
			onNotice()
			return
		}
	}
}

// InstanceType asks the metadata service at url (IMDS, or a stand-in) for the EC2 instance type, such as
// t4g.small. An error means the host is not on EC2 or the service did not answer.
func InstanceType(ctx context.Context, url string, client *http.Client) (string, error) {
	return metadata(ctx, url, client, "instance-type")
}

// InstanceID asks the metadata service for the EC2 instance id, such as i-0123456789abcdef0.
func InstanceID(ctx context.Context, url string, client *http.Client) (string, error) {
	return metadata(ctx, url, client, "instance-id")
}

// metadata reads one short value from the instance metadata service with an IMDSv2 token.
func metadata(ctx context.Context, url string, client *http.Client, item string) (string, error) {
	if client == nil {
		client = &http.Client{Timeout: 2 * time.Second}
	}
	s := &Spot{URL: url, HTTP: client}
	if err := s.newToken(ctx); err != nil {
		return "", err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url+"/latest/meta-data/"+item, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("X-aws-ec2-metadata-token", s.token)
	res, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(res.Body, 256))
	t := strings.TrimSpace(string(body))
	if res.StatusCode != http.StatusOK || t == "" || strings.ContainsAny(t, " \n\t") {
		return "", errors.New("metadata: " + item + ": " + res.Status)
	}
	return t, nil
}
