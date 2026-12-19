package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/Intrepid-Rhino-Labs/DevOpsWatchtower/internal/auth"
)

// retire asks the running collector at svc.BaseURL to take source off the fleet, and returns what it did.
// The retired sources the alarm engine reads are in the collector's memory, so writing the database here
// would change nothing until a restart. The call is made with a deploy token of its own, revoked once the
// collector has answered: whoever can write the data directory may already make one.
func retire(svc *auth.Service, source, reason string, force bool) (string, error) {
	token, id, err := svc.CreateDeployToken("host admin", "admin-retire")
	if err != nil {
		return "", err
	}
	defer svc.RevokeToken("host admin", id)
	body, err := json.Marshal(map[string]any{"reason": reason, "force": force})
	if err != nil {
		return "", err
	}
	req, err := http.NewRequest(http.MethodPost, svc.BaseURL+"/api/v1/sources/"+url.PathEscape(source)+"/retire", bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return "", fmt.Errorf("the collector at %s did not answer (--origin names it, and it must be running): %w", svc.BaseURL, err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	var answer struct {
		Error   string `json:"error"`
		Reason  string `json:"reason"`
		Already bool   `json:"already"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil || res.StatusCode != http.StatusOK {
		if answer.Error == "" {
			answer.Error = string(bytes.TrimSpace(raw))
		}
		return "", fmt.Errorf("%s: %s", res.Status, answer.Error)
	}
	if answer.Already {
		return fmt.Sprintf("%s was already retired (%s)", source, answer.Reason), nil
	}
	return fmt.Sprintf("%s retired (%s)", source, answer.Reason), nil
}
