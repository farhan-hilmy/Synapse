// Package filter evaluates the simple conditions used by routes and by the
// poll_http "ready" check (ARCHITECTURE.md §7.4).
//
// A filter is a list of conditions joined with AND; an empty filter matches
// everything. Documents are values decoded by encoding/json (maps, slices,
// float64, string, bool, nil), so numbers compare as float64 on both sides.
package filter

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strconv"
	"strings"
)

const (
	OpEq     = "eq"
	OpNeq    = "neq"
	OpIn     = "in"
	OpExists = "exists"
)

const (
	maxConditions = 20
	maxPathLen    = 200
)

// Condition compares the value at Path.
//
//	eq      value at path equals Value
//	neq     not eq (true when the path is missing)
//	in      value at path equals one of Value (an array)
//	exists  path is present and not null (no Value)
type Condition struct {
	Path  string `json:"path"`
	Op    string `json:"op"`
	Value any    `json:"value,omitempty"`
}

// Filter is a list of conditions joined with AND.
type Filter []Condition

// Error points at the condition that is invalid.
type Error struct {
	Index   int
	Field   string // "path", "op" or "value"
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("[%d].%s: %s", e.Index, e.Field, e.Message) }

// Parse decodes and validates a filter. An empty or null input is an empty filter.
func Parse(raw json.RawMessage) (Filter, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return Filter{}, nil
	}
	var f Filter
	if err := json.Unmarshal(raw, &f); err != nil {
		return nil, fmt.Errorf("must be an array of {path, op, value}: %w", err)
	}
	if f == nil {
		f = Filter{}
	}
	return f, f.Validate()
}

// Validate checks every condition.
func (f Filter) Validate() error {
	if len(f) > maxConditions {
		return &Error{Index: maxConditions, Field: "path", Message: fmt.Sprintf("at most %d conditions", maxConditions)}
	}
	for i, c := range f {
		if err := c.validate(); err != nil {
			err.Index = i
			return err
		}
	}
	return nil
}

func (c Condition) validate() *Error {
	if c.Path == "" || len(c.Path) > maxPathLen || strings.HasPrefix(c.Path, ".") ||
		strings.HasSuffix(c.Path, ".") || strings.Contains(c.Path, "..") {
		return &Error{Field: "path", Message: "must be a dotted path such as payload.verdict"}
	}
	switch c.Op {
	case OpEq, OpNeq:
		if c.Value == nil {
			return &Error{Field: "value", Message: c.Op + " needs a value"}
		}
	case OpIn:
		if _, ok := c.Value.([]any); !ok {
			return &Error{Field: "value", Message: "in needs an array value"}
		}
	case OpExists:
		if c.Value != nil {
			return &Error{Field: "value", Message: "exists takes no value"}
		}
	default:
		return &Error{Field: "op", Message: "must be one of eq, neq, in, exists"}
	}
	return nil
}

// Match reports whether doc satisfies every condition.
func (f Filter) Match(doc any) bool {
	for _, c := range f {
		if !c.match(doc) {
			return false
		}
	}
	return true
}

func (c Condition) match(doc any) bool {
	v, ok := Lookup(doc, c.Path)
	switch c.Op {
	case OpEq:
		return ok && equal(v, c.Value)
	case OpNeq:
		return !ok || !equal(v, c.Value)
	case OpIn:
		if !ok {
			return false
		}
		for _, want := range c.Value.([]any) {
			if equal(v, want) {
				return true
			}
		}
		return false
	case OpExists:
		return ok && v != nil
	}
	return false
}

func equal(a, b any) bool { return reflect.DeepEqual(a, b) }

// Lookup follows a dotted path through objects; a numeric segment indexes an array.
func Lookup(doc any, path string) (any, bool) {
	cur := doc
	for seg := range strings.SplitSeq(path, ".") {
		switch node := cur.(type) {
		case map[string]any:
			next, ok := node[seg]
			if !ok {
				return nil, false
			}
			cur = next
		case []any:
			i, err := strconv.Atoi(seg)
			if err != nil || i < 0 || i >= len(node) {
				return nil, false
			}
			cur = node[i]
		default:
			return nil, false
		}
	}
	return cur, true
}
