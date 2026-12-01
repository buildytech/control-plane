package edge

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func backend(name string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, name+" "+r.URL.Path+" "+r.Header.Get("X-Forwarded-Host"))
	}))
}

func TestRouting(t *testing.T) {
	ru, eu := backend("ru"), backend("eu")
	defer ru.Close()
	defer eu.Close()
	e := &Edge{Cookie: "stand", Stands: map[string]Stand{
		"ru": {Name: "ru", Addr: strings.TrimPrefix(ru.URL, "http://"), Home: "/_cp/"},
		"eu": {Name: "eu", Addr: strings.TrimPrefix(eu.URL, "http://"), Home: "/_cp/"},
	}}
	get := func(path, cookie string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("GET", "http://pub.example/"+strings.TrimPrefix(path, "/"), nil)
		if cookie != "" {
			r.AddCookie(&http.Cookie{Name: "stand", Value: cookie})
		}
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		return w
	}
	if w := get("/x", ""); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/__stand/" {
		t.Fatalf("no stand: %d %s", w.Code, w.Header().Get("Location"))
	}
	w := get("/__stand/eu", "")
	if w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Set-Cookie"), "stand=eu") {
		t.Fatalf("pick: %d", w.Code)
	}
	if b := get("/x", "eu").Body.String(); b != "eu /x pub.example" {
		t.Fatalf("cookie route: %q", b)
	}
	if b := get("/p/ru-abc/", "eu").Body.String(); !strings.HasPrefix(b, "ru /p/ru-abc/") {
		t.Fatalf("slug route: %q", b)
	}
	if w := get("/__stand/nope", ""); w.Code != http.StatusNotFound {
		t.Fatalf("unknown stand: %d", w.Code)
	}
}
