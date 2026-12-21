package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/bochlab/waystone/internal/auth"
	"github.com/bochlab/waystone/internal/catalog"
	"github.com/bochlab/waystone/internal/discovery"
	"github.com/bochlab/waystone/internal/testdb"
)

func exercise(t *testing.T, dsn string) {
	t.Helper()
	for _, k := range []string{"WAYSTONE_OIDC_ISSUER", "WAYSTONE_OIDC_CLIENT_ID", "WAYSTONE_OIDC_CLIENT_SECRET", "WAYSTONE_SETUP_KEY"} {
		t.Setenv(k, "")
	}
	db, err := catalog.Open(t.Context(), t.TempDir(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a, err := auth.New(t.Context(), db, "")
	if err != nil {
		t.Fatal(err)
	}
	assets := fstest.MapFS{
		"index.html":    {Data: []byte("Waystone UI")},
		"assets/app.js": {Data: []byte("app")},
	}
	handler, err := New(a, catalog.Store{DB: db}, assets, &discovery.Service{}, Config{Version: "test", MCP: true})
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(handler)
	defer ts.Close()
	client := ts.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client.Jar, _ = cookiejar.New(nil)
	token := ""
	request := func(method, path, body string, status int) string {
		t.Helper()
		r, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Accept", "application/json, text/event-stream")
		if method == "POST" || method == "PUT" {
			r.Header.Set("Content-Type", "application/json")
		}
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		data, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != status {
			t.Fatalf("%s %s got %d want %d, %s", method, path, res.StatusCode, status, data)
		}
		if res.Header.Get("Referrer-Policy") != "no-referrer" {
			t.Fatal("missing referrer policy")
		}
		if status == 302 {
			return res.Header.Get("Location")
		}
		return string(data)
	}
	get := func(path string, status int) string { t.Helper(); return request("GET", path, "", status) }
	get("/readyz", 200)
	get("/assets/", 404)
	get("/assets/missing.js", 404)
	if get("/assets/app.js", 200) != "app" {
		t.Fatal("missing frontend asset")
	}
	get("/api/discovery", 401)
	get("/api/shortcuts", 401)
	if !strings.HasPrefix(get("/s/go?q=nas", 302), "/?next=") {
		t.Fatal("missing login return")
	}
	request("POST", "/api/setup", "null", 400)
	request("POST", "/api/setup", "{} {}", 400)
	request("POST", "/api/setup", `{"username":"`+strings.Repeat("a", 128<<10)+`"}`, 413)
	request("POST", "/api/setup", `{"username":"admin","password":"local-test-pass","anonymous":true}`, 204)
	request("POST", "/api/import", `{"data":"`+strings.Repeat(" ", catalog.MaxImportBytes)+`"}`, 413)
	request("POST", "/api/import", `{"data":"version: 1"}`, 200)
	if strings.TrimSpace(get("/api/discovery", 200)) != "[]" {
		t.Fatal("disabled discovery should return an empty list")
	}
	request("POST", "/api/shortcuts", `{"name":"NAS","keyword":"nas","url":"http://storage.local","aliases":["files"]}`, 200)
	request("POST", "/api/shortcuts", `{"name":"Lab","keyword":"lab","url":"http://lab.local","personal":true}`, 200)
	for _, query := range []string{"limit=0", "limit=501", "limit=a", "offset=-1", "offset=a"} {
		get("/api/shortcuts?"+query, 400)
	}
	if page := get("/api/shortcuts?limit=1&offset=1", 200); strings.Contains(page, "lab.local") || !strings.Contains(page, "storage.local") {
		t.Fatal("unexpected REST page")
	}
	request("POST", "/api/shortcuts", `{"name":"Bad","keyword":"bad","url":"javascript:alert(1)"}`, 400)
	request("POST", "/api/providers", `{"name":"GitHub","key":"git","template":"https://git.example/search?q={q}"}`, 200)
	if get("/s/go?q=files", 302) != "http://storage.local" || get("/s/git?q=a+%26+b", 302) != "https://git.example/search?q=a%20%26%20b" {
		t.Fatal("redirect")
	}
	// A preview of an existing shortcut does not add a visit.
	if !strings.Contains(get("/api/resolve?provider=go&q=files", 200), "storage.local") {
		t.Fatal("preview")
	}
	checkVisits := func() {
		t.Helper()
		var provider, shortcut int
		err := db.QueryRowContext(t.Context(), "SELECT p.uses,s.uses FROM providers p JOIN shortcuts s ON p.key=s.provider WHERE p.key='go' AND s.keyword='nas'").Scan(&provider, &shortcut)
		if err != nil || provider != 1 || shortcut != 1 {
			t.Fatalf("visits: provider=%d shortcut=%d err=%v; want 1 each", provider, shortcut, err)
		}
	}
	checkVisits()
	// Fail only the shortcut update. The provider update must roll back, but
	// the client should still get the URL resolved before accounting began.
	block := "ALTER TABLE shortcuts ADD CONSTRAINT no_visit_updates CHECK (uses<=1)"
	unblock := "ALTER TABLE shortcuts DROP CONSTRAINT no_visit_updates"
	if dsn == "" {
		block = "CREATE TRIGGER no_visit_updates BEFORE UPDATE OF uses ON shortcuts BEGIN SELECT RAISE(ABORT, 'test visit write failure'); END"
		unblock = "DROP TRIGGER no_visit_updates"
	}
	if _, err := db.ExecContext(t.Context(), block); err != nil {
		t.Fatal(err)
	}
	if got := get("/s/go?q=files", 302); got != "http://storage.local" {
		t.Errorf("unexpected redirect: %q", got)
	}
	checkVisits()
	if _, err := db.ExecContext(t.Context(), unblock); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(get("/api/resolve?provider=go&q=na", 200), "storage.local") {
		t.Fatal("suggestion")
	}
	if !strings.Contains(get("/api/export?format=yaml", 200), "storage.local") {
		t.Fatal("export")
	}
	const member = `{"username":"reader","password":"local-member-pass"}`
	request("POST", "/api/users", member, 201)
	request("POST", "/mcp", "{}", 401)
	raw := request("POST", "/api/tokens", `{"name":"test"}`, 201)
	var out struct{ Token string }
	if json.Unmarshal([]byte(raw), &out) != nil || out.Token == "" {
		t.Fatal("token creation")
	}
	request("POST", "/api/logout", "{}", 204)
	get("/api/shortcuts", 401)
	if get("/s/go?q=nas", 302) != "http://storage.local" || get("/s/go?q=lab", 200) != "Waystone UI" {
		t.Fatal("anonymous resolution")
	}
	if strings.Contains(get("/api/resolve?provider=go&q=na", 200), "storage.local") {
		t.Fatal("anonymous suggestions")
	}
	request("POST", "/api/login", member, 204)
	get("/api/discovery", 403)
	request("POST", "/api/logout", "{}"+strings.Repeat(" ", 128<<10), 413)
	request("POST", "/api/logout", `{"unexpected":true}`, 400)
	get("/api/shortcuts", 200)
	request("POST", "/api/logout", "{}"+strings.Repeat(" ", (128<<10)-2), 204)
	get("/api/shortcuts", 401)
	token = out.Token
	get("/api/shortcuts", 200)
	request("POST", "/api/users", "{}", 403)
	rpc := func(method, params string) string {
		t.Helper()
		result := request("POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":`+params+`}`, 200)
		if strings.Contains(result, `"error":`) || strings.Contains(result, `"isError":true`) {
			t.Fatal(result)
		}
		return result
	}
	rpc("initialize", `{"protocolVersion":"2025-11-25","clientInfo":{"name":"test","version":"1"},"capabilities":{}}`)
	if !strings.Contains(rpc("tools/list", "{}"), "resolve_shortcut") {
		t.Fatal("MCP tools")
	}
	call := func(name, args string) string {
		t.Helper()
		return rpc("tools/call", `{"name":"`+name+`","arguments":`+args+`}`)
	}
	call("create_shortcut", `{"provider":"go","name":"Argo CD","url":"https://argo.local","keyword":"argo","personal":true}`)
	if page := call("list_shortcuts", `{"limit":1,"offset":1}`); !strings.Contains(page, "lab.local") || strings.Contains(page, "argo.local") {
		t.Fatal("unexpected MCP directory page")
	}
	if page := call("search_shortcuts", `{"query":"local","limit":1,"offset":1}`); !strings.Contains(page, "lab.local") || strings.Contains(page, "argo.local") {
		t.Fatal("unexpected MCP search page")
	}
	if !strings.Contains(call("search_shortcuts", `{"query":"argo"}`), "argo.local") {
		t.Fatal("search")
	}
	if !strings.Contains(call("resolve_shortcut", `{"provider":"go","query":"argo"}`), "argo.local") {
		t.Fatal("resolution")
	}
	const search = "https://git.example/search?q=two%20words"
	if !strings.Contains(get("/api/resolve?provider=git&q=two+words", 200), search) ||
		!strings.Contains(call("resolve_shortcut", `{"provider":"git","query":"two words"}`), search) {
		t.Fatal("provider fallback preview")
	}
	var created []catalog.Shortcut
	if json.Unmarshal([]byte(get("/api/shortcuts?q=argo", 200)), &created) != nil || len(created) != 1 {
		t.Fatal("MCP shortcut missing from REST directory")
	}
	call("update_shortcut", `{"id":"`+created[0].ID+`","provider":"go","name":"Argo CD","url":"https://new.local","keyword":"argo","personal":true}`)
	if !strings.Contains(call("list_shortcuts", "{}"), "new.local") || get("/s/go?q=argo", 302) != "https://new.local" {
		t.Fatal("MCP edit was not applied")
	}
	call("save_provider", `{"key":"yt","name":"YouTube","template":"https://video.example/results?search_query={q}","enabled":true}`)
	if !strings.Contains(call("list_providers", "{}"), "YouTube") {
		t.Fatal("provider")
	}
	var providers []catalog.Provider
	if json.Unmarshal([]byte(get("/api/providers", 200)), &providers) != nil {
		t.Fatal("invalid provider list")
	}
	for _, p := range providers {
		if p.Key == "yt" {
			call("delete_provider", `{"id":"`+p.ID+`"}`)
		}
	}
	if strings.Contains(call("list_providers", "{}"), "YouTube") {
		t.Fatal("MCP delete was not applied")
	}
}

func TestImportAdmission(t *testing.T) {
	s := server{imports: make(chan struct{}, 1)}
	try := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/import", strings.NewReader(body))
		r.ContentLength = -1
		r.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		headers(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.importData(w, r, auth.User{})
		})).ServeHTTP(rec, r)
		return rec
	}
	s.imports <- struct{}{}
	if res := try("{}"); res.Code != 429 || res.Header().Get("Retry-After") == "" {
		t.Fatal("expected busy response")
	}
	<-s.imports
	if res := try(`{"data":"` + strings.Repeat(" ", catalog.MaxImportBytes) + `"}`); res.Code != 413 {
		t.Fatal("streamed import exceeded limit")
	}
	if res := try("{}"); res.Code != 400 || len(s.imports) != 0 {
		t.Fatal("failed import held the import slot")
	}
}

func TestHostNames(t *testing.T) {
	hosts, err := allowedHosts("https://go.example.com:8443", "lab.example, waystone")
	if err != nil {
		t.Fatal(err)
	}
	h := hosts.check(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for host, want := range map[string]int{
		"localhost:8080": 204, "127.0.0.1": 204, "192.0.2.3:8080": 204,
		"[::1]:8080": 204, "[2001:db8::5]": 204, "GO.EXAMPLE.COM.:8443": 204,
		"lab.example": 204, "waystone:8080": 204, "other.example": 421,
		"sub.lab.example": 421, "localhost.example": 421, "": 421,
	} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Host = host
		r.Header.Set("X-Forwarded-Host", "go.example.com")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != want {
			t.Errorf("host %q returned %d, want %d", host, rec.Code, want)
		}
	}
	for _, base := range []string{"ftp://example.org", "https://example.org/path", "https://name@example.org", "https://example.org:65536", "example.org", "https://example.org?foo"} {
		if _, err := allowedHosts(base, ""); err == nil {
			t.Errorf("accepted base URL %q", base)
		}
	}
	for _, value := range []string{"*.example.com", "a,,b", "https://go.example.com", "a b", "example.com:443", "a..b"} {
		if _, err := allowedHosts("", value); err == nil {
			t.Errorf("accepted alias %q", value)
		}
	}
}

func TestServer(t *testing.T) {
	t.Run("SQLite", func(t *testing.T) { exercise(t, "") })
	t.Run("PostgreSQL", func(t *testing.T) { exercise(t, testdb.Postgres(t)) })
}

func TestCrossOrigin(t *testing.T) {
	h := headers(http.NewCrossOriginProtection().Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected write") })))
	for _, media := range []string{"text/plain", "application/json"} {
		r := httptest.NewRequest("POST", "https://waystone.local/api/setup", nil)
		r.Header.Set("Origin", "https://other.example")
		r.Header.Set("Content-Type", media)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != 415 && rec.Code != 403 {
			t.Fatal(rec.Code)
		}
	}
}
