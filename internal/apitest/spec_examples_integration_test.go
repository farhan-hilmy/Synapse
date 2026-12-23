//go:build integration

package apitest

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"synapse"
)

// specNode walks the parsed spec by keys.
func specNode(t *testing.T, doc map[string]any, keys ...string) any {
	t.Helper()
	var cur any = doc
	for _, k := range keys {
		m, ok := cur.(map[string]any)
		if !ok {
			t.Fatalf("spec: %s is not an object", strings.Join(keys, "."))
		}
		if cur, ok = m[k]; !ok {
			t.Fatalf("spec: missing %s", strings.Join(keys, " > "))
		}
	}
	return cur
}

func requestExample(t *testing.T, doc map[string]any, path, method, name string) string {
	t.Helper()
	v := specNode(t, doc, "paths", path, method, "requestBody", "content", "application/json", "examples", name, "value")
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func keysOf(v any) []string {
	m, _ := v.(map[string]any)
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sameKeys(t *testing.T, what string, example, actual any) {
	t.Helper()
	if e, a := strings.Join(keysOf(example), ","), strings.Join(keysOf(actual), ","); e != a {
		t.Errorf("%s fields differ between the spec example and the API:\n  spec: %s\n  api:  %s", what, e, a)
	}
}

// TestSpecExamplesWork sends the spec's request examples to the real API, and
// checks the timeline example has the same fields as a real timeline.
func TestSpecExamplesWork(t *testing.T) {
	var doc map[string]any
	if err := yaml.Unmarshal(synapse.OpenAPI, &doc); err != nil {
		t.Fatal(err)
	}
	a := newAPI(t)
	projectID, key := a.newProject()

	// Changing a project's email settings.
	p := a.must(a.do("PATCH", "/v1/admin/projects/"+projectID, adminToken,
		requestExample(t, doc, "/v1/admin/projects/{id}", "patch", "platformEmail")), 200)
	if p.body["platform_email"] != true {
		t.Fatalf("project = %v", p.body)
	}

	// Creating a connection (the http_out example; nothing listens on its port).
	conn := a.must(a.do("POST", "/v1/connections", key, requestExample(t, doc, "/v1/connections", "post", "httpOut")), 201)
	if conn.body["has_secret"] != true || conn.body["kind"] != "http_out" {
		t.Fatalf("connection = %v", conn.body)
	}
	a.must(a.do("POST", "/v1/routes", key, `{"name":"all","max_attempts":1,"destination_connection_id":"`+conn.str("id")+`"}`), 201)
	// The other connection examples are valid too.
	for _, name := range []string{"pollHTTP", "webhookIn", "resendStatus", "emailOut"} {
		a.must(a.do("POST", "/v1/connections", key, requestExample(t, doc, "/v1/connections", "post", name)), 201)
	}
	// The email example is a valid event (it goes to the catch-all route here).
	a.must(a.do("POST", "/v1/events", key, requestExample(t, doc, "/v1/events", "post", "emailSend")), 202)

	// Ingesting an event.
	a.startWorkers()
	ev := a.must(a.do("POST", "/v1/events", key, requestExample(t, doc, "/v1/events", "post", "orderCreated")), 202)
	eventID := ev.str("event_id")
	// The example's destination may or may not answer; either way the delivery
	// ends after its one attempt, with an attempt to compare.
	eventually(t, "delivery attempted", func() bool { return a.eventStatus(eventID) != "pending" })

	// Reading the timeline: same fields as the spec's example, at every level.
	tl := a.must(a.do("GET", "/v1/events/"+eventID, key, ""), 200)
	example := specNode(t, doc, "paths", "/v1/events/{id}", "get", "responses", "200", "content", "application/json", "examples", "failed", "value")
	sameKeys(t, "timeline", example, tl.body)
	exDelivery := example.(map[string]any)["deliveries"].([]any)[0]
	delivery := tl.body["deliveries"].([]any)[0]
	sameKeys(t, "timeline delivery", exDelivery, delivery)
	sameKeys(t, "attempt", exDelivery.(map[string]any)["attempt_history"].([]any)[0], delivery.(map[string]any)["attempt_history"].([]any)[0])

	// Requesting an export.
	x := a.must(a.do("POST", "/v1/exports", key, requestExample(t, doc, "/v1/exports", "post", "runsCSV")), 202)
	if x.str("status") != "queued" || x.str("export_id") == "" {
		t.Fatalf("export = %v", x.body)
	}
}
