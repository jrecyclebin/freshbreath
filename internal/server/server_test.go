package server

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	_ "github.com/mattn/go-sqlite3"

	"poggers.institute/freshbreath/internal/db"
	"poggers.institute/freshbreath/internal/sshkit"
	"poggers.institute/freshbreath/internal/utils"
)

func newTestServer(t *testing.T) *Server {
	t.Helper()
	sqlDB, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { sqlDB.Close() })
	store := db.NewStore(sqlDB)
	if err := store.Migrate(); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	// Tests use a random master key per run; nothing persists.
	localKey := make([]byte, 32)
	if _, err := rand.Read(localKey); err != nil {
		t.Fatalf("rand: %v", err)
	}
	baseDir, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("path issue: %v", err)
	}
	agentMgr := sshkit.NewAgentManager()
	srv := &Server{
		config: Config{
			Dir:           baseDir,
			DataDir:       baseDir,
			PublicBaseURL: "http://localhost:9009",
		},
		store:          store,
		pending:        make(map[string]*pendingAuth),
		httpClient:     &http.Client{},
		oidcProviders:  make(map[string]*oidc.Provider),
		hostedRoutes:   make(map[string]hostedApp),
		actTickets:     actTickets{tix: make(map[string]actTicketPayload)},
		lastSeenAt:     make(map[int64]time.Time),
		localKey:       localKey,
		agentMgr:       agentMgr,
		gitGw:          sshkit.NewGitGateway(agentMgr, store),
		mcpMounts:      newMCPMountRegistry(),
		mcpAuthPending: &sync.Map{},
	}
	srv.oauthSrv = newOAuthServer(srv)
	srv.SetupRoutes()
	srv.knownHosts["example.com"] = true // httptest's default Host
	return srv
}

// builtinAuth fetches one of the two seeded records (db.AuthSSHKey or
// db.AuthAnonymous).
func builtinAuth(t *testing.T, srv *Server, kind string) *db.AuthRecord {
	t.Helper()
	id, err := srv.store.BuiltinAuthID(kind)
	if err != nil {
		t.Fatalf("builtin %s record: %v", kind, err)
	}
	rec, err := srv.store.GetAuthRecord(id)
	if err != nil {
		t.Fatalf("get builtin %s record: %v", kind, err)
	}
	return rec
}

// newAuthRecord creates an auth record, failing the test on error.
func newAuthRecord(t *testing.T, srv *Server, name, kind string, d db.AuthDescriptor) *db.AuthRecord {
	t.Helper()
	rec, err := srv.store.CreateAuthRecord(name, kind, d)
	if err != nil {
		t.Fatalf("create auth record %q: %v", name, err)
	}
	return rec
}

func testRequest(t *testing.T, srv *Server, method, path string, body io.Reader, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	return rr
}

// setCookies is the Cookie header a browser would send back after rr, plus
// any cookies it already held (extra, in "a=b; c=d" form).
func setCookies(rr *httptest.ResponseRecorder, extra ...string) map[string]string {
	cookies := append([]string{}, extra...)
	for _, c := range rr.Result().Cookies() {
		if c.MaxAge >= 0 {
			cookies = append(cookies, c.Name+"="+c.Value)
		}
	}
	return map[string]string{"Cookie": strings.Join(cookies, "; ")}
}

// openForm loads a credential form leg (/service/ssh-auth or
// /service/apikey-auth) the way a browser would and returns the Cookie
// header that binds a browser flow to it. extra carries cookies the
// browser already holds.
func openForm(t *testing.T, srv *Server, formURL string, extra ...string) map[string]string {
	t.Helper()
	u, err := url.Parse(formURL)
	if err != nil {
		t.Fatalf("form URL %q: %v", formURL, err)
	}
	rr := testRequest(t, srv, "GET", u.RequestURI(), nil, nil)
	if rr.Code != 200 {
		t.Fatalf("open form %s: %d %s", formURL, rr.Code, rr.Body.String())
	}
	return setCookies(rr, extra...)
}

// ── Static routes ──

func TestHandleEnvJS(t *testing.T) {
	srv := newTestServer(t)
	rr := testRequest(t, srv, "GET", "/env.js", nil, nil)
	if rr.Code != 200 {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "__HOMESLICE_CONFIG") {
		t.Errorf("expected __HOMESLICE_CONFIG in body, got: %s", body)
	}
}

func TestHandleIndexRedirect(t *testing.T) {
	srv := newTestServer(t)
	rr := testRequest(t, srv, "GET", "/", nil, nil)
	if rr.Code != 302 {
		t.Fatalf("status = %d, want 302", rr.Code)
	}
	if loc := rr.Header().Get("Location"); loc != "/control" {
		t.Errorf("Location = %q, want /control", loc)
	}
}

func TestHandleSetupJS(t *testing.T) {
	srv := newTestServer(t)
	rr := testRequest(t, srv, "GET", "/frbr.js", nil, nil)
	if rr.Code != 200 {
		t.Fatalf("status = %d, want 200", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Errorf("Content-Type = %q, want javascript", ct)
	}
}

// ── Admin API: Apps ──

func TestCreateAndListApps(t *testing.T) {
	srv := newTestServer(t)

	body := `{"name": "my-app"}`
	rr := testRequest(t, srv, "POST", "/api/apps", strings.NewReader(body), nil)
	if rr.Code != 200 {
		t.Fatalf("create app: status = %d, body = %s", rr.Code, rr.Body.String())
	}

	var created map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &created); err != nil {
		t.Fatalf("unmarshal create response: %v", err)
	}
	if created["nonce"] == "" {
		t.Fatal("expected nonce in create response")
	}

	rr = testRequest(t, srv, "GET", "/api/apps", nil, nil)
	if rr.Code != 200 {
		t.Fatalf("list apps: status = %d", rr.Code)
	}

	var list map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	apps := list["apps"].([]interface{})
	if len(apps) != 1 {
		t.Errorf("len(apps) = %d, want 1", len(apps))
	}
}

func TestCreateAppMissingName(t *testing.T) {
	srv := newTestServer(t)
	rr := testRequest(t, srv, "POST", "/api/apps", strings.NewReader(`{}`), nil)
	if rr.Code != 400 {
		t.Errorf("status = %d, want 400", rr.Code)
	}
}

func TestAppDetail(t *testing.T) {
	srv := newTestServer(t)

	nonce := createApp(t, srv, "detail-test")
	rr := testRequest(t, srv, "GET", "/api/apps/"+nonce, nil, nil)
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}

	var detail map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &detail); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if detail["nonce"] != nonce {
		t.Errorf("nonce = %q, want %q", detail["nonce"], nonce)
	}
}

func TestAppDetailNotFound(t *testing.T) {
	srv := newTestServer(t)
	rr := testRequest(t, srv, "GET", "/api/apps/bogus", nil, nil)
	if rr.Code != 404 {
		t.Errorf("status = %d, want 404", rr.Code)
	}
}

// ── Admin API: Services ──

func TestCreateAndListServices(t *testing.T) {
	srv := newTestServer(t)

	body := `{"name": "slack", "url": "https://slack.example/mcp", "descriptor": {"type": "mcp"}}`
	rr := testRequest(t, srv, "POST", "/api/services", strings.NewReader(body), nil)
	if rr.Code != 200 {
		t.Fatalf("create service: status = %d, body = %s", rr.Code, rr.Body.String())
	}

	var created map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &created)
	if created["id"] == nil {
		t.Fatal("expected id in create response")
	}

	rr = testRequest(t, srv, "GET", "/api/services", nil, nil)
	if rr.Code != 200 {
		t.Fatalf("list services: status = %d", rr.Code)
	}

	var list map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &list)
	services := list["services"].([]interface{})
	if len(services) != 1 {
		t.Errorf("len(services) = %d, want 1", len(services))
	}
}

func TestCreateServiceWithDescriptor(t *testing.T) {
	srv := newTestServer(t)

	// The descriptor keeps only Type/Proxied/DatabaseTarget/DatabaseName —
	// auth fields moved to auth records and no longer round-trip here.
	body := `{"name": "github", "url": "https://api.github.com", "descriptor": {"type": "api", "proxied": true, "database_target": "global", "database_name": "shared"}}`
	rr := testRequest(t, srv, "POST", "/api/services", strings.NewReader(body), nil)
	if rr.Code != 200 {
		t.Fatalf("create service: status = %d, body = %s", rr.Code, rr.Body.String())
	}

	var created map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &created)
	desc := created["descriptor"].(map[string]interface{})
	if desc["type"] != "api" {
		t.Errorf("descriptor.type = %v, want api", desc["type"])
	}
	if desc["proxied"] != true {
		t.Errorf("descriptor.proxied = %v, want true", desc["proxied"])
	}
	if desc["database_target"] != "global" {
		t.Errorf("descriptor.database_target = %v, want global", desc["database_target"])
	}
	if desc["database_name"] != "shared" {
		t.Errorf("descriptor.database_name = %v, want shared", desc["database_name"])
	}
}

func TestCreateServiceMissingURL(t *testing.T) {
	srv := newTestServer(t)
	body := `{"name": "slack", "descriptor": {"type": "mcp"}}`
	rr := testRequest(t, srv, "POST", "/api/services", strings.NewReader(body), nil)
	if rr.Code != 400 {
		t.Errorf("status = %d, want 400", rr.Code)
	}
}

func TestServiceDetail(t *testing.T) {
	srv := newTestServer(t)
	id := registerService(t, srv, "slack", "https://slack.example/mcp", db.ServiceDescriptor{Type: "mcp"})

	rr := testRequest(t, srv, "GET", "/api/services/"+id, nil, nil)
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}

	var detail map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &detail)
	if detail["name"] != "slack" {
		t.Errorf("name = %q, want slack", detail["name"])
	}
}

func TestServiceDetailNotFound(t *testing.T) {
	srv := newTestServer(t)
	rr := testRequest(t, srv, "GET", "/api/services/9999", nil, nil)
	if rr.Code != 404 {
		t.Errorf("status = %d, want 404", rr.Code)
	}
}

// ── Admin API: Service tools ──

func TestServiceToolsTasks(t *testing.T) {
	srv := newTestServer(t)
	srv.config.DataDir = t.TempDir()
	id := registerService(t, srv, "mytasks", "", db.ServiceDescriptor{Type: "tasks"})

	// Missing file returns an empty list for newly-created services.
	rr := testRequest(t, srv, "GET", "/api/services/"+id+"/tools", nil, nil)
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var empty map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &empty)
	if len(empty["tools"].([]interface{})) != 0 {
		t.Errorf("expected empty tools, got %v", empty["tools"])
	}

	// Write a tasks file and verify the endpoint parses it.
	path := filepath.Join(srv.config.DataDir, "tasks", "mytasks.txt")
	if err := os.MkdirAll(filepath.Join(srv.config.DataDir, "tasks"), 0755); err != nil {
		t.Fatalf("mkdir tasks: %v", err)
	}
	if err := os.WriteFile(path, []byte("[greet] Say hello\necho \"Hello, $TASK_NAME and $TASK_HOST\"\n---\n[build] Compile\nmake\n"), 0644); err != nil {
		t.Fatalf("write tasks file: %v", err)
	}
	defer os.Remove(path)

	rr = testRequest(t, srv, "GET", "/api/services/"+id+"/tools", nil, nil)
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var res map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &res)
	tools := res["tools"].([]interface{})
	if len(tools) != 2 {
		t.Fatalf("len(tools) = %d, want 2", len(tools))
	}
	first := tools[0].(map[string]interface{})
	if first["name"] != "greet" || first["description"] != "Say hello" {
		t.Errorf("first tool = %v, want {name:greet description:Say hello}", first)
	}
	// Task args are read out of the script: names only, all strings, none
	// required (scripts don't declare them, the server enforces nothing).
	greetArgs := first["args"].([]interface{})
	if len(greetArgs) != 2 {
		t.Fatalf("greet args = %v, want [host name]", greetArgs)
	}
	for i, want := range []string{"host", "name"} {
		a := greetArgs[i].(map[string]interface{})
		if a["name"] != want || a["type"] != "string" || a["required"] != false {
			t.Errorf("greet arg %d = %v, want name:%s type:string required:false", i, a, want)
		}
	}
	second := tools[1].(map[string]interface{})
	if second["name"] != "build" || second["description"] != "Compile" {
		t.Errorf("second tool = %v, want {name:build description:Compile}", second)
	}
	if args, ok := second["args"]; ok {
		if buildArgs := args.([]interface{}); len(buildArgs) != 0 {
			t.Errorf("build args = %v, want none", buildArgs)
		}
	}
}

func TestServiceToolsVirtual(t *testing.T) {
	srv := newTestServer(t)
	srv.config.DataDir = t.TempDir()
	id := registerService(t, srv, "myvirtual", "", db.ServiceDescriptor{Type: "virtual"})

	path := filepath.Join(srv.config.DataDir, "virtual", "myvirtual.txt")
	if err := os.MkdirAll(filepath.Join(srv.config.DataDir, "virtual"), 0755); err != nil {
		t.Fatalf("mkdir virtual: %v", err)
	}
	content := `[get-user] Fetch a user
GET https://api.example.com/users/$id
---
[list-users] List users
$limit is number?
$status is "active" | "disabled"
GET https://api.example.com/users?limit=$limit&status=$status
`
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatalf("write virtual file: %v", err)
	}
	defer os.Remove(path)

	rr := testRequest(t, srv, "GET", "/api/services/"+id+"/tools", nil, nil)
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var res map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &res)
	tools := res["tools"].([]interface{})
	if len(tools) != 2 {
		t.Fatalf("len(tools) = %d, want 2", len(tools))
	}
	names := []string{}
	for _, t := range tools {
		names = append(names, t.(map[string]interface{})["name"].(string))
	}
	if names[0] != "get-user" || names[1] != "list-users" {
		t.Errorf("tool names = %v, want [get-user list-users]", names)
	}
	// get-user: one inferred param, required (no `?` annotation).
	getArgs := tools[0].(map[string]interface{})["args"].([]interface{})
	if len(getArgs) != 1 {
		t.Fatalf("get-user args = %v, want [id]", getArgs)
	}
	idArg := getArgs[0].(map[string]interface{})
	if idArg["name"] != "id" || idArg["type"] != "string" || idArg["required"] != true {
		t.Errorf("get-user arg = %v, want {name:id type:string required:true}", idArg)
	}
	// list-users: an optional number, a required enum with its values.
	listArgs := tools[1].(map[string]interface{})["args"].([]interface{})
	if len(listArgs) != 2 {
		t.Fatalf("list-users args = %v, want [limit status]", listArgs)
	}
	limit := listArgs[0].(map[string]interface{})
	if limit["name"] != "limit" || limit["type"] != "number" || limit["required"] != false {
		t.Errorf("limit arg = %v, want {name:limit type:number required:false}", limit)
	}
	status := listArgs[1].(map[string]interface{})
	if status["name"] != "status" || status["type"] != "string" || status["required"] != true {
		t.Errorf("status arg = %v, want {name:status type:string required:true}", status)
	}
	vals, _ := status["values"].([]interface{})
	if len(vals) != 2 || vals[0] != "active" || vals[1] != "disabled" {
		t.Errorf("status values = %v, want [active disabled]", vals)
	}
}

func TestServiceToolsUnsupportedType(t *testing.T) {
	srv := newTestServer(t)
	id := registerService(t, srv, "slack", "https://slack.example/mcp", db.ServiceDescriptor{Type: "mcp"})

	rr := testRequest(t, srv, "GET", "/api/services/"+id+"/tools", nil, nil)
	if rr.Code != 400 {
		t.Errorf("status = %d, want 400", rr.Code)
	}
}

// uploadServiceFile builds a multipart request body for a service file upload.
func uploadServiceFile(t *testing.T, srv *Server, serviceID int64, filename string, content []byte) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("create form file: %v", err)
	}
	if _, err := fw.Write(content); err != nil {
		t.Fatalf("write form file: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("close multipart writer: %v", err)
	}
	headers := map[string]string{
		"Content-Type": mw.FormDataContentType(),
	}
	return testRequest(t, srv, "POST", "/api/services/"+strconv.FormatInt(serviceID, 10)+"/files", &body, headers)
}

func TestServiceFilesHTTP(t *testing.T) {
	srv := newTestServer(t)
	srv.config.DataDir = t.TempDir()

	idStr := registerService(t, srv, "deploy", "", db.ServiceDescriptor{Type: "tasks"})
	id, _ := strconv.ParseInt(idStr, 10, 64)
	content := []byte("[build]\nmake all\n")

	// Download before upload is 404.
	rr := testRequest(t, srv, "GET", "/api/services/"+idStr+"/files", nil, nil)
	if rr.Code != 404 {
		t.Fatalf("pre-upload download status = %d, want 404", rr.Code)
	}

	// Upload.
	rr = uploadServiceFile(t, srv, id, "deploy.txt", content)
	if rr.Code != 200 {
		t.Fatalf("upload status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var upRes map[string]string
	if err := json.Unmarshal(rr.Body.Bytes(), &upRes); err != nil {
		t.Fatalf("unmarshal upload response: %v", err)
	}
	if upRes["route"] != "tasks://deploy" {
		t.Errorf("route = %q, want tasks://deploy", upRes["route"])
	}

	// Legacy file exists.
	path := filepath.Join(srv.config.DataDir, "tasks", "deploy.txt")
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read legacy file: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Errorf("legacy file = %q, want %q", got, content)
	}

	// Download returns raw text.
	rr = testRequest(t, srv, "GET", "/api/services/"+idStr+"/files", nil, nil)
	if rr.Code != 200 {
		t.Fatalf("download status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain") {
		t.Errorf("Content-Type = %q, want text/plain", ct)
	}
	cd := rr.Header().Get("Content-Disposition")
	if !strings.Contains(cd, "deploy.txt") {
		t.Errorf("Content-Disposition = %q, want deploy.txt", cd)
	}
	if !bytes.Equal(rr.Body.Bytes(), content) {
		t.Errorf("download body = %q, want %q", rr.Body.Bytes(), content)
	}

	// Delete.
	rr = testRequest(t, srv, "DELETE", "/api/services/"+idStr+"/files", nil, nil)
	if rr.Code != 204 {
		t.Fatalf("delete status = %d, want 204", rr.Code)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("expected legacy file to be removed")
	}
}

func TestServiceFilesHTTPUnsupportedType(t *testing.T) {
	srv := newTestServer(t)
	idStr := registerService(t, srv, "api-svc", "http://example.com", db.ServiceDescriptor{Type: "api"})
	id, _ := strconv.ParseInt(idStr, 10, 64)

	rr := uploadServiceFile(t, srv, id, "x.txt", []byte("x"))
	if rr.Code != 400 {
		t.Errorf("upload status = %d, want 400", rr.Code)
	}
}

func TestServiceFilesHTTPNoZip(t *testing.T) {
	srv := newTestServer(t)
	idStr := registerService(t, srv, "deploy", "", db.ServiceDescriptor{Type: "tasks"})
	id, _ := strconv.ParseInt(idStr, 10, 64)

	rr := uploadServiceFile(t, srv, id, "site.zip", []byte("PK"))
	if rr.Code != 400 {
		t.Errorf("upload status = %d, want 400", rr.Code)
	}
}

// ── Proxy ──

func TestProxyForwardsRequest(t *testing.T) {
	mockService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if auth != "Bearer test-token" {
			t.Errorf("Authorization = %q, want Bearer test-token", auth)
		}
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"method":"tools/list"}` {
			t.Errorf("body = %q, want {\"method\":\"tools/list\"}", string(body))
		}
		w.Header().Set("X-Mock-Header", "yes")
		w.WriteHeader(200)
		w.Write([]byte(`{"tools":[]}`))
	}))
	defer mockService.Close()

	srv := newTestServer(t)
	nonce := createApp(t, srv, "proxy")
	id := registerService(t, srv, "mock", mockService.URL, db.ServiceDescriptor{Type: "mcp"})
	linkServiceToApp(t, srv, nonce, id)

	rr := testRequest(t, srv, "POST", "/service/"+id+"/tools/list",
		strings.NewReader(`{"method":"tools/list"}`),
		map[string]string{
			"X-App-Nonce":   nonce,
			"Accept":        "application/json",
			"Authorization": "Bearer test-token",
		})

	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if rr.Body.String() != `{"tools":[]}` {
		t.Errorf("response body = %q, want {\"tools\":[]}", rr.Body.String())
	}
	if rr.Header().Get("X-Mock-Header") != "yes" {
		t.Error("expected X-Mock-Header to be forwarded")
	}
}

func TestLoginWithMetadataFallback(t *testing.T) {
	srv := newTestServer(t)
	nonce := createApp(t, srv, "fallback-test")
	srv.httpClient = mockHTTPClient(func(req *http.Request) *http.Response {
		switch {
		// Metadata 404 — should fall back to default endpoints
		case strings.HasSuffix(req.URL.Path, "/.well-known/oauth-authorization-server"),
			strings.HasSuffix(req.URL.Path, "/.well-known/openid-configuration"):
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("not found"))}
		case req.URL.Path == "/register":
			return jsonResp(201, map[string]string{"client_id": "fallback-client"})
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("not found"))}
		}
	})

	// No client_id: the record falls back to metadata discovery + DCR, and
	// when even the metadata is missing, to default endpoint paths.
	rec := newAuthRecord(t, srv, "GH Upstream", db.AuthOAuth2,
		db.AuthDescriptor{AuthorizeURL: "https://gh.example/authorize"})
	setAppGate(t, srv, nonce, rec.ID)
	id := registerService(t, srv, "github", "https://gh.example/mcp", db.ServiceDescriptor{Type: "mcp"})
	linkServiceToApp(t, srv, nonce, id)

	rr := testRequest(t, srv, "GET", "/service/login?url=https://gh.example/mcp&state=x", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var body map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &body)
	if body["type"] != "redirect" {
		t.Fatalf("expected redirect type, got %v", body["type"])
	}
	loc := providerURL(t, srv, body["url"].(string))
	if !strings.Contains(loc, "client_id=fallback-client") {
		t.Errorf("redirect missing client_id: %s", loc)
	}
}

func TestProxyMissingNonce(t *testing.T) {
	srv := newTestServer(t)
	rr := testRequest(t, srv, "POST", "/service/1/tools/list", strings.NewReader(`{}`), nil)
	if rr.Code != 401 {
		t.Errorf("status = %d, want 401", rr.Code)
	}
}

// ── Login ──

func TestLoginByServiceURL(t *testing.T) {
	srv := newTestServer(t)
	srv.httpClient = mockHTTPClient(func(req *http.Request) *http.Response {
		switch {
		case strings.HasSuffix(req.URL.Path, "/.well-known/oauth-authorization-server"):
			return jsonResp(200, map[string]interface{}{
				"issuer":                           "https://slack.example",
				"authorization_endpoint":           "https://slack.example/authorize",
				"token_endpoint":                   "https://slack.example/token",
				"registration_endpoint":            "https://slack.example/register",
				"code_challenge_methods_supported": []string{"S256"},
			})
		case req.URL.Path == "/register":
			return jsonResp(201, map[string]string{"client_id": "mock-client"})
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("not found"))}
		}
	})

	nonce := createApp(t, srv, "login-test")
	// No client_id: the gate record discovers metadata and registers a
	// client dynamically — the old upstream-MCP DCR path, now record-shaped.
	rec := newAuthRecord(t, srv, "Slack Upstream", db.AuthOAuth2,
		db.AuthDescriptor{AuthorizeURL: "https://slack.example/authorize"})
	setAppGate(t, srv, nonce, rec.ID)
	id := registerService(t, srv, "slack", "https://slack.example/mcp", db.ServiceDescriptor{Type: "mcp"})
	linkServiceToApp(t, srv, nonce, id)

	rr := testRequest(t, srv, "GET", "/service/login?url=https://slack.example/mcp&state=x", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var body map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &body)
	if body["type"] != "redirect" {
		t.Fatalf("expected redirect type, got %v", body["type"])
	}
	loc := providerURL(t, srv, body["url"].(string))
	if !strings.Contains(loc, "client_id=mock-client") {
		t.Errorf("redirect missing client_id: %s", loc)
	}
}

func TestLoginWithoutURLIsAppGateLogin(t *testing.T) {
	srv := newTestServer(t)
	nonce := createApp(t, srv, "login-test")
	// No url names the app's own gate; an open gate resolves instantly.
	rr := testRequest(t, srv, "GET", "/service/login?state=x", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var body map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &body)
	if body["type"] != "anonymous" {
		t.Errorf("type = %v, want anonymous (open gate, nothing to clear)", body["type"])
	}
	// Missing state is still an error.
	if rr := testRequest(t, srv, "GET", "/service/login", nil,
		map[string]string{"X-App-Nonce": nonce}); rr.Code != 400 {
		t.Errorf("missing state: status = %d, want 400", rr.Code)
	}
}

func TestLoginUnknownServiceURL(t *testing.T) {
	srv := newTestServer(t)
	nonce := createApp(t, srv, "login-test")
	rr := testRequest(t, srv, "GET", "/service/login?url=https://unknown.example/mcp&state=x", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 403 {
		t.Errorf("status = %d, want 403", rr.Code)
	}
}

func TestLoginViaQueryParam(t *testing.T) {
	srv := newTestServer(t)
	nonce := createApp(t, srv, "login-test")
	rec := newAuthRecord(t, srv, "Slack Upstream", db.AuthOAuth2,
		db.AuthDescriptor{AuthorizeURL: "https://slack.example/authorize"})
	setAppGate(t, srv, nonce, rec.ID)
	srv.httpClient = mockHTTPClient(func(req *http.Request) *http.Response {
		switch {
		case strings.HasSuffix(req.URL.Path, "/.well-known/oauth-authorization-server"):
			return jsonResp(200, map[string]interface{}{
				"issuer":                           "https://slack.example",
				"authorization_endpoint":           "https://slack.example/authorize",
				"token_endpoint":                   "https://slack.example/token",
				"registration_endpoint":            "https://slack.example/register",
				"code_challenge_methods_supported": []string{"S256"},
			})
		case req.URL.Path == "/register":
			return jsonResp(201, map[string]string{"client_id": "mock-client"})
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("not found"))}
		}
	})

	id := registerService(t, srv, "slack", "https://slack.example/mcp", db.ServiceDescriptor{Type: "mcp"})
	linkServiceToApp(t, srv, nonce, id)

	// The login flow is a fetch; frbr.js names the app with the header.
	rr := testRequest(t, srv, "GET", "/service/login?url=https://slack.example/mcp&state=x", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var body map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &body)
	if body["type"] != "redirect" {
		t.Fatalf("expected redirect type, got %v", body["type"])
	}
	loc := providerURL(t, srv, body["url"].(string))
	if !strings.Contains(loc, "client_id=mock-client") {
		t.Errorf("redirect missing client_id: %s", loc)
	}
}

// ── Login with pre-registered client_id (API service) ──

func TestLoginWithPreRegisteredClient(t *testing.T) {
	srv := newTestServer(t)
	nonce := createApp(t, srv, "api-test")
	srv.httpClient = mockHTTPClient(func(req *http.Request) *http.Response {
		switch {
		case strings.HasSuffix(req.URL.Path, "/.well-known/oauth-authorization-server"):
			return jsonResp(200, map[string]interface{}{
				"issuer":                           "https://github.com",
				"authorization_endpoint":           "https://github.com/login/oauth/authorize",
				"token_endpoint":                   "https://github.com/login/oauth/access_token",
				"code_challenge_methods_supported": []string{"S256"},
			})
		// Should NOT hit /register — client_id is pre-registered
		case req.URL.Path == "/register":
			return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("should not be called"))}
		default:
			return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("not found"))}
		}
	})

	rec := newAuthRecord(t, srv, "GitHub", db.AuthOAuth2, db.AuthDescriptor{
		AuthorizeURL: "https://github.com/login/oauth/authorize",
		TokenURL:     "https://github.com/login/oauth/access_token",
		ClientID:     "gh-pre-registered-client",
		Provider:     "github",
	})
	setAppGate(t, srv, nonce, rec.ID)
	id := registerService(t, srv, "github", "https://api.github.com", db.ServiceDescriptor{Type: "api"})
	linkServiceToApp(t, srv, nonce, id)

	rr := testRequest(t, srv, "GET", "/service/login?url=https://api.github.com&state=x", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var body map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &body)
	if body["type"] != "redirect" {
		t.Fatalf("expected redirect type, got %v", body["type"])
	}
	loc := providerURL(t, srv, body["url"].(string))
	if !strings.Contains(loc, "client_id=gh-pre-registered-client") {
		t.Errorf("redirect missing client_id: %s", loc)
	}
	// Should NOT have hit the registration endpoint
	if strings.Contains(loc, "/register") {
		t.Error("should not have attempted DCR for pre-registered client")
	}
}

// ── Login with API key auth ──

func TestLoginWithAPIKeyGate(t *testing.T) {
	srv := newTestServer(t)
	nonce := createApp(t, srv, "key-test")
	rec := newAuthRecord(t, srv, "Weather Key", db.AuthAPIKey, db.AuthDescriptor{Key: "s3cret"})
	setAppGate(t, srv, nonce, rec.ID)
	id := registerService(t, srv, "weather", "https://api.weather.com", db.ServiceDescriptor{Type: "api"})
	linkServiceToApp(t, srv, nonce, id)

	rr := testRequest(t, srv, "GET", "/service/login?url=https://api.weather.com&state=x", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &resp)
	// An api_key gate always redirects to the key entry form — the stored
	// key is what the typed key is checked against, never handed out.
	if resp["type"] != "redirect" {
		t.Errorf("type = %v, want redirect", resp["type"])
	}
	url, _ := resp["url"].(string)
	if !strings.Contains(url, "/service/apikey-auth") {
		t.Errorf("url = %q, want apikey-auth URL", url)
	}
}

// apiKeyLoginState starts a browser login for the app and returns the
// pending state the key-entry form posts back with.
func apiKeyLoginState(t *testing.T, srv *Server, nonce string) string {
	t.Helper()
	rr := testRequest(t, srv, "GET", "/service/login?state=corr-1", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 200 {
		t.Fatalf("login: status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var resp map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &resp)
	url, _ := resp["url"].(string)
	i := strings.Index(url, "state=")
	if i < 0 {
		t.Fatalf("no state in redirect URL %q", url)
	}
	return url[i+len("state="):]
}

// The full api_key gate flow for an app that calls a service directly:
// login redirects to the form, the wrong key is refused, the right key
// finishes with a store entry carrying what was typed.
func TestAPIKeyAuthFlow(t *testing.T) {
	srv := newTestServer(t)
	nonce := createApp(t, srv, "key-flow-test")
	rec := newAuthRecord(t, srv, "Weather Key", db.AuthAPIKey, db.AuthDescriptor{Key: "s3cret", Header: "X-Weather-Key"})
	setAppGate(t, srv, nonce, rec.ID)
	// A non-proxied service: the browser needs the key in hand.
	id := registerService(t, srv, "weather", "https://weather.example", db.ServiceDescriptor{Type: "api"})
	linkServiceToApp(t, srv, nonce, id)

	state := apiKeyLoginState(t, srv, nonce)

	// Wrong key → 401, and the state survives for a retry.
	rr := testRequest(t, srv, "POST", "/service/apikey-auth",
		strings.NewReader(`{"state":"`+state+`","api_key":"wrong"}`), openForm(t, srv, "/service/apikey-auth?state="+state))
	if rr.Code != 401 {
		t.Fatalf("wrong key: status = %d, want 401", rr.Code)
	}

	// Right key → the final page hands the typed key back as a store entry.
	rr = testRequest(t, srv, "POST", "/service/apikey-auth",
		strings.NewReader(`{"state":"`+state+`","api_key":"s3cret"}`), openForm(t, srv, "/service/apikey-auth?state="+state))
	if rr.Code != 200 {
		t.Fatalf("right key: status = %d, body = %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, `"key":"s3cret"`) || !strings.Contains(body, `"kind":"api_key"`) {
		t.Errorf("final page missing store entry fields: %s", body)
	}
}

// FRBR-7: an app whose linked services are all proxied never receives the
// key. The login finishes with a standard token entry, and a proxied call
// made with that token gets the stored key injected server-side.
func TestAPIKeyAuthFlowProxiedKeepsKeyServerSide(t *testing.T) {
	var receivedKey string
	mockService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedKey = r.Header.Get("X-Weather-Key")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer mockService.Close()

	srv := newTestServer(t)
	nonce := createApp(t, srv, "key-proxied-test")
	rec := newAuthRecord(t, srv, "Weather Key", db.AuthAPIKey, db.AuthDescriptor{Key: "s3cret", Header: "X-Weather-Key"})
	setAppGate(t, srv, nonce, rec.ID)
	id := registerService(t, srv, "weather", mockService.URL, db.ServiceDescriptor{Type: "api", Proxied: true})
	linkServiceToApp(t, srv, nonce, id)

	state := apiKeyLoginState(t, srv, nonce)
	rr := testRequest(t, srv, "POST", "/service/apikey-auth",
		strings.NewReader(`{"state":"`+state+`","api_key":"s3cret"}`), openForm(t, srv, "/service/apikey-auth?state="+state))
	if rr.Code != 200 {
		t.Fatalf("finish: status = %d, body = %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if strings.Contains(body, "s3cret") {
		t.Fatalf("final page leaks the key: %s", body)
	}
	m := regexp.MustCompile(`"access_token":"([^"]+)"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("final page carries no token entry: %s", body)
	}
	if !strings.Contains(body, `"kind":"api_key"`) {
		t.Errorf("entry should still name the api_key kind: %s", body)
	}

	// The token clears the app gate; the proxy injects the stored key.
	rr = testRequest(t, srv, "GET", "/service/"+id+"/forecast", nil,
		map[string]string{"X-App-Nonce": nonce, "Authorization": "Bearer " + m[1]})
	if rr.Code != 200 {
		t.Fatalf("proxied call: status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if receivedKey != "s3cret" {
		t.Errorf("upstream X-Weather-Key = %q, want the stored key", receivedKey)
	}
	if strings.Contains(rr.Body.String(), "s3cret") {
		t.Errorf("proxy response leaks the key")
	}

	// An app with nothing linked is covered too — no key handoff.
	bare := createApp(t, srv, "key-bare-test")
	setAppGate(t, srv, bare, rec.ID)
	state = apiKeyLoginState(t, srv, bare)
	rr = testRequest(t, srv, "POST", "/service/apikey-auth",
		strings.NewReader(`{"state":"`+state+`","api_key":"s3cret"}`), openForm(t, srv, "/service/apikey-auth?state="+state))
	if rr.Code != 200 || strings.Contains(rr.Body.String(), "s3cret") {
		t.Errorf("bare app: status = %d, leaks key = %v", rr.Code, strings.Contains(rr.Body.String(), "s3cret"))
	}
}

// The auto-login redirect leg: a return path rides the login state through
// the flow, and the finished page — no opener to postMessage to — writes
// the store itself and bounces back to it. The return target is held to
// the same rule as an Origin: a relative path (this origin) or the app's
// registered origin, and nothing else.
func TestLoginReturnPath(t *testing.T) {
	srv := newTestServer(t)
	nonce := createApp(t, srv, "return-test")
	rec := newAuthRecord(t, srv, "Weather Key", db.AuthAPIKey, db.AuthDescriptor{Key: "s3cret"})
	setAppGate(t, srv, nonce, rec.ID)

	// A return aimed at some other origin is refused before anything starts.
	rr := testRequest(t, srv, "GET", "/service/login?state=x&return=https://evil.example", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 400 {
		t.Errorf("evil return: status = %d, want 400 (body %s)", rr.Code, rr.Body.String())
	}

	// A protocol-relative return is the same trick with a hat on.
	rr = testRequest(t, srv, "GET", "/service/login?state=x&return=//evil.example", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 400 {
		t.Errorf("protocol-relative return: status = %d, want 400", rr.Code)
	}

	// A registered-origin return passes for an app that has one.
	if err := srv.store.UpdateApp(nonce, "return-test", "Development", "https://myapp.example", nil, &rec.ID); err != nil {
		t.Fatalf("update app url: %v", err)
	}
	rr = testRequest(t, srv, "GET", "/service/login?state=x&return=https://myapp.example/page", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 200 {
		t.Errorf("registered-origin return: status = %d, want 200", rr.Code)
	}

	// A relative return rides through the api-key flow and comes back.
	rr = testRequest(t, srv, "GET", "/service/login?state=x&return=/return-test/", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 200 {
		t.Fatalf("login: status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var resp map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &resp)
	url, _ := resp["url"].(string)
	i := strings.Index(url, "state=")
	if i < 0 {
		t.Fatalf("no state in redirect URL %q", url)
	}
	state := url[i+len("state="):]

	rr = testRequest(t, srv, "POST", "/service/apikey-auth",
		strings.NewReader(`{"state":"`+state+`","api_key":"s3cret"}`), openForm(t, srv, "/service/apikey-auth?state="+state))
	if rr.Code != 200 {
		t.Fatalf("finish: status = %d, body = %s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	if !strings.Contains(body, `location.replace("/return-test/")`) {
		t.Errorf("final page missing return redirect: %s", body)
	}
	if !strings.Contains(body, `frbr:auth:`) {
		t.Errorf("final page missing store write: %s", body)
	}
}

func TestLoginAppNotAllowed(t *testing.T) {
	srv := newTestServer(t)
	nonce := createApp(t, srv, "no-link-test")
	registerService(t, srv, "weather", "https://api.weather.com", db.ServiceDescriptor{Type: "api"})

	rr := testRequest(t, srv, "GET", "/service/login?url=https://api.weather.com&state=x", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 403 {
		t.Errorf("status = %d, want 403", rr.Code)
	}
}

func TestLoginAdminNonceAllowed(t *testing.T) {
	srv := newTestServer(t)
	srv.adminNonce = utils.GenNonce()

	// Fully-specified oauth2 record: no discovery, no DCR, no network.
	rec := newAuthRecord(t, srv, "Admin IdP", db.AuthOAuth2, db.AuthDescriptor{
		AuthorizeURL: "https://admin.example/authorize",
		TokenURL:     "https://admin.example/token",
		ClientID:     "admin-client",
	})
	srv.store.SetSetting("admin_auth_service", strconv.FormatInt(rec.ID, 10))

	// The control panel's nonce logs in to its own gate (no url).
	rr := testRequest(t, srv, "GET", "/service/login?state=x", nil,
		map[string]string{"X-App-Nonce": srv.adminNonce})
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var body map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &body)
	if body["type"] != "redirect" {
		t.Fatalf("expected redirect type, got %v", body["type"])
	}
	if loc := providerURL(t, srv, body["url"].(string)); !strings.Contains(loc, "client_id=admin-client") {
		t.Errorf("redirect missing client_id: %v", body["url"])
	}
}

func TestProxyInjectsAdminAPIKey(t *testing.T) {
	var receivedAuth string
	mockService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer mockService.Close()

	srv := newTestServer(t)
	nonce := createApp(t, srv, "proxy-key-test")
	rec := newAuthRecord(t, srv, "Weather Key", db.AuthAPIKey, db.AuthDescriptor{Key: "admin-secret-key"})
	id := registerService(t, srv, "weather", mockService.URL, db.ServiceDescriptor{Type: "api"})
	setServiceActsAs(t, srv, id, rec.ID)
	linkServiceToApp(t, srv, nonce, id)

	// Request WITHOUT Authorization header — proxy should inject the key
	rr := testRequest(t, srv, "GET", "/service/"+id+"/forecast", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if receivedAuth != "Bearer admin-secret-key" {
		t.Errorf("Authorization = %q, want Bearer admin-secret-key", receivedAuth)
	}
}

func TestProxyXAPIKeyOverridesStoredKey(t *testing.T) {
	var receivedAuth string
	mockService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedAuth = r.Header.Get("Authorization")
		w.WriteHeader(200)
		w.Write([]byte(`{"ok":true}`))
	}))
	defer mockService.Close()

	srv := newTestServer(t)
	nonce := createApp(t, srv, "proxy-user-key-test")
	rec := newAuthRecord(t, srv, "Weather Key", db.AuthAPIKey, db.AuthDescriptor{Key: "admin-secret-key"})
	id := registerService(t, srv, "weather", mockService.URL, db.ServiceDescriptor{Type: "api"})
	setServiceActsAs(t, srv, id, rec.ID)
	linkServiceToApp(t, srv, nonce, id)

	// X-API-Key overrides the stored key when acts_as is an api_key record.
	rr := testRequest(t, srv, "GET", "/service/"+id+"/forecast", nil,
		map[string]string{
			"X-App-Nonce": nonce,
			"X-API-Key":   "user-own-key",
		})
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	if receivedAuth != "Bearer user-own-key" {
		t.Errorf("Authorization = %q, want Bearer user-own-key (X-API-Key should win)", receivedAuth)
	}
}

func TestProxyXAPIKeyRejectedWithoutKeyRecord(t *testing.T) {
	mockService := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
	}))
	defer mockService.Close()

	srv := newTestServer(t)
	nonce := createApp(t, srv, "proxy-stray-key-test")
	id := registerService(t, srv, "weather", mockService.URL, db.ServiceDescriptor{Type: "api"})
	linkServiceToApp(t, srv, nonce, id)

	// No api_key acts_as record: a stray X-API-Key is a caller error, not
	// silently swallowed like the old door did.
	rr := testRequest(t, srv, "GET", "/service/"+id+"/forecast", nil,
		map[string]string{
			"X-App-Nonce": nonce,
			"X-API-Key":   "user-own-key",
		})
	if rr.Code != 400 {
		t.Fatalf("status = %d, want 400; body = %s", rr.Code, rr.Body.String())
	}
}

// ── CORS ──

func TestCORSWithOrigin(t *testing.T) {
	srv := newTestServer(t)
	// Create an app whose URL matches the cross-origin request.
	rr := testRequest(t, srv, "POST", "/api/apps", strings.NewReader(`{"name": "ext", "url": "https://example.com/app"}`), nil)
	if rr.Code != 200 {
		t.Fatalf("create app: %d %s", rr.Code, rr.Body.String())
	}
	var res map[string]string
	json.Unmarshal(rr.Body.Bytes(), &res)
	rr = testRequest(t, srv, "GET", "/env.js?"+res["nonce"], nil, map[string]string{"Origin": "https://example.com"})
	if rr.Code != 200 {
		t.Fatalf("status = %d", rr.Code)
	}
	acao := rr.Header().Get("Access-Control-Allow-Origin")
	if acao != "https://example.com" {
		t.Errorf("Access-Control-Allow-Origin = %q, want https://example.com", acao)
	}
	if rr.Header().Get("Access-Control-Allow-Credentials") != "true" {
		t.Error("expected Access-Control-Allow-Credentials: true")
	}
}

func TestCORSMissingOrigin(t *testing.T) {
	srv := newTestServer(t)
	rr := testRequest(t, srv, "GET", "/env.js", nil, nil)
	if rr.Code != 200 {
		t.Fatalf("status = %d", rr.Code)
	}
	if rr.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Error("expected no CORS headers when Origin is absent")
	}
}

func TestCORSPreflight(t *testing.T) {
	srv := newTestServer(t)
	// Create an app whose URL matches the cross-origin request.
	rr := testRequest(t, srv, "POST", "/api/apps", strings.NewReader(`{"name": "ext", "url": "https://example.com/app"}`), nil)
	if rr.Code != 200 {
		t.Fatalf("create app: %d %s", rr.Code, rr.Body.String())
	}
	rr = testRequest(t, srv, "OPTIONS", "/api/apps", nil, map[string]string{
		"Origin":                         "https://example.com",
		"Access-Control-Request-Method":  "POST",
		"Access-Control-Request-Headers": "X-App-Nonce, Content-Type",
	})
	if rr.Code != 204 {
		t.Fatalf("status = %d, want 204", rr.Code)
	}
	if rr.Header().Get("Access-Control-Allow-Origin") != "https://example.com" {
		t.Error("expected allowed origin on preflight")
	}
	if !strings.Contains(rr.Header().Get("Access-Control-Allow-Headers"), "X-App-Nonce") {
		t.Errorf("Allow-Headers = %q, expected X-App-Nonce", rr.Header().Get("Access-Control-Allow-Headers"))
	}
	if rr.Header().Get("Access-Control-Allow-Methods") == "" {
		t.Error("expected Allow-Methods on preflight")
	}
}

// ── helpers ──

func createApp(t *testing.T, srv *Server, name string) string {
	t.Helper()
	rr := testRequest(t, srv, "POST", "/api/apps", strings.NewReader(`{"name": "`+name+`"}`), nil)
	if rr.Code != 200 {
		t.Fatalf("create app failed: %d %s", rr.Code, rr.Body.String())
	}
	var res map[string]string
	json.Unmarshal(rr.Body.Bytes(), &res)
	return res["nonce"]
}

func registerService(t *testing.T, srv *Server, name, serviceURL string, descriptor db.ServiceDescriptor) string {
	t.Helper()
	// The proxied key is always explicit, so a false survives the
	// proxied-by-default rule on create and tests read as written.
	desc := map[string]interface{}{}
	if b, err := json.Marshal(descriptor); err == nil {
		json.Unmarshal(b, &desc)
	}
	desc["proxied"] = descriptor.Proxied
	body, _ := json.Marshal(map[string]interface{}{
		"name":       name,
		"url":        serviceURL,
		"descriptor": desc,
	})
	rr := testRequest(t, srv, "POST", "/api/services", bytes.NewReader(body), nil)
	if rr.Code != 200 {
		t.Fatalf("create service failed: %d %s", rr.Code, rr.Body.String())
	}
	var res map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &res)
	idf := res["id"].(float64)
	return formatInt(int64(idf))
}

// setAppGate points an app's protected_by at an auth record.
func setAppGate(t *testing.T, srv *Server, nonce string, recID int64) {
	t.Helper()
	app, err := srv.store.GetApp(nonce)
	if err != nil {
		t.Fatalf("get app: %v", err)
	}
	if err := srv.store.UpdateApp(nonce, app.Name, app.Environment, app.URL, app.OwnerID, &recID); err != nil {
		t.Fatalf("set app gate: %v", err)
	}
}

// setServiceActsAs points a service's acts_as at an auth record.
func setServiceActsAs(t *testing.T, srv *Server, serviceID string, recID int64) {
	t.Helper()
	id, err := strconv.ParseInt(serviceID, 10, 64)
	if err != nil {
		t.Fatalf("parse service ID: %v", err)
	}
	svc, err := srv.store.GetService(id)
	if err != nil {
		t.Fatalf("get service: %v", err)
	}
	if err := srv.store.UpdateService(id, svc.Name, svc.URL, svc.Descriptor, svc.ProtectedBy, &recID); err != nil {
		t.Fatalf("set service acts_as: %v", err)
	}
}

func linkServiceToApp(t *testing.T, srv *Server, appNonce string, serviceID string) {
	t.Helper()
	id, err := strconv.ParseInt(serviceID, 10, 64)
	if err != nil {
		t.Fatalf("parse service ID: %v", err)
	}
	if err := srv.store.SetAppServiceAllowed(appNonce, id, true); err != nil {
		t.Fatalf("link service to app: %v", err)
	}
}

func mockHTTPClient(fn func(req *http.Request) *http.Response) *http.Client {
	return &http.Client{Transport: mockRoundTripper{fn}}
}

type mockRoundTripper struct {
	fn func(req *http.Request) *http.Response
}

func (m mockRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return m.fn(req), nil
}

func jsonResp(code int, body interface{}) *http.Response {
	b, _ := json.Marshal(body)
	return &http.Response{
		StatusCode: code,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(b)),
	}
}

func formatInt(n int64) string {
	var buf [20]byte
	i := 0
	if n == 0 {
		return "0"
	}
	for n > 0 {
		buf[i] = byte('0' + n%10)
		n /= 10
		i++
	}
	for j := 0; j < i/2; j++ {
		buf[j], buf[i-1-j] = buf[i-1-j], buf[j]
	}
	return string(buf[:i])
}

// ── Session Management API Tests ──

// authTokenForUser mints a real Freshbreath identity token for the given
// user by creating a synthetic auth record, wiring it as admin_auth_service,
// and signing a JWT. The caller must have already created the user in s.store.
func authTokenForUser(t *testing.T, srv *Server, email, name, role string) string {
	t.Helper()
	rec := newAuthRecord(t, srv, "test-auth", db.AuthOIDC,
		db.AuthDescriptor{Issuer: "https://test-auth.example", Provider: "test-auth"})
	if err := srv.store.SetSetting("admin_auth_service", strconv.FormatInt(rec.ID, 10)); err != nil {
		t.Fatalf("set admin_auth_service: %v", err)
	}
	user, err := srv.store.GetUserByEmail(email)
	if err != nil {
		t.Fatalf("user %s must exist before minting: %v", email, err)
	}
	token, err := srv.mintFreshbreathToken(subjectForUser(user), email, role, name, rec.ID, rec.ID, nil, nil, true)
	if err != nil {
		t.Fatalf("mint identity token: %v", err)
	}
	return token
}

func TestGetMySessions(t *testing.T) {
	srv := newTestServer(t)
	user, err := srv.store.CreateUser("Session User", "session@example.com", "Member", "Active")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	token := authTokenForUser(t, srv, "session@example.com", "Session User", "Member")
	fam := &db.RefreshFamily{
		ID:          "test-session-id",
		Subject:     subjectForUser(user),
		AuthID:      1,
		DeviceLabel: "Test Device",
		CurrentJTI:  "test-jti",
		CreatedAt:   time.Now(),
		ExpiresAt:   time.Now().Add(24 * time.Hour),
	}
	if err := srv.store.CreateRefreshFamily(fam); err != nil {
		t.Fatalf("create refresh family: %v", err)
	}

	rr := testRequest(t, srv, "GET", "/api/me/sessions", nil, map[string]string{
		"Authorization": "Bearer " + token,
	})
	if rr.Code != 200 {
		t.Fatalf("status = %d, want 200, body = %s", rr.Code, rr.Body.String())
	}

	var resp map[string]interface{}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal response: %v", err)
	}
	sessions := resp["sessions"].([]interface{})
	if len(sessions) < 1 {
		t.Errorf("expected at least 1 session, got %d", len(sessions))
	}
}

func TestRevokeAllSessions(t *testing.T) {
	srv := newTestServer(t)
	user, err := srv.store.CreateUser("Revoke User", "revoke@example.com", "Member", "Active")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	token := authTokenForUser(t, srv, "revoke@example.com", "Revoke User", "Member")
	fam := &db.RefreshFamily{
		ID:          "revoke-session-id",
		Subject:     subjectForUser(user),
		AuthID:      1,
		DeviceLabel: "Test Device",
		CurrentJTI:  "test-jti",
		CreatedAt:   time.Now(),
		ExpiresAt:   time.Now().Add(24 * time.Hour),
	}
	if err := srv.store.CreateRefreshFamily(fam); err != nil {
		t.Fatalf("create refresh family: %v", err)
	}

	rr := testRequest(t, srv, "DELETE", "/api/me/sessions", nil, map[string]string{
		"Authorization": "Bearer " + token,
	})
	if rr.Code != 204 {
		t.Fatalf("status = %d, want 204, body = %s", rr.Code, rr.Body.String())
	}

	got, _, _ := srv.store.GetRefreshFamily("revoke-session-id")
	if !got.Revoked {
		t.Error("expected session to be revoked")
	}
}

func TestRevokeSpecificSession(t *testing.T) {
	srv := newTestServer(t)
	user, err := srv.store.CreateUser("Revoke Single User", "single@example.com", "Member", "Active")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	token := authTokenForUser(t, srv, "single@example.com", "Revoke Single User", "Member")
	fam := &db.RefreshFamily{
		ID:          "single-session-id",
		Subject:     subjectForUser(user),
		AuthID:      1,
		DeviceLabel: "Test Device",
		CurrentJTI:  "test-jti",
		CreatedAt:   time.Now(),
		ExpiresAt:   time.Now().Add(24 * time.Hour),
	}
	if err := srv.store.CreateRefreshFamily(fam); err != nil {
		t.Fatalf("create refresh family: %v", err)
	}

	rr := testRequest(t, srv, "DELETE", "/api/me/sessions/single-session-id", nil, map[string]string{
		"Authorization": "Bearer " + token,
	})
	if rr.Code != 204 {
		t.Fatalf("status = %d, want 204, body = %s", rr.Code, rr.Body.String())
	}

	got, _, _ := srv.store.GetRefreshFamily("single-session-id")
	if !got.Revoked {
		t.Error("expected session to be revoked")
	}
}

func TestRevokeSessionNotFound(t *testing.T) {
	srv := newTestServer(t)
	_, err := srv.store.CreateUser("Not Found User", "notfound@example.com", "Member", "Active")
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
	token := authTokenForUser(t, srv, "notfound@example.com", "Not Found User", "Member")

	rr := testRequest(t, srv, "DELETE", "/api/me/sessions/nonexistent-id", nil, map[string]string{
		"Authorization": "Bearer " + token,
	})
	if rr.Code != 404 {
		t.Fatalf("status = %d, want 404, body = %s", rr.Code, rr.Body.String())
	}
}

// ── Login resolution (resolve=1) ──
//
// The browser cannot know which stored credential to present until it knows
// the door's gate, so resolve=1 answers that as a pure query: no pending
// state, no flow, just the bill.

func TestLoginResolveListsLegs(t *testing.T) {
	srv := newTestServer(t)
	nonce := createApp(t, srv, "resolve-legs")
	gate := newAuthRecord(t, srv, "Staff", db.AuthOAuth2,
		db.AuthDescriptor{AuthorizeURL: "https://gh.example/authorize", TokenURL: "https://gh.example/token", ClientID: "c", Provider: "github"})
	setAppGate(t, srv, nonce, gate.ID)
	out := newAuthRecord(t, srv, "Jira", db.AuthOAuth2,
		db.AuthDescriptor{AuthorizeURL: "https://jira.example/authorize", TokenURL: "https://jira.example/token", ClientID: "j", Provider: "jira"})
	id := registerService(t, srv, "tickets", "https://jira.example/mcp",
		db.ServiceDescriptor{Type: "api", Proxied: true})
	setServiceActsAs(t, srv, id, out.ID)
	linkServiceToApp(t, srv, nonce, id)

	rr := testRequest(t, srv, "GET", "/service/login?url=https://jira.example/mcp&resolve=1", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Type string `json:"type"`
		Legs []struct {
			AuthID   int64  `json:"auth_id"`
			Kind     string `json:"kind"`
			Provider string `json:"provider"`
			Name     string `json:"name"`
		} `json:"legs"`
		Service struct {
			ID      int64  `json:"id"`
			URL     string `json:"url"`
			Proxied bool   `json:"proxied"`
		} `json:"service"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Type != "legs" {
		t.Fatalf("type = %q, want legs", resp.Type)
	}
	if len(resp.Legs) != 2 {
		t.Fatalf("legs = %+v, want gate then acts_as", resp.Legs)
	}
	if resp.Legs[0].AuthID != gate.ID || resp.Legs[1].AuthID != out.ID {
		t.Errorf("leg order = %d,%d, want %d,%d (gate first)",
			resp.Legs[0].AuthID, resp.Legs[1].AuthID, gate.ID, out.ID)
	}
	if resp.Legs[1].Provider != "jira" {
		t.Errorf("outbound provider = %q, want jira", resp.Legs[1].Provider)
	}
	if formatInt(resp.Service.ID) != id || !resp.Service.Proxied {
		t.Errorf("service = %+v, want id %s and proxied", resp.Service, id)
	}
}

// resolve=1 needs no state because it starts nothing — and starting nothing
// is the point: a resolve must not leave a pending login behind.
func TestLoginResolveStartsNoFlow(t *testing.T) {
	srv := newTestServer(t)
	nonce := createApp(t, srv, "resolve-clean")
	gate := newAuthRecord(t, srv, "Keys", db.AuthAPIKey, db.AuthDescriptor{Key: "s3cret"})
	setAppGate(t, srv, nonce, gate.ID)

	rr := testRequest(t, srv, "GET", "/service/login?resolve=1", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var resp map[string]interface{}
	json.Unmarshal(rr.Body.Bytes(), &resp)
	if resp["type"] != "legs" {
		t.Fatalf("type = %v, want legs", resp["type"])
	}
	if resp["url"] != nil {
		t.Errorf("resolve returned a flow url %v — it must not begin a leg", resp["url"])
	}
	srv.pendingMu.Lock()
	n := len(srv.pending)
	srv.pendingMu.Unlock()
	if n != 0 {
		t.Errorf("resolve left %d pending logins behind, want 0", n)
	}
}

func TestLoginAnonymousCarriesServiceInfo(t *testing.T) {
	srv := newTestServer(t)
	nonce := createApp(t, srv, "anon-info")
	anonID, err := srv.store.BuiltinAuthID(db.AuthAnonymous)
	if err != nil {
		t.Fatalf("builtin anonymous: %v", err)
	}
	setAppGate(t, srv, nonce, anonID)
	id := registerService(t, srv, "open", "https://open.example/api",
		db.ServiceDescriptor{Type: "api", Proxied: true})
	linkServiceToApp(t, srv, nonce, id)

	rr := testRequest(t, srv, "GET", "/service/login?url=https://open.example/api&state=x", nil,
		map[string]string{"X-App-Nonce": nonce})
	if rr.Code != 200 {
		t.Fatalf("status = %d, body = %s", rr.Code, rr.Body.String())
	}
	var resp struct {
		Type    string `json:"type"`
		Service struct {
			ID      int64 `json:"id"`
			Proxied bool  `json:"proxied"`
		} `json:"service"`
	}
	json.Unmarshal(rr.Body.Bytes(), &resp)
	if resp.Type != "anonymous" {
		t.Fatalf("type = %q, want anonymous", resp.Type)
	}
	// Without this the browser has no service id and cannot build a proxied
	// URL — an anonymous service would resolve to a proxy that can't call.
	if formatInt(resp.Service.ID) != id || !resp.Service.Proxied {
		t.Errorf("service = %+v, want id %s and proxied", resp.Service, id)
	}
}

// TestControlCaching pins the control panel's cache split: vendored files
// (version in the filename) are immutable, everything else revalidates, and
// the per-request scripts are never cached.
func TestControlCaching(t *testing.T) {
	srv := newTestServer(t)
	cases := []struct{ path, want string }{
		{"/control/vendor/react-18.3.1.production.min.js", "public, max-age=31536000, immutable"},
		{"/control/styles.css", "no-cache"},
		{"/control/images/frbr-sm.png", "no-cache"},
		{"/frbr.js", "no-cache"},
		{"/env.js", "no-cache"},
	}
	for _, tc := range cases {
		rr := testRequest(t, srv, "GET", tc.path, nil, nil)
		if rr.Code != 200 {
			t.Errorf("%s: status = %d, want 200", tc.path, rr.Code)
		}
		if cc := rr.Header().Get("Cache-Control"); cc != tc.want {
			t.Errorf("%s: Cache-Control = %q, want %q", tc.path, cc, tc.want)
		}
	}
}

// A service acting as an interactive record needs the caller's credential
// for it. Without one the answer is a 401 invalid_token — the caller's
// cue to log in at the service's door — not a 400 it can't recover from.
func TestProxyMissingActsAsCredentialIs401(t *testing.T) {
	srv := newTestServer(t)
	nonce := createApp(t, srv, "acts-as-missing")
	rec := newAuthRecord(t, srv, "Kantata OX", db.AuthOAuth2, db.AuthDescriptor{
		AuthorizeURL: "https://kantata.example/authorize", TokenURL: "https://kantata.example/token", Provider: "kantata-ox",
	})
	id := registerService(t, srv, "kantata", "https://kantata.example/api", db.ServiceDescriptor{Type: "api"})
	setServiceActsAs(t, srv, id, rec.ID)
	linkServiceToApp(t, srv, nonce, id)

	rr := testRequest(t, srv, "GET", "/service/"+id+"/projects", nil, map[string]string{"X-App-Nonce": nonce})
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body = %s", rr.Code, rr.Body.String())
	}
	if ch := rr.Header().Get("WWW-Authenticate"); !strings.Contains(ch, `error="invalid_token"`) {
		t.Errorf("WWW-Authenticate = %q, want an invalid_token challenge", ch)
	}
}

// The proxy keeps a call under the service's base path, and cookies stay
// on this server's side in both directions.
func TestServiceProxyStaysInsideService(t *testing.T) {
	var gotPath, gotCookie string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotCookie = r.URL.Path, r.Header.Get("Cookie")
		http.SetCookie(w, &http.Cookie{Name: "frbr_gate", Value: "upstream"})
		w.Write([]byte(`{}`))
	}))
	defer upstream.Close()

	srv := newTestServer(t)
	nonce := createApp(t, srv, "proxy-bounds")
	setAppGate(t, srv, nonce, builtinAuth(t, srv, db.AuthAnonymous).ID)
	id := registerService(t, srv, "bounded", upstream.URL+"/v1/allowed", db.ServiceDescriptor{Type: "api", Proxied: true})
	linkServiceToApp(t, srv, nonce, id)
	hdr := map[string]string{"X-App-Nonce": nonce, "Cookie": "frbr_gate=mine"}

	rr := testRequest(t, srv, "GET", "/service/"+id+"/items/1", nil, hdr)
	if rr.Code != 200 || gotPath != "/v1/allowed/items/1" {
		t.Fatalf("inside call: status %d, upstream path %q", rr.Code, gotPath)
	}
	if gotCookie != "" {
		t.Errorf("browser cookies forwarded upstream: %q", gotCookie)
	}
	if rr.Header().Get("Set-Cookie") != "" {
		t.Errorf("upstream Set-Cookie passed through: %q", rr.Header().Get("Set-Cookie"))
	}

	for _, p := range []string{"..%2F..%2Fsecret", "%2e%2e/%2e%2e/secret", "a/..%2F..%2F..%2Fsecret"} {
		gotPath = ""
		rr := testRequest(t, srv, "GET", "/service/"+id+"/"+p, nil, hdr)
		if rr.Code != 400 || gotPath != "" {
			t.Errorf("%s: status %d, upstream saw %q; want 400 and no upstream call", p, rr.Code, gotPath)
		}
	}
}

// F10 (audit 202610): no request could be too slow or too big. The server
// now bounds header reads and idle connections, and every body has a cap
// by route: small for OAuth, roomy for JSON, upload-sized for routes that
// carry files or proxy them.
func TestHTTPServerTimeouts(t *testing.T) {
	srv := newTestServer(t)
	hs := srv.httpServer()
	if hs.Handler != srv || hs.ReadHeaderTimeout <= 0 || hs.IdleTimeout <= 0 {
		t.Errorf("server = handler %v, read-header %v, idle %v", hs.Handler == srv, hs.ReadHeaderTimeout, hs.IdleTimeout)
	}
	// A ReadTimeout would cancel streaming responses (MCP, SSE) once it
	// passed, so it stays off; bodies are bounded by size instead.
	if hs.ReadTimeout != 0 || hs.WriteTimeout != 0 {
		t.Errorf("read %v write %v, want 0 for streams", hs.ReadTimeout, hs.WriteTimeout)
	}
}

func TestRequestBodyLimits(t *testing.T) {
	for path, want := range map[string]int64{
		"/oauth/register":       oauthBodyMaxBytes,
		"/oauth/token/3":        oauthBodyMaxBytes,
		"/api/users":            jsonBodyMaxBytes,
		"/service/ssh-auth":     jsonBodyMaxBytes,
		"/service/login":        jsonBodyMaxBytes,
		"/api/apps/abc/upload":  uploadMaxBytes,
		"/api/services/4/files": uploadMaxBytes,
		"/api/sync/files/a.txt": uploadMaxBytes,
		"/service/call/deploy":  uploadMaxBytes,
		"/service/7/v1/things":  uploadMaxBytes,
		"/mcp":                  uploadMaxBytes,
		"/mcp/tix":              uploadMaxBytes,
	} {
		if got := requestBodyLimit(path); got != want {
			t.Errorf("%s: limit %d, want %d", path, got, want)
		}
	}

	srv := newTestServer(t)
	// A declared length over the cap is refused before any handler runs.
	req := httptest.NewRequest("POST", "/oauth/register", strings.NewReader("{}"))
	req.ContentLength = oauthBodyMaxBytes + 1
	rr := httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("declared oversize: status %d, want 413", rr.Code)
	}
	// An undeclared (chunked) one is cut off mid-read.
	big := `{"redirect_uris":["https://x.example/cb"],"client_name":"` + strings.Repeat("a", oauthBodyMaxBytes) + `"}`
	req = httptest.NewRequest("POST", "/oauth/register", strings.NewReader(big))
	req.ContentLength = -1
	rr = httptest.NewRecorder()
	srv.ServeHTTP(rr, req)
	if rr.Code < 400 {
		t.Errorf("chunked oversize: status %d, want refused", rr.Code)
	}
}

// F15 (audit 202610): hardening. HSTS goes out over HTTPS to a real host
// name — never to localhost or an IP, where pinning HTTPS would break
// every other local server on that name.
func TestHSTSOnlyForHTTPSHostNames(t *testing.T) {
	srv := newTestServer(t)
	srv.knownHosts["frbr.example"] = true
	for _, c := range []struct {
		host string
		tls  bool
		want bool
	}{
		{"frbr.example", true, true},
		{"frbr.example", false, false},
		{"localhost:9009", true, false},
		{"127.0.0.1:9009", true, false},
	} {
		req := httptest.NewRequest("GET", "/control/styles.css", nil)
		req.Host = c.host
		if c.tls {
			req.TLS = &tls.ConnectionState{}
		}
		rr := httptest.NewRecorder()
		srv.ServeHTTP(rr, req)
		if got := rr.Header().Get("Strict-Transport-Security") != ""; got != c.want {
			t.Errorf("%s tls=%v: HSTS %v, want %v", c.host, c.tls, got, c.want)
		}
	}
}

// The panel's scripts are pinned: the built panel allows its own files and
// exactly its inline scripts (by hash), plus eval for the MCP SDK's schema
// validators. The dev panel compiles JSX in the browser, which needs inline
// script, so it only keeps scripts to this origin.
func TestControlScriptPolicy(t *testing.T) {
	built := `<script>
    theme();
  </script><script type="module" src="/frbr.js"></script><script type="module">
    import x from "/control/x.js";
  </script><script type="module" src="/control/app.compiled.js"></script>`
	policy := controlCSP([]byte(built))
	sum := func(s string) string {
		h := sha256.Sum256([]byte(s))
		return "'sha256-" + base64.StdEncoding.EncodeToString(h[:]) + "'"
	}
	for _, want := range []string{"script-src 'self' 'unsafe-eval' ", sum("\n    theme();\n  "), sum("\n    import x from \"/control/x.js\";\n  "), "object-src 'none'", "base-uri 'none'", "frame-ancestors 'none'"} {
		if !strings.Contains(policy, want) {
			t.Errorf("built policy %q lacks %q", policy, want)
		}
	}
	if strings.Contains(policy, "unsafe-inline") {
		t.Errorf("built policy allows inline script: %q", policy)
	}

	dev := controlCSP([]byte(`<script src="/control/vendor/babel-standalone-7.29.12.min.js"></script>`))
	if !strings.Contains(dev, "script-src 'self' 'unsafe-inline' 'unsafe-eval'") || !strings.Contains(dev, "frame-ancestors 'none'") {
		t.Errorf("dev policy = %q", dev)
	}
}

// get_settings checks the caller's role itself, not only by which tools a
// role's MCP server lists.
func TestGetSettingsChecksRole(t *testing.T) {
	srv := newTestServer(t)
	for role, wantErr := range map[string]bool{"Member": true, "Admin": true, "Superuser": false} {
		_, err := srv.coreGetSettings(&db.User{ID: 5, Role: role})
		if (err != nil) != wantErr {
			t.Errorf("%s: err = %v", role, err)
		}
	}
}

// The proxy hands an upstream's redirect back to the caller instead of
// following it: following carried header credentials to wherever the
// upstream pointed, and fetched any address this server can reach. The
// caller's forwarding headers aren't passed on either.
func TestProxyRelaysRedirects(t *testing.T) {
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("proxy followed the redirect (key header %q)", r.Header.Get("X-Upstream-Key"))
	}))
	defer elsewhere.Close()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for _, h := range []string{"X-Forwarded-For", "X-Forwarded-Host", "Forwarded", "X-Real-Ip"} {
			if v := r.Header.Get(h); v != "" {
				t.Errorf("%s forwarded upstream: %q", h, v)
			}
		}
		http.Redirect(w, r, elsewhere.URL+"/loot", http.StatusFound)
	}))
	defer upstream.Close()

	srv := newTestServer(t)
	nonce := createApp(t, srv, "proxy")
	id := registerService(t, srv, "mock", upstream.URL, db.ServiceDescriptor{Type: "api"})
	linkServiceToApp(t, srv, nonce, id)

	rr := testRequest(t, srv, "GET", "/service/"+id+"/anything", nil, map[string]string{
		"X-App-Nonce":      nonce,
		"X-Forwarded-For":  "10.0.0.1",
		"X-Forwarded-Host": "evil.example",
		"Forwarded":        "for=10.0.0.1",
		"X-Real-IP":        "10.0.0.1",
	})
	if rr.Code != http.StatusFound || rr.Header().Get("Location") != elsewhere.URL+"/loot" {
		t.Errorf("want the 302 relayed, got %d Location=%q", rr.Code, rr.Header().Get("Location"))
	}
}
