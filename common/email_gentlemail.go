package common

import (
	"bytes"
	"context"
	"net/http"
	"net/mail"
	"net/url"
	"strings"
	"time"
)

const (
	DefaultGentleMailBaseURL = "https://mail.appbox.fun"
	DefaultGentleMailFrom    = "notify@wanmo.ai"
)

func ValidateGentleMailConfiguration(apiKey, from, baseURL string) error {
	if strings.TrimSpace(apiKey) == "" || strings.ContainsAny(apiKey, "\r\n\x00") {
		return NewMessage("GentleMail API key is not configured or invalid")
	}
	addr, err := mail.ParseAddress(strings.TrimSpace(from))
	if err != nil || addr.Address != strings.TrimSpace(from) || strings.ContainsAny(from, "\r\n\x00") {
		return NewMessage("Enter a valid sender email address")
	}
	rawURL := strings.TrimSpace(baseURL)
	base, err := url.Parse(rawURL)
	if err != nil || base.Scheme != "https" || base.Hostname() == "" || base.User != nil || strings.ContainsAny(rawURL, "?#") {
		return NewMessage("Enter a valid HTTPS base URL")
	}
	return nil
}

// GentleMail derives plain text when the caller supplies only HTML.
func sendGentleMailEmail(apiKey, from, baseURL, subject, receiver, content string) error {
	if err := ValidateGentleMailConfiguration(apiKey, from, baseURL); err != nil {
		return err
	}
	var to []string
	for address := range strings.SplitSeq(receiver, ";") {
		recipient, err := mail.ParseAddress(strings.TrimSpace(address))
		if err != nil {
			return NewMessage("Invalid email address")
		}
		to = append(to, recipient.Address)
	}
	payload, err := Marshal(struct {
		From    string   `json:"from"`
		To      []string `json:"to"`
		Subject string   `json:"subject"`
		HTML    string   `json:"html"`
	}{strings.TrimSpace(from), to, subject, content})
	if err != nil {
		return NewMessage("GentleMail request failed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	endpoint := strings.TrimRight(strings.TrimSpace(baseURL), "/") + "/api/v1/send"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return NewMessage("GentleMail request failed")
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	req.Header.Set("Content-Type", "application/json")
	resp, err := emailAPIClient.Do(req)
	if err != nil {
		return NewMessage("GentleMail request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return NewMessage("GentleMail email delivery failed (HTTP {{status}})", map[string]any{"status": resp.StatusCode})
	}
	return nil
}
