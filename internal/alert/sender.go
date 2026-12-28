package alert

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// SignatureHeader is the header of a webhook request that has the HMAC-SHA256 of
// its body, as "sha256=" and the sum in hexadecimal.
const SignatureHeader = "X-Windsor-Signature-256"

// Settings are where the alerts go. A destination with no URL gets none.
type Settings struct {
	// SlackURL is the URL of an incoming webhook of Slack.
	SlackURL string
	// WebhookURL receives each alert as JSON.
	WebhookURL string
	// WebhookKey signs the body of each request to WebhookURL.
	WebhookKey []byte
}

// Destination is one receiver of alerts.
type Destination struct {
	// Name identifies the destination in logs and in the record of what was
	// sent.
	Name    string
	url     string
	body    func(Alert) ([]byte, error)
	signKey []byte
}

// Destinations returns the destinations that the settings name. A webhook with
// no key is an error, because its receiver could not check the sender. The other
// destinations are returned with the error.
func (s Settings) Destinations() ([]Destination, error) {
	var found []Destination
	if s.SlackURL != "" {
		found = append(found, Destination{Name: "slack", url: s.SlackURL, body: slackBody})
	}
	switch {
	case s.WebhookURL == "":
	case len(s.WebhookKey) == 0:
		return found, errors.New("the webhook has no key to sign with")
	default:
		found = append(found, Destination{
			Name: "webhook", url: s.WebhookURL, signKey: s.WebhookKey,
			body: func(a Alert) ([]byte, error) { return json.Marshal(a) },
		})
	}
	return found, nil
}

// Sender posts alerts. The zero value makes three attempts of ten seconds each,
// one and then two seconds apart.
type Sender struct {
	Attempts int
	Timeout  time.Duration
	Backoff  time.Duration
}

// Send posts the alert to the destination. It tries again after a network error,
// a time-out, and the answers 408, 429, and 5xx. It follows no redirect,
// because that would give the signed body to another host.
//
// The error has no URL and no text of the request, because the URL of Slack is a
// secret.
func (s Sender) Send(ctx context.Context, d Destination, a Alert) error {
	attempts, timeout, backoff := s.Attempts, s.Timeout, s.Backoff
	if attempts < 1 {
		attempts = 3
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	if backoff <= 0 {
		backoff = time.Second
	}
	body, err := d.body(a)
	if err != nil {
		return fmt.Errorf("encode the alert: %w", err)
	}
	client := &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	for attempt := 1; ; attempt++ {
		retry, err := post(ctx, client, d, body)
		if err == nil || !retry || attempt == attempts {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

func post(ctx context.Context, client *http.Client, d Destination, body []byte) (retry bool, err error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, d.url, bytes.NewReader(body))
	if err != nil || request.URL.Scheme != "http" && request.URL.Scheme != "https" {
		return false, errors.New("the URL is not a valid HTTP URL")
	}
	request.Header.Set("Content-Type", "application/json")
	if d.signKey != nil {
		mac := hmac.New(sha256.New, d.signKey)
		mac.Write(body)
		request.Header.Set(SignatureHeader, "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	response, err := client.Do(request)
	if err != nil {
		return true, networkError(err)
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64<<10))
	status := response.StatusCode
	if status >= 200 && status < 300 {
		return false, nil
	}
	retry = status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500
	return retry, fmt.Errorf("the receiver answered with the status %d", status)
}

// networkError replaces an error of the HTTP client, whose text has the URL.
func networkError(err error) error {
	var urlError *url.Error
	var netError net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.As(err, &urlError) && urlError.Timeout(), errors.As(err, &netError) && netError.Timeout():
		return errors.New("the receiver did not answer in time")
	}
	return errors.New("the request to the receiver failed")
}
