// Package email is Synapse's email format and its providers.
//
// Services send an event of type email.send whose payload is a Message.
// The format belongs to Synapse, not to a provider: an email_out connection
// decides which provider sends it (Resend for now), so the provider can be
// replaced without changing any service.
package email

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/mail"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
)

// EventType is the type of events an email_out connection sends.
const EventType = "email.send"

const (
	MaxRecipients = 50 // to, cc and bcc together
	maxSubject    = 998
	maxTags       = 20
	// TenantTag is set by Synapse on every email; services can't set it.
	TenantTag = "tenant"
)

// Message is the payload of an email.send event.
type Message struct {
	From    string            `json:"from,omitempty"`
	To      Addresses         `json:"to"`
	Cc      Addresses         `json:"cc,omitempty"`
	Bcc     Addresses         `json:"bcc,omitempty"`
	ReplyTo Addresses         `json:"reply_to,omitempty"`
	Subject string            `json:"subject"`
	Text    string            `json:"text,omitempty"`
	HTML    string            `json:"html,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Tags    map[string]string `json:"tags,omitempty"`
}

// Addresses is a list of addresses. In JSON it may also be a single string.
type Addresses []string

func (a *Addresses) UnmarshalJSON(b []byte) error {
	var one string
	if err := json.Unmarshal(b, &one); err == nil {
		*a = Addresses{one}
		return nil
	}
	var many []string
	if err := json.Unmarshal(b, &many); err != nil {
		return fmt.Errorf("must be an address or a list of addresses")
	}
	*a = many
	return nil
}

// Error is a problem with an email; Field names the payload field.
type Error struct {
	Field   string
	Message string
}

func (e *Error) Error() string { return e.Field + ": " + e.Message }

func errf(field, format string, a ...any) *Error {
	return &Error{Field: field, Message: fmt.Sprintf(format, a...)}
}

// Defaults are the connection's values for fields a message leaves out.
type Defaults struct {
	From    string
	ReplyTo []string
}

// Rules limit what a message may do. Empty rules allow anything.
type Rules struct {
	// AllowedRecipientDomains, when set, is the only domains to, cc and bcc
	// may use (exact match, lowercase).
	AllowedRecipientDomains []string
	// AllowedSenders, when set, is the only senders from may use: entries
	// from SenderEntry, each a whole address or a whole domain.
	AllowedSenders []string
}

// Parse decodes an email.send payload, fills in defaults and validates it.
func Parse(payload json.RawMessage, d Defaults, r Rules) (Message, error) {
	var m Message
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return Message{}, &Error{Field: "payload", Message: strings.TrimPrefix(err.Error(), "json: ")}
	}
	if m.From == "" {
		m.From = d.From
	}
	if len(m.ReplyTo) == 0 {
		m.ReplyTo = d.ReplyTo
	}
	if err := m.validate(r); err != nil {
		return Message{}, err
	}
	return m, nil
}

func (m *Message) validate(r Rules) error {
	if m.From == "" {
		return errf("from", "is required (the connection has no default from)")
	}
	from, err := Address(m.From)
	if err != nil {
		return errf("from", "%s", err)
	}
	if len(r.AllowedSenders) > 0 && !SenderAllowed(from, r.AllowedSenders) {
		return errf("from", "%s isn't one of the project's allowed senders", from)
	}
	total := 0
	for _, list := range []struct {
		field string
		addrs Addresses
	}{{"to", m.To}, {"cc", m.Cc}, {"bcc", m.Bcc}} {
		for i, a := range list.addrs {
			addr, err := Address(a)
			if err != nil {
				return errf(fmt.Sprintf("%s[%d]", list.field, i), "%s", err)
			}
			if len(r.AllowedRecipientDomains) > 0 && !slices.Contains(r.AllowedRecipientDomains, Domain(addr)) {
				return errf(fmt.Sprintf("%s[%d]", list.field, i), "the domain %s isn't allowed by this connection", Domain(addr))
			}
		}
		total += len(list.addrs)
	}
	if len(m.To) == 0 {
		return errf("to", "needs at least one address")
	}
	if total > MaxRecipients {
		return errf("to", "to, cc and bcc together can have at most %d addresses, not %d", MaxRecipients, total)
	}
	for i, a := range m.ReplyTo {
		if _, err := Address(a); err != nil {
			return errf(fmt.Sprintf("reply_to[%d]", i), "%s", err)
		}
	}
	if strings.TrimSpace(m.Subject) == "" {
		return errf("subject", "is required")
	}
	if len(m.Subject) > maxSubject || strings.ContainsAny(m.Subject, "\r\n") {
		return errf("subject", "must be one line of at most %d bytes", maxSubject)
	}
	if m.Text == "" && m.HTML == "" {
		return errf("text", "set text, html or both")
	}
	for name, value := range m.Headers {
		if !httpguts.ValidHeaderFieldName(name) || !httpguts.ValidHeaderFieldValue(value) {
			return errf("headers", "%q is not a valid header", name)
		}
		if reservedHeaders[strings.ToLower(name)] {
			return errf("headers", "%q is set from the email's fields and can't be a custom header", name)
		}
	}
	if len(m.Tags) > maxTags {
		return errf("tags", "at most %d tags", maxTags)
	}
	for name, value := range m.Tags {
		if strings.EqualFold(name, TenantTag) {
			return errf("tags", "%q is set by Synapse", TenantTag)
		}
		if !tagPattern.MatchString(name) || !tagPattern.MatchString(value) {
			return errf("tags", "names and values must be 1–256 ASCII letters, digits, _ or -: %q=%q", name, value)
		}
	}
	return nil
}

// Headers that would bypass the checked fields (sender, recipients) or that
// the provider sets itself.
var reservedHeaders = map[string]bool{
	"from": true, "sender": true, "to": true, "cc": true, "bcc": true, "reply-to": true,
	"subject": true, "content-type": true, "content-transfer-encoding": true, "mime-version": true,
	"return-path": true, "date": true, "message-id": true,
}

var tagPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)

// Address checks one address, written as "a@example.com" or
// "Name <a@example.com>", and returns the bare address with a lowercase domain.
func Address(s string) (string, error) {
	if strings.ContainsAny(s, "\r\n") {
		return "", fmt.Errorf("%q is not a valid email address", s)
	}
	a, err := mail.ParseAddress(s)
	if err != nil {
		return "", fmt.Errorf("%q is not a valid email address", s)
	}
	at := strings.LastIndexByte(a.Address, '@')
	if at < 1 || !ValidDomain(a.Address[at+1:]) {
		return "", fmt.Errorf("%q is not a valid email address", s)
	}
	return a.Address[:at+1] + strings.ToLower(a.Address[at+1:]), nil
}

// SenderEntry checks one allowed-sender entry, a bare address such as
// "acme@notify.example.com" or a domain such as "acme.com", and returns it in
// lowercase. A domain entry allows that domain only, not its subdomains.
func SenderEntry(s string) (string, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	if !strings.Contains(s, "@") {
		if !ValidDomain(s) {
			return "", fmt.Errorf("%q is not an email address or a domain such as example.com", s)
		}
		return s, nil
	}
	addr, err := Address(s)
	if err != nil || addr != s {
		return "", fmt.Errorf("%q is not a bare email address such as news@example.com", s)
	}
	return s, nil
}

// SenderAllowed reports whether the bare address addr (from Address) matches
// one of the entries (from SenderEntry). Matching ignores case.
func SenderAllowed(addr string, entries []string) bool {
	addr = strings.ToLower(addr)
	for _, e := range entries {
		if e == addr || e == Domain(addr) {
			return true
		}
	}
	return false
}

// Domain returns the domain of a bare address from Address.
func Domain(addr string) string { return addr[strings.LastIndexByte(addr, '@')+1:] }

var domainPattern = regexp.MustCompile(`^(?i)([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z][a-z0-9-]{0,61}[a-z0-9]$`)

// ValidDomain reports whether s is a domain name with at least two labels.
func ValidDomain(s string) bool { return len(s) <= 253 && domainPattern.MatchString(s) }
