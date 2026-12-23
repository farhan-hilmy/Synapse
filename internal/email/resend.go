package email

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
)

// ResendURL is Resend's API.
const ResendURL = "https://api.resend.com"

// Resend sends email through Resend's HTTP API.
type Resend struct {
	Client  *http.Client
	BaseURL string // ResendURL; tests point it elsewhere
	APIKey  string
}

// Result is what the provider answered.
type Result struct {
	Status int    // HTTP status; 0 when no answer arrived
	Body   []byte // the start of the answer, for the attempt record
	// ErrName and ErrMessage are the provider's error, when it gave one.
	ErrName, ErrMessage string
}

const maxAnswer = 2 << 10

type resendTag struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type resendRequest struct {
	From    string            `json:"from"`
	To      []string          `json:"to"`
	Cc      []string          `json:"cc,omitempty"`
	Bcc     []string          `json:"bcc,omitempty"`
	ReplyTo []string          `json:"reply_to,omitempty"`
	Subject string            `json:"subject"`
	Text    *string           `json:"text,omitempty"`
	HTML    string            `json:"html,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Tags    []resendTag       `json:"tags,omitempty"`
}

// Send sends m. idempotencyKey makes a repeated send of the same message a
// no-op on Resend's side for 24 hours; tenant becomes the "tenant" tag.
// A transport error is returned as err; any HTTP answer is in Result.
func (r Resend) Send(ctx context.Context, idempotencyKey, tenant string, m Message) (Result, error) {
	req := resendRequest{
		From: m.From, To: m.To, Cc: m.Cc, Bcc: m.Bcc, ReplyTo: m.ReplyTo,
		Subject: m.Subject, HTML: m.HTML, Headers: m.Headers,
	}
	if m.Text != "" { // without text, Resend derives it from the HTML
		req.Text = &m.Text
	}
	names := make([]string, 0, len(m.Tags))
	for name := range m.Tags {
		names = append(names, name)
	}
	sort.Strings(names) // a stable body, so a retry matches the idempotency key
	for _, name := range names {
		req.Tags = append(req.Tags, resendTag{name, m.Tags[name]})
	}
	if tenant = tagSafe(tenant); tenant != "" {
		req.Tags = append(req.Tags, resendTag{TenantTag, tenant})
	}

	body, err := json.Marshal(req)
	if err != nil {
		return Result{}, err
	}
	base := r.BaseURL
	if base == "" {
		base = ResendURL
	}
	hreq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/emails", bytes.NewReader(body))
	if err != nil {
		return Result{}, err
	}
	hreq.Header.Set("Authorization", "Bearer "+r.APIKey)
	hreq.Header.Set("Content-Type", "application/json")
	hreq.Header.Set("User-Agent", "Synapse") // Resend rejects requests without one
	hreq.Header.Set("Idempotency-Key", idempotencyKey)

	resp, err := r.Client.Do(hreq)
	if err != nil {
		return Result{}, err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))

	res := Result{Status: resp.StatusCode, Body: raw}
	if resp.StatusCode >= 300 {
		var e struct {
			Name    string `json:"name"`
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &e) == nil {
			res.ErrName, res.ErrMessage = e.Name, e.Message
		}
	}
	return res, nil
}

// Describe renders a failed answer for people reading the timeline.
func (res Result) Describe() string {
	msg := fmt.Sprintf("Resend: HTTP %d %s", res.Status, http.StatusText(res.Status))
	if res.ErrName != "" {
		msg += " (" + res.ErrName + ")"
	}
	if res.ErrMessage != "" {
		msg += ": " + res.ErrMessage
	}
	return msg
}

// tagSafe keeps only the characters Resend allows in tags.
func tagSafe(s string) string {
	var b strings.Builder
	for _, c := range s {
		if c == '_' || c == '-' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			b.WriteRune(c)
		}
	}
	if b.Len() > 256 {
		return b.String()[:256]
	}
	return b.String()
}
