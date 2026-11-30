package httpx

import (
	"encoding/json"
	"testing"
)

func TestOptional(t *testing.T) {
	type patch struct {
		Name Optional[string] `json:"name"`
	}
	cases := []struct {
		body      string
		set, null bool
		value     string
	}{
		{`{}`, false, false, ""},
		{`{"name":null}`, true, true, ""},
		{`{"name":"x"}`, true, false, "x"},
	}
	for _, tc := range cases {
		var p patch
		if err := json.Unmarshal([]byte(tc.body), &p); err != nil {
			t.Fatal(err)
		}
		if p.Name.Set != tc.set || p.Name.Null != tc.null || p.Name.Value != tc.value {
			t.Errorf("%s: got %+v", tc.body, p.Name)
		}
	}
	var p patch
	if err := json.Unmarshal([]byte(`{"name":1}`), &p); err == nil {
		t.Error("wrong type accepted")
	}
}
