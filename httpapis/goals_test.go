package httpapis

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/vogo/vage/session/tree"
	"github.com/vogo/vv/cli"
)

func TestGoalsAcrossClients(t *testing.T) {
	s := tree.NewMapTreeStore()
	m := http.NewServeMux()
	mountGoals(m, s)
	var out strings.Builder
	if err := cli.Goals(t.Context(), s, "s", "add A", &out); err != nil {
		t.Fatal(err)
	}
	tr, _ := s.GetTree(t.Context(), "s")
	id := tr.Cursor
	call := func(method, path, body string, status int, part string) {
		t.Helper()
		w := httptest.NewRecorder()
		m.ServeHTTP(w, httptest.NewRequest(method, "/v1/sessions/s/goals"+path, strings.NewReader(body)))
		if w.Code != status || !strings.Contains(w.Body.String(), part) {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	call("GET", "", "", 200, id)
	call("GET", "/"+id, "", 200, "objective")
	b := `{"expected_version":1,"request_id":"pause","changes":[{"op":"pause","id":"` + id + `"}]}`
	call("POST", "/changes", b, 200, "version")
	call("POST", "/changes", b, 200, "version")
	call("POST", "/changes", strings.Replace(b, "pause", "retry", 1), 409, "conflict")
	call("POST", "/changes", "{} {}", 400, "error")
	out.Reset()
	if err := cli.Goals(t.Context(), s, "s", "list", &out); err != nil || !strings.Contains(out.String(), "paused") {
		t.Fatal(err, out.String())
	}
}
