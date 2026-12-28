//go:build integration

package apitest

import (
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
)

// newUser creates a user through the admin API and returns its id.
func (a *api) newUser(email string) string {
	a.t.Helper()
	return a.must(a.do("POST", "/v1/admin/users", adminToken, `{"email":"`+email+`"}`), 201).str("id")
}

func (a *api) setMember(projectID, userID, role string) resp {
	a.t.Helper()
	return a.do("PUT", "/v1/admin/projects/"+projectID+"/members/"+userID, adminToken, `{"role":"`+role+`"}`)
}

// userProjects is "<slug>:<role>" for each project of the user.
func (a *api) userProjects(userID string) []string {
	a.t.Helper()
	var out []string
	for _, p := range a.must(a.do("GET", "/v1/admin/users/"+userID, adminToken, ""), 200).body["projects"].([]any) {
		m := p.(map[string]any)
		out = append(out, m["slug"].(string)+":"+m["role"].(string))
	}
	return out
}

func uniqueEmail(name string) string { return name + "-" + uuid.NewString()[:8] + "@example.com" }

func TestUsers(t *testing.T) {
	a := newAPI(t)
	email := uniqueEmail("ana")

	// Create: normalized; duplicates (any case) and bad addresses refused.
	u := a.must(a.do("POST", "/v1/admin/users", adminToken, `{"email":"  `+strings.ToUpper(email)+` ","name":" Ana Lima "}`), 201)
	if u.str("email") != email || u.str("name") != "Ana Lima" || u.body["platform_admin"] != false ||
		u.body["disabled_at"] != nil || len(u.body["projects"].([]any)) != 0 {
		t.Fatalf("user = %v", u.body)
	}
	id := u.str("id")
	a.must(a.do("POST", "/v1/admin/users", adminToken, `{"email":"`+email+`"}`), 409)
	for _, bad := range []string{`{"email":"Ana <ana@example.com>"}`, `{"email":"ana"}`, `{"email":"ana@example.com","name":"a\nb"}`} {
		if r := a.do("POST", "/v1/admin/users", adminToken, bad); r.status != 422 {
			t.Errorf("%s: %d %v", bad, r.status, r.body)
		}
	}

	// Only the admin token reaches the users API.
	key := a.newProjectKey()
	for _, tok := range []string{"", key} {
		a.must(a.do("GET", "/v1/admin/users", tok, ""), 401)
		a.must(a.do("POST", "/v1/admin/users", tok, `{"email":"`+uniqueEmail("x")+`"}`), 401)
	}

	// Find by email; get one.
	page := a.must(a.do("GET", "/v1/admin/users?email="+strings.ToUpper(email), adminToken, ""), 200)
	if items := page.body["items"].([]any); len(items) != 1 || items[0].(map[string]any)["id"] != id {
		t.Fatalf("by email: %v", page.body)
	}
	a.must(a.do("GET", "/v1/admin/users/"+uuid.NewString(), adminToken, ""), 404)

	// Platform admin and disabling.
	p := a.must(a.do("PATCH", "/v1/admin/users/"+id, adminToken, `{"platform_admin":true,"disabled":true}`), 200)
	if p.body["platform_admin"] != true || p.body["disabled_at"] == nil || p.str("email") != email {
		t.Fatalf("patched = %v", p.body)
	}
	disabledAt := p.body["disabled_at"]
	p = a.must(a.do("PATCH", "/v1/admin/users/"+id, adminToken, `{"disabled":true}`), 200)
	if p.body["disabled_at"] != disabledAt {
		t.Fatalf("disabling again changed disabled_at: %v → %v", disabledAt, p.body["disabled_at"])
	}
	// A disabled user can't be a new project's first owner.
	if r := a.do("POST", "/v1/admin/projects", adminToken, `{"slug":"it-`+uuid.NewString()[:8]+`","name":"x","owner_user_id":"`+id+`"}`); r.status != 422 || r.errField() != "owner_user_id" {
		t.Fatalf("disabled owner: %d %v", r.status, r.body)
	}
	p = a.must(a.do("PATCH", "/v1/admin/users/"+id, adminToken, `{"disabled":false,"name":null}`), 200)
	if p.body["disabled_at"] != nil || p.str("name") != "" {
		t.Fatalf("re-enabled = %v", p.body)
	}
	a.must(a.do("PATCH", "/v1/admin/users/"+id, adminToken, `{"email":"other@example.com"}`), 400) // the email can't change
}

func TestMembershipsAndRoles(t *testing.T) {
	a := newAPI(t)
	ana, bo, cy := a.newUser(uniqueEmail("ana")), a.newUser(uniqueEmail("bo")), a.newUser(uniqueEmail("cy"))

	// A project created with a first owner; an unknown owner creates nothing.
	slug1 := "it-" + uuid.NewString()[:8]
	p1 := a.must(a.do("POST", "/v1/admin/projects", adminToken, `{"slug":"`+slug1+`","name":"One","owner_user_id":"`+ana+`"}`), 201).str("id")
	slug2 := "it-" + uuid.NewString()[:8]
	if r := a.do("POST", "/v1/admin/projects", adminToken, `{"slug":"`+slug2+`","name":"Two","owner_user_id":"`+uuid.NewString()+`"}`); r.status != 422 {
		t.Fatalf("unknown owner: %d %v", r.status, r.body)
	}
	p2 := a.must(a.do("POST", "/v1/admin/projects", adminToken, `{"slug":"`+slug2+`","name":"Two"}`), 201).str("id") // the slug is still free

	// Add (201) and change (200) memberships.
	m := a.must(a.setMember(p2, bo, "editor"), 201)
	if m.str("role") != "editor" || m.str("user_id") != bo {
		t.Fatalf("member = %v", m.body)
	}
	a.must(a.setMember(p2, bo, "owner"), 200)
	a.must(a.setMember(p2, cy, "viewer"), 201)
	a.must(a.setMember(p1, cy, "editor"), 201)

	// Each user sees only their own memberships.
	for user, want := range map[string]string{ana: slug1 + ":owner", bo: slug2 + ":owner", cy: slug1 + ":editor," + slug2 + ":viewer"} {
		got := a.userProjects(user)
		if strings.Join(got, ",") != want && !(len(got) == 2 && got[1]+","+got[0] == want) {
			t.Errorf("user %s: %v, want %s", user, got, want)
		}
	}
	// Members are listed owners first.
	members := a.must(a.do("GET", "/v1/admin/projects/"+p2+"/members", adminToken, ""), 200).body["items"].([]any)
	if len(members) != 2 || members[0].(map[string]any)["role"] != "owner" || members[1].(map[string]any)["role"] != "viewer" {
		raw, _ := json.Marshal(members)
		t.Fatalf("members: %s", raw)
	}

	// Validation and not found.
	if r := a.setMember(p1, bo, "admin"); r.status != 422 || r.errField() != "role" {
		t.Errorf("bad role: %d %v", r.status, r.body)
	}
	a.must(a.setMember(uuid.NewString(), bo, "viewer"), 404)
	a.must(a.setMember(p1, uuid.NewString(), "viewer"), 404)
	a.must(a.do("DELETE", "/v1/admin/projects/"+p1+"/members/"+bo, adminToken, ""), 404) // not a member
	a.must(a.do("GET", "/v1/admin/projects/"+uuid.NewString()+"/members", adminToken, ""), 404)
	a.must(a.do("GET", "/v1/admin/projects/"+p1+"/members", a.newProjectKey(), ""), 401)

	// The last owner can't be demoted or removed…
	if r := a.setMember(p1, ana, "editor"); r.status != 409 || !strings.Contains(r.body["error"].(map[string]any)["message"].(string), "at least one owner") {
		t.Fatalf("demote last owner: %d %v", r.status, r.body)
	}
	a.must(a.do("DELETE", "/v1/admin/projects/"+p1+"/members/"+ana, adminToken, ""), 409)
	// …but can once there's another owner.
	a.must(a.setMember(p1, cy, "owner"), 200)
	a.must(a.setMember(p1, ana, "viewer"), 200)
	a.must(a.do("DELETE", "/v1/admin/projects/"+p1+"/members/"+ana, adminToken, ""), 204)
	if got := a.userProjects(ana); len(got) != 0 {
		t.Fatalf("ana still in %v", got)
	}
	a.must(a.do("DELETE", "/v1/admin/projects/"+p1+"/members/"+cy, adminToken, ""), 409) // cy is now the last owner

	// A disabled member stays listed, marked disabled.
	a.must(a.do("PATCH", "/v1/admin/users/"+bo, adminToken, `{"disabled":true}`), 200)
	for _, it := range a.must(a.do("GET", "/v1/admin/projects/"+p2+"/members", adminToken, ""), 200).body["items"].([]any) {
		if m := it.(map[string]any); m["user_id"] == bo && m["disabled"] != true {
			t.Fatalf("disabled member: %v", m)
		}
	}
}

// Two owners removing each other at the same moment: one must stay.
func TestLastOwnerUnderConcurrency(t *testing.T) {
	a := newAPI(t)
	for range 5 {
		ana, bo := a.newUser(uniqueEmail("ana")), a.newUser(uniqueEmail("bo"))
		p := a.must(a.do("POST", "/v1/admin/projects", adminToken, `{"slug":"it-`+uuid.NewString()[:8]+`","name":"x","owner_user_id":"`+ana+`"}`), 201).str("id")
		a.must(a.setMember(p, bo, "owner"), 201)

		var wg sync.WaitGroup
		statuses := make([]int, 2)
		for i, u := range []string{ana, bo} {
			wg.Go(func() {
				if i == 0 {
					statuses[i] = a.do("DELETE", "/v1/admin/projects/"+p+"/members/"+u, adminToken, "").status
				} else {
					statuses[i] = a.setMember(p, u, "viewer").status
				}
			})
		}
		wg.Wait()
		owners := 0
		for _, it := range a.must(a.do("GET", "/v1/admin/projects/"+p+"/members", adminToken, ""), 200).body["items"].([]any) {
			if it.(map[string]any)["role"] == "owner" {
				owners++
			}
		}
		if owners != 1 {
			t.Fatalf("statuses %v left %d owners", statuses, owners)
		}
	}
}
