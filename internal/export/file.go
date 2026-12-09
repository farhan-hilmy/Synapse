package export

import (
	"bufio"
	"encoding/csv"
	"encoding/json"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"synapse/internal/filter"
)

// row is one event as read for an export.
type row struct {
	ID                 uuid.UUID       `json:"id"`
	Type               string          `json:"type"`
	Status             string          `json:"status"`
	SourceConnectionID *uuid.UUID      `json:"source_connection_id"`
	ReceivedAt         time.Time       `json:"received_at"`
	CompletedAt        *time.Time      `json:"completed_at"`
	Payload            json.RawMessage `json:"payload"`
}

// writer writes rows in one format.
type writer interface {
	write(r row) error
	close() error
}

func newWriter(f Format, w io.Writer, fields []string) (writer, error) {
	if f == FormatJSON {
		bw := bufio.NewWriter(w)
		return &jsonWriter{bw: bw, enc: json.NewEncoder(bw)}, nil
	}
	cw := csv.NewWriter(w)
	header := []string{"event_id", "type", "status", "received_at"}
	if len(fields) == 0 {
		header = append(header, "payload")
	} else {
		header = append(header, fields...)
	}
	return &csvWriter{cw: cw, fields: fields}, cw.Write(header)
}

type jsonWriter struct {
	bw  *bufio.Writer
	enc *json.Encoder
}

func (j *jsonWriter) write(r row) error { return j.enc.Encode(r) } // one JSON object per line
func (j *jsonWriter) close() error      { return j.bw.Flush() }

type csvWriter struct {
	cw     *csv.Writer
	fields []string
}

func (c *csvWriter) write(r row) error {
	rec := []string{r.ID.String(), r.Type, r.Status, r.ReceivedAt.UTC().Format(time.RFC3339Nano)}
	if len(c.fields) == 0 {
		rec = append(rec, safeCell(string(r.Payload)))
		return c.cw.Write(rec)
	}
	var payload any
	_ = json.Unmarshal(r.Payload, &payload)
	doc := map[string]any{
		"id": r.ID.String(), "type": r.Type, "status": r.Status,
		"received_at": r.ReceivedAt.UTC().Format(time.RFC3339Nano), "payload": payload,
	}
	for _, f := range c.fields {
		v, _ := filter.Lookup(doc, f)
		rec = append(rec, safeCell(cell(v)))
	}
	return c.cw.Write(rec)
}

func (c *csvWriter) close() error {
	c.cw.Flush()
	return c.cw.Error()
}

// cell renders a JSON value for a CSV cell: text as is, numbers without
// exponent, missing or null as empty, objects and arrays as JSON.
func cell(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	default:
		b, _ := json.Marshal(v)
		return string(b)
	}
}

// safeCell stops spreadsheet apps from running a cell as a formula
// (CSV injection): a value starting with = + - @ or a control character is
// prefixed with a single quote. Plain numbers such as -5 are left alone.
func safeCell(s string) string {
	if s == "" || !strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return s
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return s
	}
	return "'" + s
}
