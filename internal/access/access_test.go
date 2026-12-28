package access

import "testing"

// The whole table, spelled out: changing a permission must change this test.
func TestCan(t *testing.T) {
	want := map[Action]map[Role]bool{
		ViewProject:    {Owner: true, Editor: true, Viewer: true},
		RetryDelivery:  {Owner: true, Editor: true, Viewer: false},
		RequestExport:  {Owner: true, Editor: true, Viewer: false},
		ManageMembers:  {Owner: true, Editor: false, Viewer: false},
		ManageAPIKeys:  {Owner: true, Editor: false, Viewer: false},
		ViewAuditLog:   {Owner: true, Editor: false, Viewer: false},
		ManageSettings: {Owner: false, Editor: false, Viewer: false},
	}
	if len(want) != len(Actions) {
		t.Fatalf("the test covers %d actions, there are %d", len(want), len(Actions))
	}
	for _, a := range Actions {
		for _, r := range Roles {
			if got := Can(r, a); got != want[a][r] {
				t.Errorf("Can(%s, %s) = %v, want %v", r, a, got, want[a][r])
			}
		}
	}
	if Can("admin", ViewProject) || Can("", ViewProject) {
		t.Error("unknown roles must not be allowed anything")
	}
}

func TestValid(t *testing.T) {
	for _, r := range Roles {
		if !r.Valid() {
			t.Errorf("%s should be valid", r)
		}
	}
	for _, r := range []Role{"", "admin", "Owner"} {
		if r.Valid() {
			t.Errorf("%q should not be valid", r)
		}
	}
}
