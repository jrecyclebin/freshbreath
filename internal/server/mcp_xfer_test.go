package server

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"poggers.institute/freshbreath/internal/db"
)

// callCentralTool invokes a tool on the central MCP server via an in-memory
// transport. With no admin auth service configured, the call runs as the
// synthetic Superuser.
func callCentralTool(t *testing.T, srv *Server, name string, args map[string]interface{}) *mcp.CallToolResult {
	t.Helper()
	ctx := context.Background()
	t1, t2 := mcp.NewInMemoryTransports()
	mcps := srv.buildCentralMCPServerForRole("Superuser")
	ss, err := mcps.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	t.Cleanup(func() { ss.Close() })

	c := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0.0.1"}, nil)
	cs, err := c.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	t.Cleanup(func() { cs.Close() })

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool %s: %v", name, err)
	}
	return res
}

// callOneAppFile runs a batch file tool (read_app_files, write_app_files)
// on one file: the per-file keys in args move into files[0], and that
// file's own result comes back as the tool's text, so single-file
// assertions read it directly. A whole-call error comes back untouched.
func callOneAppFile(t *testing.T, srv *Server, name string, args map[string]interface{}) *mcp.CallToolResult {
	t.Helper()
	file := map[string]interface{}{}
	for _, k := range []string{"path", "offset", "limit", "new_text", "old_text", "encoding"} {
		if v, ok := args[k]; ok {
			file[k] = v
			delete(args, k)
		}
	}
	args["files"] = []interface{}{file}
	res := callCentralTool(t, srv, name, args)
	var out struct {
		Files []json.RawMessage `json:"files"`
	}
	if json.Unmarshal([]byte(toolResultText(t, res)), &out) == nil && len(out.Files) == 1 {
		res.Content = []mcp.Content{&mcp.TextContent{Text: string(out.Files[0])}}
	}
	return res
}

func toolResultText(t *testing.T, res *mcp.CallToolResult) string {
	t.Helper()
	if len(res.Content) == 0 {
		return ""
	}
	txt, ok := res.Content[0].(*mcp.TextContent)
	if !ok {
		t.Fatalf("expected text content, got %T", res.Content[0])
	}
	return txt.Text
}

func createAppFile(t *testing.T, srv *Server, nonce, path string, content []byte) {
	t.Helper()
	webDir := filepath.Join(srv.config.DataDir, "apps", nonce, "web")
	fullPath := filepath.Join(webDir, path)
	if err := os.MkdirAll(filepath.Dir(fullPath), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(fullPath, content, 0644); err != nil {
		t.Fatalf("write app file: %v", err)
	}
}

func TestMCPListAppFiles(t *testing.T) {
	srv := newTestServer(t)
	nonce, err := srv.coreCreateApp(&db.User{ID: 1, Role: "Superuser"}, "list-app", "", "", nil, nil)
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	// Empty initially.
	res := callCentralTool(t, srv, "list_app_files", map[string]interface{}{"nonce": nonce})
	if res.IsError {
		t.Fatalf("list_app_files failed: %s", toolResultText(t, res))
	}
	if !strings.Contains(toolResultText(t, res), `"files":[]`) {
		t.Errorf("expected empty files, got %s", toolResultText(t, res))
	}

	createAppFile(t, srv, nonce, "index.html", []byte("<h1>hello</h1>"))
	createAppFile(t, srv, nonce, "styles.css", []byte("body { color: blue; }"))

	res = callCentralTool(t, srv, "list_app_files", map[string]interface{}{"nonce": nonce})
	if res.IsError {
		t.Fatalf("list_app_files failed: %s", toolResultText(t, res))
	}
	var listRes struct {
		Files []appFile `json:"files"`
	}
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &listRes); err != nil {
		t.Fatalf("parse list: %v", err)
	}
	if len(listRes.Files) != 2 {
		t.Errorf("files = %v, want 2", listRes.Files)
	}

	// Search by content.
	res = callCentralTool(t, srv, "list_app_files", map[string]interface{}{"nonce": nonce, "search": "blue"})
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &listRes); err != nil {
		t.Fatalf("parse search: %v", err)
	}
	if len(listRes.Files) != 1 || listRes.Files[0].Path != "styles.css" {
		t.Errorf("search result = %v, want [styles.css]", listRes.Files)
	}
}

func TestMCPSearchAppFiles(t *testing.T) {
	srv := newTestServer(t)
	su := &db.User{ID: 1, Role: "Superuser"}
	one, _ := srv.coreCreateApp(su, "one", "", "", nil, nil)
	two, _ := srv.coreCreateApp(su, "two", "", "", nil, nil)
	createAppFile(t, srv, one, "index.html", []byte("<h1>Hello</h1>\r\n<p>hello again</p>\n"))
	createAppFile(t, srv, one, "logo.png", []byte("hello\x00binary"))
	createAppFile(t, srv, two, "js/app.js", []byte("// nothing\nconsole.log('hello')\n"))

	type result struct {
		Matches   []appFileMatch `json:"matches"`
		Truncated bool           `json:"truncated"`
	}
	search := func(args map[string]interface{}) result {
		t.Helper()
		res := callCentralTool(t, srv, "search_app_files", args)
		if res.IsError {
			t.Fatalf("search_app_files failed: %s", toolResultText(t, res))
		}
		var r result
		if err := json.Unmarshal([]byte(toolResultText(t, res)), &r); err != nil {
			t.Fatalf("parse: %v", err)
		}
		return r
	}

	// One app, case-sensitive: only line 2 matches; the binary file is skipped.
	r := search(map[string]interface{}{"nonce": one, "pattern": "hel+o"})
	if len(r.Matches) != 1 || r.Matches[0].Line != 2 || r.Matches[0].Text != "<p>hello again</p>" || r.Matches[0].Path != "index.html" {
		t.Errorf("matches = %+v, want index.html:2", r.Matches)
	}

	// Case-insensitive picks up line 1 too, without the trailing \r.
	r = search(map[string]interface{}{"nonce": one, "pattern": "hello", "ignore_case": true})
	if len(r.Matches) != 2 || r.Matches[0].Text != "<h1>Hello</h1>" {
		t.Errorf("matches = %+v, want 2 with clean line 1", r.Matches)
	}

	// No nonce searches across every app.
	r = search(map[string]interface{}{"pattern": "hello"})
	if len(r.Matches) != 2 {
		t.Fatalf("matches = %+v, want 2 across apps", r.Matches)
	}
	got := map[string]bool{}
	for _, m := range r.Matches {
		got[m.Nonce+":"+m.Path] = true
	}
	if !got[one+":index.html"] || !got[two+":js/app.js"] {
		t.Errorf("matches = %+v, want hits in both apps", r.Matches)
	}

	// Bad regex is a tool error.
	res := callCentralTool(t, srv, "search_app_files", map[string]interface{}{"pattern": "("})
	if !res.IsError {
		t.Errorf("expected error for invalid pattern")
	}
}

func TestMCPAppDataArea(t *testing.T) {
	srv := newTestServer(t)
	nonce, _ := srv.coreCreateApp(&db.User{ID: 1, Role: "Superuser"}, "data-mcp", "", "", nil, nil)

	call := func(name string, args map[string]interface{}) string {
		t.Helper()
		args["nonce"] = nonce
		res := callCentralTool(t, srv, name, args)
		if res.IsError {
			t.Fatalf("%s failed: %s", name, toolResultText(t, res))
		}
		return toolResultText(t, res)
	}

	call("write_app_files", map[string]interface{}{"area": "data", "files": []interface{}{map[string]interface{}{"path": "notes/a.txt", "new_text": "private note"}}, "transport": "inline"})
	if out := call("read_app_files", map[string]interface{}{"area": "data", "files": []interface{}{"notes/a.txt"}, "transport": "inline"}); !strings.Contains(out, "private note") {
		t.Errorf("read data = %s", out)
	}
	if out := call("list_app_files", map[string]interface{}{"area": "data"}); !strings.Contains(out, "notes/a.txt") {
		t.Errorf("list data = %s", out)
	}
	if out := call("list_app_files", map[string]interface{}{}); strings.Contains(out, "notes/a.txt") {
		t.Errorf("web list leaked data file: %s", out)
	}
	if out := call("search_app_files", map[string]interface{}{"area": "data", "pattern": "private"}); !strings.Contains(out, `"line":1`) {
		t.Errorf("search data = %s", out)
	}
	if out := call("search_app_files", map[string]interface{}{"pattern": "private"}); !strings.Contains(out, `"matches":[]`) {
		t.Errorf("web search leaked data file: %s", out)
	}

	// The http transport URL targets the data route and lands the bytes there.
	res := callOneAppFile(t, srv, "write_app_files", map[string]interface{}{"nonce": nonce, "area": "data", "path": "up.txt", "transport": "http"})
	url, _ := toolResultJSON(t, res)["url"].(string)
	p := actTokenPayloadFromURL(t, srv, url)
	if !strings.HasPrefix(p.Path, "/api/apps/"+nonce+"/data/") {
		t.Fatalf("act path = %q, want the data route", p.Path)
	}
	if rr := dispatchActPathAsAdmin(t, srv, "PUT", p.Path, bytes.NewReader([]byte("uploaded")), "text/plain"); rr.Code != http.StatusNoContent {
		t.Fatalf("act PUT = %d %q", rr.Code, rr.Body.String())
	}
	if data, err := srv.coreReadAppFile(&db.User{ID: 1, Role: "Superuser"}, nonce, "data", "up.txt", 0, 0); err != nil || string(data) != "uploaded" {
		t.Fatalf("data/up.txt = %q, %v", data, err)
	}

	call("delete_app_file", map[string]interface{}{"area": "data", "path": "notes/a.txt"})
	if out := call("list_app_files", map[string]interface{}{"area": "data"}); strings.Contains(out, "notes/a.txt") {
		t.Errorf("file still listed after delete: %s", out)
	}

	res = callCentralTool(t, srv, "list_app_files", map[string]interface{}{"nonce": nonce, "area": "secret"})
	if !res.IsError {
		t.Errorf("expected error for unknown area")
	}
}

func TestSearchAppFilesScopesMembers(t *testing.T) {
	srv := newTestServer(t)
	admin := &db.User{ID: 1, Role: "Admin"}
	mine, _ := srv.coreCreateApp(admin, "mine", "", "", nil, nil)
	theirs, _ := srv.coreCreateApp(admin, "theirs", "", "", nil, nil)
	member, err := srv.coreCreateUser(admin, "member", "member@x", "Member", "Active")
	if err != nil {
		t.Fatalf("create member: %v", err)
	}
	if err := srv.coreSetAppMembers(admin, mine, []int64{member.ID}); err != nil {
		t.Fatalf("set members: %v", err)
	}
	createAppFile(t, srv, mine, "a.txt", []byte("secret"))
	createAppFile(t, srv, theirs, "b.txt", []byte("secret"))

	matches, _, err := srv.coreSearchAppFiles(member, "", "", "", "secret", false)
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(matches) != 1 || matches[0].Nonce != mine {
		t.Errorf("matches = %+v, want only the member's app", matches)
	}
	if _, _, err := srv.coreSearchAppFiles(member, theirs, "", "", "secret", false); err == nil {
		t.Errorf("expected forbidden searching a non-member app")
	}
}

func TestSearchAppFilesLimits(t *testing.T) {
	srv := newTestServer(t)
	su := &db.User{ID: 1, Role: "Superuser"}
	nonce, _ := srv.coreCreateApp(su, "big", "", "", nil, nil)
	createAppFile(t, srv, nonce, "many.txt", []byte(strings.Repeat("x\n", searchMaxMatches+10)))
	createAppFile(t, srv, nonce, "min.js", []byte(strings.Repeat("a", 1000)+"NEEDLE"+strings.Repeat("b", 1000)))

	matches, truncated, err := srv.coreSearchAppFiles(su, nonce, "", "", "^x$", false)
	if err != nil || !truncated || len(matches) != searchMaxMatches {
		t.Errorf("got %d matches, truncated=%v, err=%v; want %d, true", len(matches), truncated, err, searchMaxMatches)
	}

	matches, _, _ = srv.coreSearchAppFiles(su, nonce, "", "", "NEEDLE", false)
	if len(matches) != 1 || !strings.Contains(matches[0].Text, "NEEDLE") || len(matches[0].Text) > searchMaxLineText+2*len("…") {
		t.Errorf("clipped line = %+v, want a short window around NEEDLE", matches)
	}
}

func TestMCPReadAppFile(t *testing.T) {
	srv := newTestServer(t)
	nonce, err := srv.coreCreateApp(&db.User{ID: 1, Role: "Superuser"}, "read-app", "", "", nil, nil)
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	createAppFile(t, srv, nonce, "index.html", []byte("<h1>hello world</h1>"))

	res := callOneAppFile(t, srv, "read_app_files", map[string]interface{}{
		"transport": "inline",
		"nonce":     nonce,
		"path":      "index.html",
	})
	if res.IsError {
		t.Fatalf("read_app_files failed: %s", toolResultText(t, res))
	}
	var readRes struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &readRes); err != nil {
		t.Fatalf("parse read: %v", err)
	}
	if readRes.Content != "<h1>hello world</h1>" {
		t.Errorf("content = %q, want <h1>hello world</h1>", readRes.Content)
	}

	// Chunk read.
	res = callOneAppFile(t, srv, "read_app_files", map[string]interface{}{
		"transport": "inline",
		"nonce":     nonce,
		"path":      "index.html",
		"offset":    4,
		"limit":     5,
	})
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &readRes); err != nil {
		t.Fatalf("parse chunk: %v", err)
	}
	if readRes.Content != "hello" {
		t.Errorf("chunk = %q, want hello", readRes.Content)
	}
}

func TestMCPReadAppFileBinary(t *testing.T) {
	srv := newTestServer(t)
	nonce, err := srv.coreCreateApp(&db.User{ID: 1, Role: "Superuser"}, "read-bin", "", "", nil, nil)
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	createAppFile(t, srv, nonce, "data.bin", []byte{0xff, 0xfe, 0xfd})

	res := callOneAppFile(t, srv, "read_app_files", map[string]interface{}{
		"transport": "inline",
		"nonce":     nonce,
		"path":      "data.bin",
	})
	if res.IsError {
		t.Fatalf("read_app_files failed: %s", toolResultText(t, res))
	}
	var readRes struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &readRes); err != nil {
		t.Fatalf("parse read: %v", err)
	}
	if readRes.Encoding != "base64" {
		t.Errorf("encoding = %q, want base64", readRes.Encoding)
	}
	want := base64.StdEncoding.EncodeToString([]byte{0xff, 0xfe, 0xfd})
	if readRes.Content != want {
		t.Errorf("content = %q, want %q", readRes.Content, want)
	}
}

func TestMCPWriteAppFileWholeAndPatch(t *testing.T) {
	srv := newTestServer(t)
	nonce, err := srv.coreCreateApp(&db.User{ID: 1, Role: "Superuser"}, "write-app", "", "", nil, nil)
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	// Write whole file.
	res := callOneAppFile(t, srv, "write_app_files", map[string]interface{}{
		"transport": "inline",
		"nonce":     nonce,
		"path":      "index.html",
		"new_text":  "<h1>hello</h1>",
	})
	if res.IsError {
		t.Fatalf("write_app_files failed: %s", toolResultText(t, res))
	}

	// Patch via old_text.
	res = callOneAppFile(t, srv, "write_app_files", map[string]interface{}{
		"transport": "inline",
		"nonce":     nonce,
		"path":      "index.html",
		"new_text":  "goodbye",
		"old_text":  "hello",
	})
	if res.IsError {
		t.Fatalf("write_app_files patch failed: %s", toolResultText(t, res))
	}

	data, err := srv.coreReadAppFile(&db.User{ID: 1, Role: "Superuser"}, nonce, "", "index.html", 0, 0)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(data) != "<h1>goodbye</h1>" {
		t.Errorf("content = %q, want <h1>goodbye</h1>", data)
	}
}

func TestMCPWriteAppFileOldTextNotFound(t *testing.T) {
	srv := newTestServer(t)
	nonce, err := srv.coreCreateApp(&db.User{ID: 1, Role: "Superuser"}, "write-missing", "", "", nil, nil)
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	createAppFile(t, srv, nonce, "index.html", []byte("abc"))

	res := callOneAppFile(t, srv, "write_app_files", map[string]interface{}{
		"transport": "inline",
		"nonce":     nonce,
		"path":      "index.html",
		"new_text":  "x",
		"old_text":  "notfound",
	})
	if !res.IsError {
		t.Fatal("expected error for missing old_text")
	}
	if !strings.Contains(toolResultText(t, res), "not found") {
		t.Errorf("error = %q, want not found", toolResultText(t, res))
	}
}

func TestMCPWriteAppFileOldTextNotUnique(t *testing.T) {
	srv := newTestServer(t)
	nonce, err := srv.coreCreateApp(&db.User{ID: 1, Role: "Superuser"}, "write-dup", "", "", nil, nil)
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	createAppFile(t, srv, nonce, "index.html", []byte("abc abc"))

	res := callOneAppFile(t, srv, "write_app_files", map[string]interface{}{
		"transport": "inline",
		"nonce":     nonce,
		"path":      "index.html",
		"new_text":  "x",
		"old_text":  "abc",
	})
	if !res.IsError {
		t.Fatal("expected error for non-unique old_text")
	}
	if !strings.Contains(toolResultText(t, res), "not unique") {
		t.Errorf("error = %q, want not unique", toolResultText(t, res))
	}
}

func TestMCPDeleteAppFile(t *testing.T) {
	srv := newTestServer(t)
	nonce, err := srv.coreCreateApp(&db.User{ID: 1, Role: "Superuser"}, "delete-app", "", "", nil, nil)
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	createAppFile(t, srv, nonce, "index.html", []byte("bye"))

	res := callCentralTool(t, srv, "delete_app_file", map[string]interface{}{
		"nonce": nonce,
		"path":  "index.html",
	})
	if res.IsError {
		t.Fatalf("delete_app_file failed: %s", toolResultText(t, res))
	}

	_, err = srv.coreReadAppFile(&db.User{ID: 1, Role: "Superuser"}, nonce, "", "index.html", 0, 0)
	if err == nil {
		t.Fatal("expected file to be deleted")
	}
}

func TestMCPListServiceFiles(t *testing.T) {
	srv := newTestServer(t)
	srv.config.DataDir = t.TempDir()
	admin := &db.User{ID: 1, Role: "Superuser"}
	svc, err := srv.coreCreateService(admin, "deploy", "", db.ServiceDescriptor{Type: "tasks"}, nil, nil)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}

	// Empty initially.
	res := callCentralTool(t, srv, "list_service_files", map[string]interface{}{"name": svc.Name})
	if res.IsError {
		t.Fatalf("list_service_files failed: %s", toolResultText(t, res))
	}
	if !strings.Contains(toolResultText(t, res), `"files":[]`) {
		t.Errorf("expected empty files, got %s", toolResultText(t, res))
	}

	content := []byte("[build]\nmake all\n")
	if err := srv.coreWriteServiceFile(admin, svc.ID, content, ""); err != nil {
		t.Fatalf("write service file: %v", err)
	}

	res = callCentralTool(t, srv, "list_service_files", map[string]interface{}{"name": svc.Name})
	var listRes struct {
		Files []appFile `json:"files"`
	}
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &listRes); err != nil {
		t.Fatalf("parse list: %v", err)
	}
	if len(listRes.Files) != 1 || listRes.Files[0].Path != "deploy.txt" {
		t.Errorf("files = %v, want [deploy.txt]", listRes.Files)
	}

	// Search by content.
	res = callCentralTool(t, srv, "list_service_files", map[string]interface{}{"name": svc.Name, "search": "make all"})
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &listRes); err != nil {
		t.Fatalf("parse search: %v", err)
	}
	if len(listRes.Files) != 1 {
		t.Errorf("search result = %v, want 1 file", listRes.Files)
	}

	res = callCentralTool(t, srv, "list_service_files", map[string]interface{}{"name": svc.Name, "search": "missing"})
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &listRes); err != nil {
		t.Fatalf("parse search missing: %v", err)
	}
	if len(listRes.Files) != 0 {
		t.Errorf("search result = %v, want empty", listRes.Files)
	}
}

func TestMCPReadServiceFile(t *testing.T) {
	srv := newTestServer(t)
	srv.config.DataDir = t.TempDir()
	admin := &db.User{ID: 1, Role: "Superuser"}
	svc, err := srv.coreCreateService(admin, "deploy", "", db.ServiceDescriptor{Type: "tasks"}, nil, nil)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}
	content := []byte("[build]\nmake all\n")
	if err := srv.coreWriteServiceFile(admin, svc.ID, content, ""); err != nil {
		t.Fatalf("write service file: %v", err)
	}

	res := callCentralTool(t, srv, "read_service_file", map[string]interface{}{"transport": "inline", "name": svc.Name})
	if res.IsError {
		t.Fatalf("read_service_file failed: %s", toolResultText(t, res))
	}
	var readRes struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &readRes); err != nil {
		t.Fatalf("parse read: %v", err)
	}
	if readRes.Content != string(content) {
		t.Errorf("content = %q, want %q", readRes.Content, content)
	}

	// Chunk read.
	res = callCentralTool(t, srv, "read_service_file", map[string]interface{}{
		"transport": "inline",
		"name":      svc.Name,
		"offset":    1,
		"limit":     5,
	})
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &readRes); err != nil {
		t.Fatalf("parse chunk: %v", err)
	}
	if readRes.Content != "build" {
		t.Errorf("chunk = %q, want build", readRes.Content)
	}
}

func TestMCPWriteServiceFile(t *testing.T) {
	srv := newTestServer(t)
	srv.config.DataDir = t.TempDir()
	admin := &db.User{ID: 1, Role: "Superuser"}
	svc, err := srv.coreCreateService(admin, "deploy", "", db.ServiceDescriptor{Type: "tasks"}, nil, nil)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}

	res := callCentralTool(t, srv, "write_service_file", map[string]interface{}{
		"transport": "inline",
		"name":      svc.Name,
		"new_text":  "[build]\nmake all\n",
	})
	if res.IsError {
		t.Fatalf("write_service_file failed: %s", toolResultText(t, res))
	}

	res = callCentralTool(t, srv, "write_service_file", map[string]interface{}{
		"transport": "inline",
		"name":      svc.Name,
		"new_text":  "make install",
		"old_text":  "make all",
	})
	if res.IsError {
		t.Fatalf("write_service_file patch failed: %s", toolResultText(t, res))
	}

	data, _, err := srv.coreReadServiceFile(admin, svc.ID, 0, 0)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(data) != "[build]\nmake install\n" {
		t.Errorf("content = %q, want [build]\\nmake install\\n", data)
	}
}

func TestMCPDeleteServiceFile(t *testing.T) {
	srv := newTestServer(t)
	srv.config.DataDir = t.TempDir()
	admin := &db.User{ID: 1, Role: "Superuser"}
	svc, err := srv.coreCreateService(admin, "deploy", "", db.ServiceDescriptor{Type: "tasks"}, nil, nil)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}
	if err := srv.coreWriteServiceFile(admin, svc.ID, []byte("x"), ""); err != nil {
		t.Fatalf("write service file: %v", err)
	}

	res := callCentralTool(t, srv, "delete_service_file", map[string]interface{}{"name": svc.Name})
	if res.IsError {
		t.Fatalf("delete_service_file failed: %s", toolResultText(t, res))
	}

	_, _, err = srv.coreReadServiceFile(admin, svc.ID, 0, 0)
	if err == nil {
		t.Fatal("expected file to be deleted")
	}
}

func TestMCPServiceFileUnsupportedType(t *testing.T) {
	srv := newTestServer(t)
	admin := &db.User{ID: 1, Role: "Superuser"}
	svc, err := srv.coreCreateService(admin, "api-svc", "http://example.com", db.ServiceDescriptor{Type: "api"}, nil, nil)
	if err != nil {
		t.Fatalf("create service: %v", err)
	}

	res := callCentralTool(t, srv, "write_service_file", map[string]interface{}{
		"transport": "inline",
		"name":      svc.Name,
		"new_text":  "x",
	})
	if !res.IsError {
		t.Fatal("expected error for unsupported service type")
	}
	if !strings.Contains(toolResultText(t, res), "does not support file publishing") {
		t.Errorf("error = %q, want unsupported type", toolResultText(t, res))
	}
}

// ── transport:"http" + read threshold escape ──
//
// The four transfer tools take a required `transport` option ("inline" /
// "http"). transport:"http" mints an act-token URL without transferring bytes.
// Reads additionally auto-escape to a URL when the whole-file result exceeds
// mcpInlineMaxBytes (chunked reads always inline). Writes never auto-escape —
// if MCP received the bytes, write them; a client that wants to skip the
// inline bloat uses transport:"http" up front.
//
// callCentralTool runs as the synthetic Superuser, which has no email — so an
// act token it mints can't be re-resolved by handleAct (a test artifact; in
// production mcpUser returns a real emailable user). The tests below verify
// the tool's minted ticket (lookupActTicket) pins the right path+method, then
// re-mint that exact path for a real Admin (Ada) and dispatch via httptest to
// prove the chosen route yields the right bytes.

func toolResultJSON(t *testing.T, res *mcp.CallToolResult) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &m); err != nil {
		t.Fatalf("parse tool result %q: %v", toolResultText(t, res), err)
	}
	return m
}

// actTokenPayloadFromURL looks up the act ticket embedded in a tool-returned
// /api/act/<ticket> URL and returns its payload — proving the tool minted a
// valid ticket (in-memory lookup + expiry + /api/ scope) for the right
// operation.
func actTokenPayloadFromURL(t *testing.T, srv *Server, fullURL string) *actTicketPayload {
	t.Helper()
	tok := strings.TrimPrefix(fullURL, srv.config.PublicBaseURL+"/api/act/")
	p, err := srv.lookupActTicket(tok)
	if err != nil {
		t.Fatalf("lookup tool-minted ticket: %v (url=%s)", err, fullURL)
	}
	return p
}

// ensureActAdmin returns Ada (get-or-create), so dispatchActPathAsAdmin is
// safe to call more than once within a test.
func ensureActAdmin(t *testing.T, srv *Server) *db.User {
	t.Helper()
	if u, err := srv.store.GetUserByEmail("ada@example.com"); err == nil {
		return u
	}
	return createActUser(t, srv)
}

// dispatchActPathAsAdmin re-mints an act token for the exact path the tool
// chose, but for a real Admin (Ada), then dispatches through httptest. The
// synthetic superuser's tokens can't dispatch (no email to re-resolve); this
// proves the tool's chosen route actually serves/accepts bytes.
func dispatchActPathAsAdmin(t *testing.T, srv *Server, method, pathQuery string, body io.Reader, contentType string) *httptest.ResponseRecorder {
	t.Helper()
	ada := ensureActAdmin(t, srv)
	tok, err := srv.mintActToken(ada, method, pathQuery, 5*time.Minute)
	if err != nil {
		t.Fatalf("mint for ada: %v", err)
	}
	headers := map[string]string{}
	if contentType != "" {
		headers["Content-Type"] = contentType
	}
	return testRequest(t, srv, method, "/api/act/"+tok, body, headers)
}

func makeAppWithFile(t *testing.T, srv *Server, name, file string, content []byte) string {
	t.Helper()
	nonce, err := srv.coreCreateApp(&db.User{ID: 1, Role: "Superuser"}, name, "", "", nil, nil)
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	createAppFile(t, srv, nonce, file, content)
	return nonce
}

// ── read_app_files ──

func TestMCPReadAppFileTransportHTTP(t *testing.T) {
	srv := newTestServer(t)
	nonce := makeAppWithFile(t, srv, "xfer-app", "big.txt", bytes.Repeat([]byte("a"), 500))

	res := callOneAppFile(t, srv, "read_app_files", map[string]interface{}{
		"nonce": nonce, "path": "big.txt", "transport": "http",
	})
	m := toolResultJSON(t, res)
	url, _ := m["url"].(string)
	if url == "" || !strings.HasPrefix(url, srv.config.PublicBaseURL+"/api/act/") {
		t.Fatalf("url = %q, want a /api/act/ URL under PublicBaseURL", url)
	}
	if m["method"] != "GET" {
		t.Fatalf("method = %v, want GET", m["method"])
	}
	if m["size"] != float64(500) {
		t.Fatalf("size = %v, want 500", m["size"])
	}
	if ct, _ := m["content_type"].(string); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content_type = %q, want text/plain (sniffed)", ct)
	}
	p := actTokenPayloadFromURL(t, srv, url)
	if p.Method != "GET" || p.Path != "/api/apps/"+nonce+"/web/big.txt" {
		t.Fatalf("payload = %+v, want GET /api/apps/%s/web/big.txt", p, nonce)
	}
	rr := dispatchActPathAsAdmin(t, srv, "GET", p.Path, nil, "")
	if rr.Code != http.StatusOK || rr.Body.String() != strings.Repeat("a", 500) {
		t.Fatalf("dispatch = %d %q, want 500 a's", rr.Code, rr.Body.String())
	}
}

func TestMCPReadAppFileTransportHTTPRejectsChunked(t *testing.T) {
	srv := newTestServer(t)
	nonce := makeAppWithFile(t, srv, "xfer-chunk", "f.txt", []byte("data"))
	res := callOneAppFile(t, srv, "read_app_files", map[string]interface{}{
		"nonce": nonce, "path": "f.txt", "offset": 0, "limit": 10, "transport": "http",
	})
	if !res.IsError {
		t.Fatalf("expected error for transport:http + offset/limit, got: %s", toolResultText(t, res))
	}
}

func TestMCPReadAppFileThresholdEscape(t *testing.T) {
	srv := newTestServer(t)
	body := bytes.Repeat([]byte("Z"), 12000)
	nonce := makeAppWithFile(t, srv, "thresh-app", "big.bin", body)

	res := callOneAppFile(t, srv, "read_app_files", map[string]interface{}{
		"transport": "inline", "nonce": nonce, "path": "big.bin",
	})
	m := toolResultJSON(t, res)
	if _, ok := m["error"]; !ok {
		t.Fatalf("expected error field for threshold escape, got: %v", m)
	}
	url, _ := m["url"].(string)
	if url == "" {
		t.Fatalf("expected url in threshold escape, got: %v", m)
	}
	if m["method"] != "GET" {
		t.Fatalf("method = %v, want GET", m["method"])
	}
	if m["size"] != float64(12000) {
		t.Fatalf("size = %v, want 12000", m["size"])
	}
	if m["max_inline_bytes"] != float64(mcpInlineMaxBytes) {
		t.Fatalf("max_inline_bytes = %v, want %d", m["max_inline_bytes"], mcpInlineMaxBytes)
	}
	p := actTokenPayloadFromURL(t, srv, url)
	rr := dispatchActPathAsAdmin(t, srv, "GET", p.Path, nil, "")
	if rr.Code != http.StatusOK || !bytes.Equal(rr.Body.Bytes(), body) {
		t.Fatalf("dispatch = %d (len %d), want 200 len %d", rr.Code, rr.Body.Len(), len(body))
	}
}

func TestMCPReadAppFileChunkedStaysInline(t *testing.T) {
	srv := newTestServer(t)
	nonce := makeAppWithFile(t, srv, "chunk-app", "big.txt", bytes.Repeat([]byte("Q"), 12000))

	res := callOneAppFile(t, srv, "read_app_files", map[string]interface{}{
		"transport": "inline", "nonce": nonce, "path": "big.txt", "offset": 0, "limit": 100,
	})
	m := toolResultJSON(t, res)
	if _, ok := m["url"]; ok {
		t.Fatalf("chunked read should stay inline, got url: %v", m)
	}
	if content, _ := m["content"].(string); content != strings.Repeat("Q", 100) {
		t.Fatalf("content len = %d, want 100 inline bytes", len(content))
	}
}

func TestMCPReadAppFileSmallStaysInline(t *testing.T) {
	srv := newTestServer(t)
	nonce := makeAppWithFile(t, srv, "small-app", "s.txt", []byte("small"))
	res := callOneAppFile(t, srv, "read_app_files", map[string]interface{}{
		"transport": "inline", "nonce": nonce, "path": "s.txt",
	})
	m := toolResultJSON(t, res)
	if _, ok := m["url"]; ok {
		t.Fatalf("small file should stay inline, got url: %v", m)
	}
	if m["content"] != "small" {
		t.Fatalf("content = %v, want small", m["content"])
	}
}

// ── write_app_files ──

func TestMCPWriteAppFileTransportHTTP(t *testing.T) {
	srv := newTestServer(t)
	nonce, err := srv.coreCreateApp(&db.User{ID: 1, Role: "Superuser"}, "wapp", "", "", nil, nil)
	if err != nil {
		t.Fatalf("create app: %v", err)
	}
	// content is ignored on the http path — the client PUTs the real body later.
	res := callOneAppFile(t, srv, "write_app_files", map[string]interface{}{
		"nonce": nonce, "path": "via-http.txt", "new_text": "ignored", "transport": "http",
	})
	m := toolResultJSON(t, res)
	url, _ := m["url"].(string)
	if url == "" || !strings.HasPrefix(url, srv.config.PublicBaseURL+"/api/act/") {
		t.Fatalf("url = %q", url)
	}
	if m["method"] != "PUT" {
		t.Fatalf("method = %v, want PUT", m["method"])
	}
	p := actTokenPayloadFromURL(t, srv, url)
	if p.Method != "PUT" || !strings.HasPrefix(p.Path, "/api/apps/"+nonce+"/web/") {
		t.Fatalf("payload = %+v, want PUT /api/apps/%s/web/...", p, nonce)
	}
	rr := dispatchActPathAsAdmin(t, srv, "PUT", p.Path, bytes.NewReader([]byte("written over http\n")), "text/plain")
	if rr.Code != http.StatusNoContent {
		t.Fatalf("dispatch = %d %q, want 204", rr.Code, rr.Body.String())
	}
	data, err := srv.coreReadAppFile(&db.User{ID: 1, Role: "Superuser"}, nonce, "", "via-http.txt", 0, 0)
	if err != nil || string(data) != "written over http\n" {
		t.Fatalf("readback = %q err=%v", string(data), err)
	}
}

func TestMCPWriteAppFileTransportHTTPRejectsPatch(t *testing.T) {
	srv := newTestServer(t)
	nonce, _ := srv.coreCreateApp(&db.User{ID: 1, Role: "Superuser"}, "wpapp", "", "", nil, nil)
	res := callOneAppFile(t, srv, "write_app_files", map[string]interface{}{
		"nonce": nonce, "path": "x.txt", "new_text": "new", "old_text": "old", "transport": "http",
	})
	if !res.IsError {
		t.Fatalf("expected error for transport:http + old_text, got: %s", toolResultText(t, res))
	}
}

func TestMCPWriteAppFileLargeNoThreshold(t *testing.T) {
	srv := newTestServer(t)
	nonce, _ := srv.coreCreateApp(&db.User{ID: 1, Role: "Superuser"}, "bigw", "", "", nil, nil)
	big := bytes.Repeat([]byte("M"), 12000)
	res := callOneAppFile(t, srv, "write_app_files", map[string]interface{}{
		"transport": "inline", "nonce": nonce, "path": "big.txt", "new_text": string(big), // default transport
	})
	m := toolResultJSON(t, res)
	if _, ok := m["url"]; ok {
		t.Fatalf("writes never auto-escape, got url: %v", m)
	}
	if m["status"] != "written" {
		t.Fatalf("status = %v, want written (no threshold on writes)", m["status"])
	}
	data, err := srv.coreReadAppFile(&db.User{ID: 1, Role: "Superuser"}, nonce, "", "big.txt", 0, 0)
	if err != nil || !bytes.Equal(data, big) {
		t.Fatalf("readback len = %d err=%v, want %d", len(data), err, len(big))
	}
}

func TestMCPWriteAppFilePatchStaysInline(t *testing.T) {
	srv := newTestServer(t)
	nonce, _ := srv.coreCreateApp(&db.User{ID: 1, Role: "Superuser"}, "patchapp", "", "", nil, nil)
	createAppFile(t, srv, nonce, "p.txt", []byte("hello old world"))
	res := callOneAppFile(t, srv, "write_app_files", map[string]interface{}{
		"transport": "inline", "nonce": nonce, "path": "p.txt", "new_text": "new", "old_text": "old",
	})
	m := toolResultJSON(t, res)
	if m["status"] != "written" {
		t.Fatalf("status = %v, want written", m["status"])
	}
	data, _ := srv.coreReadAppFile(&db.User{ID: 1, Role: "Superuser"}, nonce, "", "p.txt", 0, 0)
	if string(data) != "hello new world" {
		t.Fatalf("patched = %q, want hello new world", string(data))
	}
}

// ── read_service_file / write_service_file (symmetric) ──

func TestMCPReadServiceFileTransportHTTP(t *testing.T) {
	srv := newTestServer(t)
	idStr := registerService(t, srv, "rsvc", "http://rsvc", db.ServiceDescriptor{Type: "virtual"})
	id := parseServiceID(t, idStr)
	content := []byte("task one\ntask two\n")
	if err := srv.coreWriteServiceFile(&db.User{ID: 1, Role: "Superuser"}, id, content, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}
	res := callCentralTool(t, srv, "read_service_file", map[string]interface{}{
		"name": "rsvc", "transport": "http",
	})
	m := toolResultJSON(t, res)
	url, _ := m["url"].(string)
	if url == "" || !strings.HasPrefix(url, srv.config.PublicBaseURL+"/api/act/") {
		t.Fatalf("url = %q", url)
	}
	if m["method"] != "GET" {
		t.Fatalf("method = %v, want GET", m["method"])
	}
	if m["size"] != float64(len(content)) {
		t.Fatalf("size = %v, want %d", m["size"], len(content))
	}
	p := actTokenPayloadFromURL(t, srv, url)
	wantPath := "/api/services/" + idStr + "/files"
	if p.Method != "GET" || p.Path != wantPath {
		t.Fatalf("payload = %+v, want GET %s", p, wantPath)
	}
	rr := dispatchActPathAsAdmin(t, srv, "GET", p.Path, nil, "")
	if rr.Code != http.StatusOK || rr.Body.String() != string(content) {
		t.Fatalf("dispatch = %d %q, want the definition bytes", rr.Code, rr.Body.String())
	}
}

func TestMCPReadServiceFileThresholdEscape(t *testing.T) {
	srv := newTestServer(t)
	idStr := registerService(t, srv, "tsvc", "http://tsvc", db.ServiceDescriptor{Type: "virtual"})
	id := parseServiceID(t, idStr)
	body := bytes.Repeat([]byte("T"), 12000)
	if err := srv.coreWriteServiceFile(&db.User{ID: 1, Role: "Superuser"}, id, body, ""); err != nil {
		t.Fatalf("seed: %v", err)
	}
	res := callCentralTool(t, srv, "read_service_file", map[string]interface{}{
		"transport": "inline", "name": "tsvc", // default transport
	})
	m := toolResultJSON(t, res)
	if _, ok := m["error"]; !ok {
		t.Fatalf("expected threshold escape, got: %v", m)
	}
	url, _ := m["url"].(string)
	if url == "" || m["method"] != "GET" {
		t.Fatalf("expected {error,url,method:GET}, got: %v", m)
	}
	if m["size"] != float64(12000) {
		t.Fatalf("size = %v, want 12000", m["size"])
	}
	p := actTokenPayloadFromURL(t, srv, url)
	rr := dispatchActPathAsAdmin(t, srv, "GET", p.Path, nil, "")
	if rr.Code != http.StatusOK || !bytes.Equal(rr.Body.Bytes(), body) {
		t.Fatalf("dispatch = %d len %d, want 200 len %d", rr.Code, rr.Body.Len(), len(body))
	}
}

func TestMCPReadServiceFileChunkedStaysInline(t *testing.T) {
	srv := newTestServer(t)
	idStr := registerService(t, srv, "csvc", "http://csvc", db.ServiceDescriptor{Type: "virtual"})
	id := parseServiceID(t, idStr)
	if err := srv.coreWriteServiceFile(&db.User{ID: 1, Role: "Superuser"}, id, bytes.Repeat([]byte("T"), 12000), ""); err != nil {
		t.Fatalf("seed: %v", err)
	}
	res := callCentralTool(t, srv, "read_service_file", map[string]interface{}{
		"transport": "inline", "name": "csvc", "offset": 0, "limit": 100,
	})
	m := toolResultJSON(t, res)
	if _, ok := m["url"]; ok {
		t.Fatalf("chunked read should stay inline, got url: %v", m)
	}
	if content, _ := m["content"].(string); len(content) != 100 {
		t.Fatalf("content len = %d, want 100", len(content))
	}
}

func TestMCPWriteServiceFileTransportHTTP(t *testing.T) {
	srv := newTestServer(t)
	idStr := registerService(t, srv, "wsvc", "http://wsvc", db.ServiceDescriptor{Type: "virtual"})
	res := callCentralTool(t, srv, "write_service_file", map[string]interface{}{
		"name": "wsvc", "new_text": "ignored", "transport": "http",
	})
	m := toolResultJSON(t, res)
	url, _ := m["url"].(string)
	if url == "" {
		t.Fatalf("url = %q", url)
	}
	if m["method"] != "PUT" {
		t.Fatalf("method = %v, want PUT", m["method"])
	}
	p := actTokenPayloadFromURL(t, srv, url)
	wantPath := "/api/services/" + idStr + "/files"
	if p.Method != "PUT" || p.Path != wantPath {
		t.Fatalf("payload = %+v, want PUT %s", p, wantPath)
	}
	rr := dispatchActPathAsAdmin(t, srv, "PUT", p.Path, bytes.NewReader([]byte("svc via http\n")), "text/plain")
	if rr.Code != http.StatusNoContent {
		t.Fatalf("dispatch = %d %q, want 204", rr.Code, rr.Body.String())
	}
	id := parseServiceID(t, idStr)
	data, _, err := srv.coreReadServiceFile(&db.User{ID: 1, Role: "Superuser"}, id, 0, 0)
	if err != nil || string(data) != "svc via http\n" {
		t.Fatalf("readback = %q err=%v", string(data), err)
	}
}

func TestMCPWriteServiceFileTransportHTTPRejectsPatch(t *testing.T) {
	srv := newTestServer(t)
	registerService(t, srv, "wpsvc", "http://wpsvc", db.ServiceDescriptor{Type: "virtual"})
	res := callCentralTool(t, srv, "write_service_file", map[string]interface{}{
		"name": "wpsvc", "new_text": "new", "old_text": "old", "transport": "http",
	})
	if !res.IsError {
		t.Fatalf("expected error for transport:http + old_text, got: %s", toolResultText(t, res))
	}
}

func TestMCPWriteServiceFileLargeNoThreshold(t *testing.T) {
	srv := newTestServer(t)
	idStr := registerService(t, srv, "bwsvc", "http://bwsvc", db.ServiceDescriptor{Type: "virtual"})
	id := parseServiceID(t, idStr)
	big := bytes.Repeat([]byte("S"), 12000)
	res := callCentralTool(t, srv, "write_service_file", map[string]interface{}{
		"transport": "inline", "name": "bwsvc", "new_text": string(big), // default transport, no threshold
	})
	m := toolResultJSON(t, res)
	if _, ok := m["url"]; ok {
		t.Fatalf("service writes never auto-escape, got url: %v", m)
	}
	if m["status"] != "written" {
		t.Fatalf("status = %v, want written", m["status"])
	}
	data, _, err := srv.coreReadServiceFile(&db.User{ID: 1, Role: "Superuser"}, id, 0, 0)
	if err != nil || !bytes.Equal(data, big) {
		t.Fatalf("readback len = %d err=%v, want %d", len(data), err, len(big))
	}
}

// ── Folders and batches ──

// list and search narrow to dir; paths stay relative to the area's root.
func TestMCPListAndSearchInFolder(t *testing.T) {
	srv := newTestServer(t)
	nonce := makeAppWithFile(t, srv, "mcp-blog", "blog/2026/jan.md", []byte("needle"))
	createAppFile(t, srv, nonce, "blog/2025/dec.md", []byte("needle"))

	res := callCentralTool(t, srv, "list_app_files", map[string]interface{}{"nonce": nonce, "dir": "/blog/2026/"})
	if out := toolResultText(t, res); res.IsError || !strings.Contains(out, `"blog/2026/jan.md"`) || strings.Contains(out, "2025") {
		t.Errorf("list in folder = %s", out)
	}
	res = callCentralTool(t, srv, "search_app_files", map[string]interface{}{"nonce": nonce, "dir": "blog/2025", "pattern": "needle"})
	if out := toolResultText(t, res); res.IsError || !strings.Contains(out, `"blog/2025/dec.md"`) || strings.Contains(out, "2026") {
		t.Errorf("search in folder = %s", out)
	}
	if res := callCentralTool(t, srv, "list_app_files", map[string]interface{}{"nonce": nonce, "dir": "../.."}); !res.IsError {
		t.Errorf("escaping dir was allowed: %s", toolResultText(t, res))
	}
}

// write_app_files lands every file under dir (text and base64 alike) and
// leaves the folder's other files alone; read_app_files reads them back,
// a bare path string standing in for {path}.
func TestMCPWriteAndReadAppFilesBatch(t *testing.T) {
	srv := newTestServer(t)
	nonce := makeAppWithFile(t, srv, "mcp-batch", "blog/2026/keep.md", []byte("kept"))

	res := callCentralTool(t, srv, "write_app_files", map[string]interface{}{
		"nonce": nonce, "dir": "blog/2026", "transport": "inline",
		"files": []interface{}{
			map[string]interface{}{"path": "jan.md", "new_text": "january"},
			map[string]interface{}{"path": "img/dot.png", "new_text": base64.StdEncoding.EncodeToString([]byte{0x89, 0x50, 0x00}), "encoding": "base64"},
		},
	})
	if res.IsError {
		t.Fatalf("write_app_files: %s", toolResultText(t, res))
	}
	if out := toolResultText(t, res); !strings.Contains(out, `"blog/2026/jan.md"`) || !strings.Contains(out, `"blog/2026/img/dot.png"`) {
		t.Errorf("written paths = %s, want them relative to the area's root", out)
	}
	su := &db.User{ID: 1, Role: "Superuser"}
	if data, _ := srv.coreReadAppFile(su, nonce, "web", "blog/2026/img/dot.png", 0, 0); !bytes.Equal(data, []byte{0x89, 0x50, 0x00}) {
		t.Errorf("base64 file = %v", data)
	}
	if data, _ := srv.coreReadAppFile(su, nonce, "web", "blog/2026/keep.md", 0, 0); string(data) != "kept" {
		t.Errorf("sibling = %q, want it left alone", data)
	}

	res = callCentralTool(t, srv, "read_app_files", map[string]interface{}{
		"nonce": nonce, "transport": "inline",
		"files": []interface{}{"blog/2026/jan.md", map[string]interface{}{"path": "blog/2026/keep.md", "limit": 2}},
	})
	var out struct {
		Files []map[string]interface{} `json:"files"`
	}
	json.Unmarshal([]byte(toolResultText(t, res)), &out)
	if res.IsError || len(out.Files) != 2 || out.Files[0]["content"] != "january" || out.Files[1]["content"] != "ke" {
		t.Errorf("read_app_files = %s", toolResultText(t, res))
	}
}

// One bad file doesn't sink the batch, but the call is flagged an error
// so it can't be mistaken for a clean run. A bad path stops a write
// before anything lands.
func TestMCPAppFilesBatchFailures(t *testing.T) {
	srv := newTestServer(t)
	nonce := makeAppWithFile(t, srv, "mcp-fail", "a.txt", []byte("aaa"))

	res := callCentralTool(t, srv, "read_app_files", map[string]interface{}{
		"nonce": nonce, "transport": "inline", "files": []interface{}{"a.txt", "missing.txt"},
	})
	if out := toolResultText(t, res); !res.IsError || !strings.Contains(out, `"content":"aaa"`) || !strings.Contains(out, "not found") {
		t.Errorf("read with one missing = IsError %v, %s", res.IsError, out)
	}

	res = callCentralTool(t, srv, "write_app_files", map[string]interface{}{
		"nonce": nonce, "transport": "inline",
		"files": []interface{}{
			map[string]interface{}{"path": "b.txt", "new_text": "bbb"},
			map[string]interface{}{"path": "a.txt", "new_text": "x", "old_text": "nope"},
		},
	})
	if out := toolResultText(t, res); !res.IsError || !strings.Contains(out, `"status":"written"`) || !strings.Contains(out, "old_text not found") {
		t.Errorf("write with one bad patch = IsError %v, %s", res.IsError, out)
	}

	res = callCentralTool(t, srv, "write_app_files", map[string]interface{}{
		"nonce": nonce, "transport": "inline",
		"files": []interface{}{
			map[string]interface{}{"path": "c.txt", "new_text": "ccc"},
			map[string]interface{}{"path": "../escape.txt", "new_text": "e"},
		},
	})
	if !res.IsError {
		t.Errorf("escaping path was allowed: %s", toolResultText(t, res))
	}
	if _, err := srv.coreReadAppFile(&db.User{ID: 1, Role: "Superuser"}, nonce, "web", "c.txt", 0, 0); err == nil {
		t.Errorf("c.txt written despite a rejected sibling")
	}
}

// Act-token URLs carry the file path in the URL path, so odd names must
// survive the trip: escaped going in, the same file coming out.
func TestMCPAppFileActPathEscapes(t *testing.T) {
	srv := newTestServer(t)
	name := "notes/my draft #2?.txt"
	nonce := makeAppWithFile(t, srv, "mcp-odd", name, []byte("odd"))
	res := callOneAppFile(t, srv, "read_app_files", map[string]interface{}{"nonce": nonce, "path": name, "transport": "http"})
	url, _ := toolResultJSON(t, res)["url"].(string)
	p := actTokenPayloadFromURL(t, srv, url)
	rr := dispatchActPathAsAdmin(t, srv, "GET", p.Path, nil, "")
	if rr.Code != http.StatusOK || rr.Body.String() != "odd" {
		t.Fatalf("act GET %s = %d %q, want the file", p.Path, rr.Code, rr.Body.String())
	}
}

// The deployed slots are readable through the app file tools (area
// "staging"/"prod"), a write aimed at one is refused, and deploy_app is
// the way in: dev→staging, staging→prod, or staging→dev to restore.
func TestMCPDeployAppAndSlotReads(t *testing.T) {
	srv := newTestServer(t)
	nonce, err := srv.coreCreateApp(&db.User{ID: 1, Role: "Superuser"}, "slot-reads", "", "", nil, nil)
	if err != nil {
		t.Fatalf("create app: %v", err)
	}

	// A file in Development.
	res := callOneAppFile(t, srv, "write_app_files", map[string]interface{}{
		"transport": "inline", "nonce": nonce, "path": "index.html", "new_text": "<h1>dev</h1>",
	})
	if res.IsError {
		t.Fatalf("write_app_files: %s", toolResultText(t, res))
	}

	// A write aimed straight at staging is refused up front.
	res = callOneAppFile(t, srv, "write_app_files", map[string]interface{}{
		"transport": "inline", "nonce": nonce, "area": "staging", "path": "index.html", "new_text": "<h1>oops</h1>",
	})
	if !res.IsError || !strings.Contains(toolResultText(t, res), "read-only") {
		t.Fatalf("write to staging: res=%+v text=%s; want a read-only refusal", res, toolResultText(t, res))
	}

	// Deploy dev → staging over MCP.
	res = callCentralTool(t, srv, "deploy_app", map[string]interface{}{"nonce": nonce, "target": "staging"})
	if res.IsError {
		t.Fatalf("deploy_app: %s", toolResultText(t, res))
	}
	if out := toolResultText(t, res); !strings.Contains(out, `"route"`) || !strings.Contains(out, "@staging") {
		t.Errorf("deploy_app route: %s", out)
	}

	// The deployed file reads back from the staging area.
	res = callOneAppFile(t, srv, "read_app_files", map[string]interface{}{
		"transport": "inline", "nonce": nonce, "area": "staging", "path": "index.html",
	})
	if res.IsError {
		t.Fatalf("read staging: %s", toolResultText(t, res))
	}
	var readRes struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal([]byte(toolResultText(t, res)), &readRes); err != nil {
		t.Fatalf("parse staging read: %v", err)
	}
	if readRes.Content != "<h1>dev</h1>" {
		t.Errorf("staging content = %q, want <h1>dev</h1>", readRes.Content)
	}

	// list_app_files sees the staging slot too.
	res = callCentralTool(t, srv, "list_app_files", map[string]interface{}{"nonce": nonce, "area": "staging"})
	if res.IsError || !strings.Contains(toolResultText(t, res), "index.html") {
		t.Errorf("list staging: res=%+v text=%s", res, toolResultText(t, res))
	}

	// staging → prod, then restore dev from staging.
	for _, args := range []map[string]interface{}{
		{"nonce": nonce, "source": "staging", "target": "prod"},
		{"nonce": nonce, "source": "staging", "target": "dev"},
	} {
		res = callCentralTool(t, srv, "deploy_app", args)
		if res.IsError {
			t.Fatalf("deploy_app %+v: %s", args, toolResultText(t, res))
		}
	}

	// Validation reaches MCP callers intact.
	for _, c := range []struct {
		args map[string]interface{}
		want string
	}{
		{map[string]interface{}{"nonce": nonce, "source": "dev", "target": "dev"}, "onto itself"},
		{map[string]interface{}{"nonce": nonce, "source": "prod", "target": "staging"}, "invalid source"},
	} {
		res = callCentralTool(t, srv, "deploy_app", c.args)
		if !res.IsError || !strings.Contains(toolResultText(t, res), c.want) {
			t.Errorf("deploy_app %+v: res=%+v text=%s; want %q", c.args, res, toolResultText(t, res), c.want)
		}
	}
}
