package formats

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
)

// ── Parser Tests ─────────────────────────────────────────────────────

func TestParseSharepoint(t *testing.T) {
	data, err := os.ReadFile("../../samples/Sharepoint.txt")
	if err != nil {
		t.Fatal(err)
	}

	tools, err := ParseVirtualFile(data)
	if err != nil {
		t.Fatal(err)
	}

	if len(tools) == 0 {
		t.Fatal("expected tools to be parsed")
	}
	if len(tools) != 13 {
		t.Errorf("expected 13 tools, got %d", len(tools))
	}

	// ── [get-site] ───────────────────────────────────────────────────
	ts := findTool(tools, "get-site")
	if ts == nil {
		t.Fatal("get-site tool not found")
	}
	if ts.Description != "Resolve a SharePoint site URL to a site ID." {
		t.Errorf("get-site description = %q", ts.Description)
	}
	if len(ts.Steps) != 1 {
		t.Fatalf("get-site steps = %d, want 1", len(ts.Steps))
	}
	step := ts.Steps[0]

	// Assignments: $site = url($url), then $hostname = $site.host,
	// $pathname = $site.path — url() parses once, the fields traverse.
	if len(step.Pre) != 3 {
		t.Fatalf("get-site pre-statements = %d, want 3", len(step.Pre))
	}
	if step.Pre[0].Assign == nil || *step.Pre[0].Assign != "site" {
		t.Errorf("pre[0] var = %v, want site", step.Pre[0].Assign)
	}
	if step.Pre[0].Expr != "url($url)" {
		t.Errorf("pre[0] expr = %q", step.Pre[0].Expr)
	}
	if step.Pre[1].Assign == nil || *step.Pre[1].Assign != "hostname" {
		t.Errorf("pre[1] var = %v, want hostname", step.Pre[1].Assign)
	}
	if step.Pre[1].Expr != "$site.host" {
		t.Errorf("pre[1] expr = %q", step.Pre[1].Expr)
	}
	if step.Pre[2].Assign == nil || *step.Pre[2].Assign != "pathname" {
		t.Errorf("pre[2] var = %v, want pathname", step.Pre[2].Assign)
	}
	if step.Pre[2].Expr != "$site.path" {
		t.Errorf("pre[2] expr = %q, want $site.path", step.Pre[2].Expr)
	}

	if step.Method != "GET" {
		t.Errorf("get-site method = %q, want GET", step.Method)
	}
	if step.URL != "https://graph.microsoft.com/v1.0/sites/$hostname:$pathname" {
		t.Errorf("get-site URL = %q", step.URL)
	}
	if len(step.Headers) != 1 || step.Headers["Authorization"] != "Bearer $token" {
		t.Errorf("get-site headers = %v", step.Headers)
	}
	if len(step.Responses) != 1 {
		t.Errorf("get-site responses = %d, want 1", len(step.Responses))
	}
	if _, ok := step.Responses[200]; !ok {
		t.Error("get-site missing HTTP 200 response")
	}

	// ── [create-list] — has a JSON body ──────────────────────────────
	cl := findTool(tools, "create-list")
	if cl == nil {
		t.Fatal("create-list tool not found")
	}
	clStep := cl.Steps[0]
	if clStep.Method != "POST" {
		t.Errorf("create-list method = %q, want POST", clStep.Method)
	}
	if clStep.Body == "" {
		t.Error("create-list missing body")
	}
	if clStep.Headers["Content-Type"] != "application/json" {
		t.Errorf("create-list Content-Type = %q", clStep.Headers["Content-Type"])
	}
	if _, ok := clStep.Responses[201]; !ok {
		t.Error("create-list missing HTTP 201 response")
	}

	// ── [get-list-items] — no response shaping (raw response) ────────
	gli := findTool(tools, "get-list-items")
	if gli == nil {
		t.Fatal("get-list-items tool not found")
	}
	gliStep := gli.Steps[0]
	if gliStep.Responses[200] == nil {
		t.Fatal("get-list-items missing HTTP 200")
	}
	if gliStep.Responses[200].Shaping != "" {
		t.Errorf("get-list-items unexpected shaping: %q", gliStep.Responses[200].Shaping)
	}

	// ── [get-list-next] — has assertion ──────────────────────────────
	gln := findTool(tools, "get-list-next")
	if gln == nil {
		t.Fatal("get-list-next tool not found")
	}
	glnStep := gln.Steps[0]
	if len(glnStep.Pre) != 1 || glnStep.Pre[0].Assign != nil {
		t.Fatalf("get-list-next pre-statements = %v, want 1 bare assert", glnStep.Pre)
	}
	expr := glnStep.Pre[0].Expr
	if !strings.Contains(expr, `url($next_link).host == "graph.microsoft.com"`) || !strings.Contains(expr, `"Invalid nextLink"`) {
		t.Errorf("assert expr = %q", expr)
	}

	// ── [delete-list] — DELETE with HTTP 204 ─────────────────────────
	dl := findTool(tools, "delete-list")
	if dl == nil {
		t.Fatal("delete-list tool not found")
	}
	if _, ok := dl.Steps[0].Responses[204]; !ok {
		t.Error("delete-list missing HTTP 204")
	}
}

func TestParseSimpleTool(t *testing.T) {
	input := `[hello] Say hello
GET https://example.com/greet/$name
Authorization: Bearer $token
---
[echo] Echo back
POST https://example.com/echo
Content-Type: application/json
{
  "message": $msg
}

HTTP 200
{
  "reply": .reply
}
`
	tools, err := ParseVirtualFile([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}

	if tools[0].Name != "hello" {
		t.Errorf("tool[0] name = %q", tools[0].Name)
	}
	if tools[0].Steps[0].Method != "GET" {
		t.Errorf("tool[0] method = %q", tools[0].Steps[0].Method)
	}

	if tools[1].Name != "echo" {
		t.Errorf("tool[1] name = %q", tools[1].Name)
	}
	echoStep := tools[1].Steps[0]
	if echoStep.Method != "POST" {
		t.Errorf("echo method = %q", echoStep.Method)
	}
	if echoStep.Body == "" {
		t.Error("echo missing body")
	}
	if echoStep.Responses[200] == nil || echoStep.Responses[200].Shaping == "" {
		t.Error("echo missing response shaping")
	}
}

func TestParseAppOnlyTool(t *testing.T) {
	input := `[send-email] Send one email
POST https://api.example.com/send
Authorization: Bearer $token
Content-Type: application/json
{
  "to": $to
}

HTTP 200
---
[internal-check!] Only the app can call this
GET https://api.example.com/check

HTTP 200
`
	tools, err := ParseVirtualFile([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 {
		t.Fatalf("expected 2 tools, got %d", len(tools))
	}
	if tools[0].AppOnly {
		t.Error("send-email should not be app-only")
	}
	if tools[1].Name != "internal-check" {
		t.Errorf("app-only tool name should be stripped of !: %q", tools[1].Name)
	}
	if !tools[1].AppOnly {
		t.Error("internal-check should be app-only")
	}
}

func TestParseAppOnlyCollision(t *testing.T) {
	input := `[send] One
GET https://example.com/a

HTTP 200
---
[send!] Two
GET https://example.com/b

HTTP 200
`
	_, err := ParseVirtualFile([]byte(input))
	if err == nil {
		t.Fatal("expected [send] and [send!] to collide")
	}
	if !strings.Contains(err.Error(), "duplicate tool name") {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestParseMultiStep(t *testing.T) {
	input := `[fetch-and-update] Fetch then update
$hostname = url($url).host
GET https://api.example.com/data/$id
Authorization: Bearer $token

HTTP 200
$next_url = $['links']['next']
GET $next_url
Authorization: Bearer $token

HTTP 200
`
	tools, err := ParseVirtualFile([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(tools))
	}
	if len(tools[0].Steps) != 2 {
		t.Fatalf("expected 2 steps, got %d", len(tools[0].Steps))
	}
	if tools[0].Steps[0].Method != "GET" {
		t.Errorf("step[0] method = %q", tools[0].Steps[0].Method)
	}
	if tools[0].Steps[1].Method != "GET" {
		t.Errorf("step[1] method = %q", tools[0].Steps[1].Method)
	}
	if len(tools[0].Steps[1].Pre) != 1 || tools[0].Steps[1].Pre[0].Assign == nil || *tools[0].Steps[1].Pre[0].Assign != "next_url" {
		t.Errorf("step[1] pre = %v", tools[0].Steps[1].Pre)
	}
}

func TestParseBadButWorkable(t *testing.T) {
	input := `---
[fetch-and-update] --- Fetch then update
$hostname = unknown($url)
GET https://api.example.com/data/$id
Authorization: Bearer $token

HTTP 200
$next_url = $['links']['next']
GET $next_url
Authorization: Bearer $token

HTTP 200
---
---
[nawwwwww Broken test
# Will need to fix this
ldskjasdjflksda
sddslkfj;;;
`
	tools, err := ParseVirtualFile([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(tools))
	}
	if len(tools[0].Steps) != 2 {
		t.Fatalf("expected 2 steps, got %d", len(tools[0].Steps))
	}
	if tools[0].Steps[0].Method != "GET" {
		t.Errorf("step[0] method = %q", tools[0].Steps[0].Method)
	}
	if tools[0].Steps[1].Method != "GET" {
		t.Errorf("step[1] method = %q", tools[0].Steps[1].Method)
	}
	if len(tools[0].Steps[1].Pre) != 1 || tools[0].Steps[1].Pre[0].Assign == nil || *tools[0].Steps[1].Pre[0].Assign != "next_url" {
		t.Errorf("step[1] pre = %v", tools[0].Steps[1].Pre)
	}
}

func TestParseDollarDollarInURL(t *testing.T) {
	input := `[list-items] List items
GET https://graph.microsoft.com/v1.0/items?$$select=id,name&$$top=10
Authorization: Bearer $token

HTTP 200
`
	tools, err := ParseVirtualFile([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(tools))
	}
	url := tools[0].Steps[0].URL
	if url != "https://graph.microsoft.com/v1.0/items?$$select=id,name&$$top=10" {
		t.Errorf("URL = %q", url)
	}
}

// ── Line Classifier Tests ────────────────────────────────────────────

func TestTryParseAssignment(t *testing.T) {
	ok, name, expr := tryParseAssignment("$hostname = url($url).host")
	if !ok || name != "hostname" || expr != "url($url).host" {
		t.Errorf("got (%v, %q, %q)", ok, name, expr)
	}

	ok, name, expr = tryParseAssignment("$next_link = $['@odata']['nextLink']")
	if !ok || name != "next_link" || expr != "$['@odata']['nextLink']" {
		t.Errorf("got (%v, %q, %q)", ok, name, expr)
	}

	// Not an assignment
	ok, _, _ = tryParseAssignment("GET /foo")
	if ok {
		t.Error("should not parse as assignment")
	}
	ok, _, _ = tryParseAssignment("$invalid-name = value")
	if ok {
		t.Error("hyphens not allowed in variable names")
	}
}

func TestTryParseRequest(t *testing.T) {
	for _, m := range []string{"GET", "POST", "PUT", "PATCH", "DELETE"} {
		ok, method, u := tryParseRequest(m + " https://example.com/api")
		if !ok || method != m || u != "https://example.com/api" {
			t.Errorf("%s: got (%v, %q, %q)", m, ok, method, u)
		}
	}

	ok, _, _ := tryParseRequest("GETS /foo")
	if ok {
		t.Error("GETS should not match")
	}
}

func TestTryParseHTTPStatus(t *testing.T) {
	ok, code := tryParseHTTPStatus("HTTP 200")
	if !ok || code != 200 {
		t.Errorf("got (%v, %d)", ok, code)
	}

	ok, code = tryParseHTTPStatus("HTTP 201 Created")
	if !ok || code != 201 {
		t.Errorf("got (%v, %d)", ok, code)
	}

	ok, _ = tryParseHTTPStatus("HTTPS 200")
	if ok {
		t.Error("HTTPS should not match")
	}
}

func TestParseHeaderLine(t *testing.T) {
	k, v, ok := parseHeaderLine("Authorization: Bearer $token")
	if !ok || k != "Authorization" || v != "Bearer $token" {
		t.Errorf("got (%v, %q, %q)", ok, k, v)
	}

	k, v, ok = parseHeaderLine("Content-Type: application/json")
	if !ok || k != "Content-Type" || v != "application/json" {
		t.Errorf("got (%v, %q, %q)", ok, k, v)
	}

	// Not a header
	_, _, ok = parseHeaderLine("$var = value")
	if ok {
		t.Error("assignment should not parse as header")
	}
	_, _, ok = parseHeaderLine("[not-a-header]")
	if ok {
		t.Error("bracket expression should not parse as header")
	}
}

func TestParseVirtualToolHeader(t *testing.T) {
	// Valid tool headers
	_, _, _, ok := parseVirtualToolHeader("[get-site] Resolve a site")
	if !ok {
		t.Error("expected [get-site] to parse")
	}

	// Invalid: name contains spaces or special chars
	_, _, _, ok = parseVirtualToolHeader(`["item1", "item2"]`)
	if ok {
		t.Error("JSON array should not parse as tool header")
	}

	// Invalid: empty name
	_, _, _, ok = parseVirtualToolHeader("[] Description")
	if ok {
		t.Error("empty name should not parse")
	}
}

// ── Variable Resolution Tests ────────────────────────────────────────

func TestResolveURLSimple(t *testing.T) {
	lookup := map[string]interface{}{"site_id": "abc-123"}
	result, err := resolveTemplate(
		"https://graph.microsoft.com/v1.0/sites/$site_id/lists",
		lookup, ResolveURL, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != "https://graph.microsoft.com/v1.0/sites/abc-123/lists" {
		t.Errorf("result = %q", result)
	}
}

func TestResolveDollarDollar(t *testing.T) {
	result, err := resolveTemplate(
		"https://example.com?$$select=id,name&$$top=10",
		map[string]interface{}{}, ResolveURL, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != "https://example.com?$select=id,name&$top=10" {
		t.Errorf("result = %q", result)
	}
}

func TestResolveDollarDollarWithVars(t *testing.T) {
	lookup := map[string]interface{}{"site_id": "abc"}
	result, err := resolveTemplate(
		"https://graph.microsoft.com/v1.0/sites/$site_id/lists?$$select=id,name",
		lookup, ResolveURL, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != "https://graph.microsoft.com/v1.0/sites/abc/lists?$select=id,name" {
		t.Errorf("result = %q", result)
	}
}

func TestResolveURLQueryEscape(t *testing.T) {
	// Variables in the query string should be escaped.
	lookup := map[string]interface{}{"folder": "My Documents", "site_id": "abc-123"}
	result, err := resolveTemplate(
		"https://graph.microsoft.com/v1.0/sites/$site_id/drive/root/children?path=$folder",
		lookup, ResolveURL, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != "https://graph.microsoft.com/v1.0/sites/abc-123/drive/root/children?path=My+Documents" {
		t.Errorf("result = %q", result)
	}
}

func TestResolveURLQueryEscapeSpecialChars(t *testing.T) {
	// Ampersands, equals, and spaces in query values must be escaped.
	lookup := map[string]interface{}{"q": "hello & goodbye", "site_id": "abc"}
	result, err := resolveTemplate(
		"https://graph.microsoft.com/v1.0/sites/$site_id/search?query=$q",
		lookup, ResolveURL, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != "https://graph.microsoft.com/v1.0/sites/abc/search?query=hello+%26+goodbye" {
		t.Errorf("result = %q", result)
	}
}

func TestResolveURLStructuredValues(t *testing.T) {
	// Big floats stay plain, arrays comma-join (nested arrays and objects
	// as JSON), objects become JSON — never Go's map[...] / [...] / 1e+06.
	lookup := map[string]interface{}{
		"big": float64(1000000),
		"ids": []interface{}{float64(1), "two", []interface{}{float64(3)}, map[string]interface{}{"a": true}},
		"obj": map[string]interface{}{"b": "x y", "a": float64(2.5)},
	}
	result, err := resolveTemplate(
		"https://api.example/items/$big?ids=$ids&f=$obj",
		lookup, ResolveURL, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	want := "https://api.example/items/1000000?ids=" +
		url.QueryEscape(`1,two,[3],{"a":true}`) + "&f=" + url.QueryEscape(`{"a":2.5,"b":"x y"}`)
	if result != want {
		t.Errorf("result = %q\nwant     %q", result, want)
	}
	header, err := resolveTemplate("X-Filter: $obj", lookup, ResolveHeader, nil)
	if err != nil {
		t.Fatal(err)
	}
	if header != `X-Filter: {"a":2.5,"b":"x y"}` {
		t.Errorf("header = %q", header)
	}
}

func TestResolveURLPathEscapeDefault(t *testing.T) {
	// A path value is one segment by default: slashes, question marks,
	// colons and spaces are percent-escaped, so a $var can't walk the
	// path or smuggle a query in. (Variables that carry whole paths opt
	// out with `$name is path` — see the next test.)
	lookup := map[string]interface{}{"file": "reports/2026 q1?x=1", "top": "10"}
	result, err := resolveTemplate(
		"https://api.example/files/$file?$$top=$top",
		lookup, ResolveURL, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != "https://api.example/files/reports%2F2026%20q1%3Fx=1?$top=10" {
		t.Errorf("result = %q", result)
	}
}

func TestResolveURLPathDeclaredWholePathStaysRaw(t *testing.T) {
	// A variable declared `is path` carries whole segments — its slashes
	// are structure — so it substitutes raw even when the URL also has a
	// query string. This is the opt-out; everything else is escaped.
	lookup := map[string]interface{}{"site_id": "contoso.sharepoint.com:/sites/My Site", "top": "10"}
	rawPath := map[string]bool{"site_id": true}
	result, err := resolveTemplate(
		"https://graph.microsoft.com/v1.0/sites/$site_id/lists?$$top=$top",
		lookup, ResolveURL, rawPath,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != "https://graph.microsoft.com/v1.0/sites/contoso.sharepoint.com:/sites/My Site/lists?$top=10" {
		t.Errorf("result = %q", result)
	}
}

func TestResolveURLNoQuery(t *testing.T) {
	// URLs without a query string should still resolve path variables.
	lookup := map[string]interface{}{"site_id": "abc-123"}
	result, err := resolveTemplate(
		"https://graph.microsoft.com/v1.0/sites/$site_id",
		lookup, ResolveURL, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != "https://graph.microsoft.com/v1.0/sites/abc-123" {
		t.Errorf("result = %q", result)
	}
}

func TestResolveHeaderToken(t *testing.T) {
	lookup := map[string]interface{}{"token": "my-secret-token"}
	result, err := resolveTemplate(
		"Bearer $token",
		lookup, ResolveHeader, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != "Bearer my-secret-token" {
		t.Errorf("result = %q", result)
	}
}

func TestResolveUndefinedVariable(t *testing.T) {
	_, err := resolveTemplate("Hello $unknown", map[string]interface{}{}, ResolveURL, nil)
	if err == nil {
		t.Error("expected error for undefined variable")
	}
}

func TestResolveMultipleVarsInURL(t *testing.T) {
	// $pathname carries whole segments (the `is path` opt-out); $hostname
	// is an ordinary value, escaped as a segment (nothing to escape here).
	lookup := map[string]interface{}{
		"hostname": "contoso.sharepoint.com",
		"pathname": "/sites/my-site",
	}
	result, err := resolveTemplate(
		"https://graph.microsoft.com/v1.0/sites/$hostname:$pathname",
		lookup, ResolveURL, map[string]bool{"pathname": true},
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != "https://graph.microsoft.com/v1.0/sites/contoso.sharepoint.com:/sites/my-site" {
		t.Errorf("result = %q", result)
	}

	// Undeclared, the same $pathname is a single segment: its slashes are
	// percent-escaped, not structural.
	result, err = resolveTemplate(
		"https://graph.microsoft.com/v1.0/sites/$hostname:$pathname",
		lookup, ResolveURL, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	if result != "https://graph.microsoft.com/v1.0/sites/contoso.sharepoint.com:%2Fsites%2Fmy-site" {
		t.Errorf("default-escaped result = %q", result)
	}
}

// ── Helpers ──────────────────────────────────────────────────────────

func findTool(tools []VirtualTool, name string) *VirtualTool {
	for i := range tools {
		if tools[i].Name == name {
			return &tools[i]
		}
	}
	return nil
}

// ── Executor tests ───────────────────────────────────────────────────

func TestExecuteVirtualToolBasicGET(t *testing.T) {
	// Spin up a test HTTP server.
	called := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if r.URL.Path != "/api/hello" {
			t.Errorf("path = %q, want /api/hello", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("auth header = %q", r.Header.Get("Authorization"))
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"message": "hello"}`)
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[greet]
GET %s/api/hello
Authorization: Bearer $token
HTTP 200
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}

	result, err := ExecuteVirtualTool(http.DefaultClient, tools, "greet", nil, VirtualAuth{Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !called {
		t.Error("server was never called")
	}
	m, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("result type = %T, want map", result)
	}
	if m["message"] != "hello" {
		t.Errorf("message = %v, want hello", m["message"])
	}
}

func TestExecuteVirtualToolPOSTWithBody(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("method = %q", r.Method)
		}
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), `"name":"Ada"`) {
			t.Errorf("body = %q", body)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"id": 42, "name": "Ada"}`)
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[create]
POST %s/api/items
Content-Type: application/json

{"name": $name}
HTTP 200
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}

	result, err := ExecuteVirtualTool(http.DefaultClient, tools, "create", map[string]interface{}{"name": "Ada"}, VirtualAuth{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := result.(map[string]interface{})
	if m["id"] != float64(42) {
		t.Errorf("id = %v, want 42", m["id"])
	}
}

func TestExecuteVirtualToolShaping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"id": 1, "displayName": "My Site", "webUrl": "https://example.com"}`)
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[get-site]
GET %s/api/site
HTTP 200
{"name": .displayName, "url": .webUrl}
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}

	result, err := ExecuteVirtualTool(http.DefaultClient, tools, "get-site", nil, VirtualAuth{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	m := result.(map[string]interface{})
	if m["name"] != "My Site" {
		t.Errorf("name = %v", m["name"])
	}
	if m["url"] != "https://example.com" {
		t.Errorf("url = %v", m["url"])
	}
}

func TestExecuteVirtualToolUnexpectedStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		fmt.Fprintln(w, `{"error": "boom"}`)
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[oof]
GET %s/api/oops
HTTP 200
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}

	result, err := ExecuteVirtualTool(http.DefaultClient, tools, "oof", nil, VirtualAuth{}, nil)
	var up *ErrUpstreamStatus
	if !errors.As(err, &up) {
		t.Fatalf("expected ErrUpstreamStatus, got %v", err)
	}
	if result != nil {
		t.Fatalf("expected nil result, got %v", result)
	}
	if up.Status != 500 {
		t.Errorf("status = %v, want 500", up.Status)
	}
	if !strings.Contains(up.Error(), "unexpected status 500") {
		t.Errorf("error = %v", up.Error())
	}
	if !strings.Contains(up.Raw, `"error": "boom"`) {
		t.Errorf("raw = %q", up.Raw)
	}
	if !strings.Contains(up.ToolError(), `unexpected status 500: {"error": "boom"}`) {
		t.Errorf("ToolError = %v", up.ToolError())
	}
}

func TestExecuteVirtualToolAssignment(t *testing.T) {
	reqNum := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqNum++
		if reqNum == 1 {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintln(w, `{"siteId": "abc-123"}`)
		} else {
			if r.URL.Path != "/api/sites/abc-123/lists" {
				t.Errorf("path = %q", r.URL.Path)
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintln(w, `{"lists": []}`)
		}
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[get-lists]
GET %s/api/site
HTTP 200
$site_id = .siteId

GET %s/api/sites/$site_id/lists
HTTP 200
`, srv.URL, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}

	result, err := ExecuteVirtualTool(http.DefaultClient, tools, "get-lists", nil, VirtualAuth{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if reqNum != 2 {
		t.Errorf("reqNum = %d, want 2", reqNum)
	}
	m := result.(map[string]interface{})
	if m["lists"] == nil {
		t.Error("expected lists key in result")
	}
}

func TestExecuteVirtualToolAssertionFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"nextLink": "https://evil.com/next"}`)
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[fetch]
GET %s/api/page
HTTP 200
assert(url(.nextLink).host == "graph.microsoft.com"; "Invalid nextLink host")
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}

	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "fetch", nil, VirtualAuth{}, nil)
	if err == nil {
		t.Fatal("assertion should have failed")
	}
	if !strings.Contains(err.Error(), "Invalid nextLink host") {
		t.Errorf("error = %v", err)
	}
}

func TestExecuteVirtualToolNotFound(t *testing.T) {
	tools := []VirtualTool{{Name: "greet"}}
	_, err := ExecuteVirtualTool(http.DefaultClient, tools, "missing", nil, VirtualAuth{}, nil)
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), `tool "missing" not found`) {
		t.Errorf("error = %v", err)
	}
}

func TestToolParamsTypeAnnotation(t *testing.T) {
	data := []byte(`[add-item] Add an item.
$fields is object
$name is string
POST /items
Authorization: Bearer $token
Content-Type: application/json
{name: $name} + $fields

HTTP 201
---
[search] Search items.
GET /items?q=$query
Authorization: Bearer $token

HTTP 200
`)
	tools, err := ParseVirtualFile(data)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 {
		t.Fatalf("got %d tools", len(tools))
	}

	// add-item: $fields is object (from annotation), $name is string (from annotation).
	addParams := tools[0].Params
	paramMap := map[string]ParamType{}
	for _, p := range addParams {
		paramMap[p.Name] = p.Type
	}
	if paramMap["fields"] != ParamObject {
		t.Errorf("fields type = %v, want object", paramMap["fields"])
	}
	if paramMap["name"] != ParamString {
		t.Errorf("name type = %v, want string", paramMap["name"])
	}

	// search: $query defaults to string
	searchParams := tools[1].Params
	if len(searchParams) != 1 || searchParams[0].Name != "query" {
		t.Fatalf("search params = %v", searchParams)
	}
	if searchParams[0].Type != ParamString {
		t.Errorf("query type = %v, want string", searchParams[0].Type)
	}
}

func TestParseBodyIsJQ(t *testing.T) {
	// A request body is a jq expression whose result is sent. A string
	// result goes verbatim as bytes; anything else is JSON-encoded. The
	// whole line that isn't a header or an HTTP status begins the body,
	// and braces balance across lines.
	input := `[upload] Upload a file's contents.
PUT https://example.com/files/$path
Authorization: Bearer $token
Content-Type: text/plain
$content
HTTP 200
`
	tools, err := ParseVirtualFile([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 {
		t.Fatalf("expected 1 tool, got %d", len(tools))
	}
	step := tools[0].Steps[0]
	if step.Body != "$content" {
		t.Errorf("Body = %q, want $content", step.Body)
	}
	if len(step.Headers) != 2 {
		t.Errorf("headers = %v", step.Headers)
	}
	if _, ok := step.Responses[200]; !ok {
		t.Error("missing HTTP 200 response")
	}
}

func TestParseBodyIsJQExpression(t *testing.T) {
	// A body can be any jq expression, not just a bare variable: decoding
	// base64 before upload.
	input := `[upload-image] Upload an image.
PUT https://example.com/images/$path
Content-Type: image/png
$content | @base64d
HTTP 200
`
	tools, err := ParseVirtualFile([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	step := tools[0].Steps[0]
	if step.Body != "$content | @base64d" {
		t.Errorf("Body = %q", step.Body)
	}
}

func TestBodyStringParams(t *testing.T) {
	// A string body references its var as a plain $name → string param.
	data := []byte(`[upload] Upload a file.
PUT /files/$path
Content-Type: text/plain
$content
HTTP 200
`)
	tools, err := ParseVirtualFile(data)
	if err != nil {
		t.Fatal(err)
	}
	paramMap := map[string]ParamType{}
	for _, p := range tools[0].Params {
		paramMap[p.Name] = p.Type
	}
	if paramMap["content"] != ParamString {
		t.Errorf("content type = %v, want string", paramMap["content"])
	}
	if paramMap["path"] != ParamString {
		t.Errorf("path type = %v, want string", paramMap["path"])
	}
}

func TestExecuteBodyString(t *testing.T) {
	var gotBody string
	var gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotCT = r.Header.Get("Content-Type")
		w.WriteHeader(200)
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[upload] Upload.
PUT %s/files
Content-Type: text/plain
$content
HTTP 200
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}

	// A string result is sent verbatim: $ in file data is jq syntax here,
	// so we pass a plain string with no $ to keep the test about bytes.
	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "upload", map[string]interface{}{"content": "hello world"}, VirtualAuth{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotBody != "hello world" {
		t.Errorf("body = %q, want \"hello world\"", gotBody)
	}
	if gotCT != "text/plain" {
		t.Errorf("Content-Type = %q, want text/plain", gotCT)
	}
}

func TestExecuteBodyStringDollarLiteral(t *testing.T) {
	// A literal string in jq (with $ escaped as \\$) reaches the wire
	// verbatim, proving $ in file data isn't treated as a variable.
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(200)
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[upload] Upload.
PUT %s/files
Content-Type: text/plain
"hello $world"
HTTP 200
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "upload", nil, VirtualAuth{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotBody != "hello $world" {
		t.Errorf("body = %q, want \"hello $world\"", gotBody)
	}
}

func TestExecuteBodyBase64(t *testing.T) {
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(200)
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[upload-image] Upload image.
PUT %s/files
Content-Type: image/png
$content | @base64d
HTTP 200
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}

	// A PNG signature — bytes that aren't legal inside a JSON string.
	want := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a}
	encoded := base64.StdEncoding.EncodeToString(want)
	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "upload-image", map[string]interface{}{"content": encoded}, VirtualAuth{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotBody, want) {
		t.Errorf("body = %v, want %v", gotBody, want)
	}
}

func TestExecuteBodyStringAssignment(t *testing.T) {
	var gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(200)
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[upload] Upload.
$payload = $content
PUT %s/files
Content-Type: text/plain
$payload
HTTP 200
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}

	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "upload", map[string]interface{}{"content": "raw bytes here"}, VirtualAuth{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotBody != "raw bytes here" {
		t.Errorf("body = %q, want \"raw bytes here\"", gotBody)
	}
}

func TestExecuteBodyStringMissingContentType(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("server should not be called when Content-Type is missing")
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[upload] Upload.
PUT %s/files
$content
HTTP 200
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}

	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "upload", map[string]interface{}{"content": "hi"}, VirtualAuth{}, nil)
	if err == nil {
		t.Fatal("expected error for missing Content-Type")
	}
	if !strings.Contains(err.Error(), "Content-Type") {
		t.Errorf("error = %v, want mention of Content-Type", err)
	}
}

func TestExecuteBodyNonStringIsJSON(t *testing.T) {
	// A non-string body is JSON-encoded and sent as application/json when
	// the step didn't set its own Content-Type.
	var gotBody string
	var gotCT string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		gotCT = r.Header.Get("Content-Type")
		w.WriteHeader(200)
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[create] Create.
POST %s/items
{title: "x", fields: $fields}
HTTP 200
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "create", map[string]interface{}{"fields": map[string]interface{}{"a": 1}}, VirtualAuth{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotCT != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", gotCT)
	}
	if gotBody != `{"fields":{"a":1},"title":"x"}` {
		t.Errorf("body = %q", gotBody)
	}
}

// ── SQL steps ────────────────────────────────────────────────────────

func TestParseSQLStep(t *testing.T) {
	tools, err := ParseVirtualFile([]byte(`[recent-tasks] The ten most recent tasks.

SELECT id, title, done
  FROM tasks
  WHERE done = $done
  ORDER BY created_at DESC
  LIMIT 10

{
  "tasks": .rows
}
---
[add-task] Add a task to the list.

INSERT INTO tasks (title, done)
  VALUES ($title, 0)
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 2 {
		t.Fatalf("tools = %d, want 2", len(tools))
	}

	first := tools[0]
	if len(first.Steps) != 1 {
		t.Fatalf("steps = %d, want 1", len(first.Steps))
	}
	st := first.Steps[0]
	if st.Method != "" || st.URL != "" {
		t.Errorf("HTTP fields set on SQL step: method=%q url=%q", st.Method, st.URL)
	}
	wantSQL := "SELECT id, title, done\nFROM tasks\nWHERE done = :done\nORDER BY created_at DESC\nLIMIT 10"
	if st.SQL != wantSQL {
		t.Errorf("SQL = %q\nwant %q", st.SQL, wantSQL)
	}
	if len(st.SQLNames) != 1 || st.SQLNames[0] != "done" {
		t.Errorf("SQLNames = %v, want [done]", st.SQLNames)
	}
	// Shaping block attaches to the SQL step (anchor status 0).
	if sh := st.Responses[0]; sh == nil || sh.Shaping == "" {
		t.Errorf("shaping missing on SQL step: %+v", st.Responses)
	}
	// $done is a tool parameter.
	params := map[string]bool{}
	for _, p := range first.Params {
		params[p.Name] = true
	}
	if !params["done"] {
		t.Errorf("params missing done: %+v", first.Params)
	}

	second := tools[1]
	if len(second.Steps) != 1 || second.Steps[0].SQLNames[0] != "title" {
		t.Errorf("second tool steps = %+v", second.Steps)
	}
	if second.Steps[0].Responses[0] == nil {
		t.Error("second tool SQL step missing shaping anchor")
	}
}

func TestParseSQLVersusHTTPDelete(t *testing.T) {
	tools, err := ParseVirtualFile([]byte(`[drop-task]
DELETE FROM tasks WHERE id = $id
---
[delete-remote]
DELETE https://api.example.com/things/$id
`))
	if err != nil {
		t.Fatal(err)
	}
	if st := tools[0].Steps[0]; st.SQL == "" || st.Method != "" {
		t.Errorf("DELETE FROM: sql=%q method=%q — want a SQL step", st.SQL, st.Method)
	}
	if st := tools[1].Steps[0]; st.Method != "DELETE" || st.URL != "https://api.example.com/things/$id" {
		t.Errorf("DELETE url: method=%q url=%q", st.Method, st.URL)
	}
}

func TestParseSQLStringLiteralError(t *testing.T) {
	_, err := ParseVirtualFile([]byte(`[search]
SELECT id FROM tasks WHERE name LIKE '%$term%'
`))
	if err == nil || !strings.Contains(err.Error(), "string literal") {
		t.Errorf("want string-literal error, got %v", err)
	}
	// Correct form: bind the whole pattern.
	_, err = ParseVirtualFile([]byte(`[search]
SELECT id FROM tasks WHERE name LIKE $pattern
`))
	if err != nil {
		t.Errorf("bound pattern: %v", err)
	}
}

func TestParseSQLReservedAppNonce(t *testing.T) {
	_, err := ParseVirtualFile([]byte(`[bad]
SELECT * FROM t WHERE x = $app_nonce
`))
	if err == nil || !strings.Contains(err.Error(), "app_nonce") {
		t.Errorf("want app_nonce reserved error, got %v", err)
	}
	// Also refused in HTTP templates, not just SQL.
	_, err = ParseVirtualFile([]byte(`[bad]
GET https://api.example.com/$app_nonce
`))
	if err == nil || !strings.Contains(err.Error(), "app_nonce") {
		t.Errorf("want app_nonce reserved error, got %v", err)
	}
}

func TestParseSQLCompileDetails(t *testing.T) {
	// $$ escape, duplicate names deduped, quoted literals untouched
	// ($5 has no name so it stays literal; $name in a literal errors).
	tools, err := ParseVirtualFile([]byte(`[q]
SELECT 'it''s $5, cheap' AS note, x
  FROM t WHERE a = $a AND b = $a AND c = $$
`))
	if err != nil {
		t.Fatal(err)
	}
	st := tools[0].Steps[0]
	want := "SELECT 'it''s $5, cheap' AS note, x\nFROM t WHERE a = :a AND b = :a AND c = $"
	if st.SQL != want {
		t.Errorf("SQL = %q\nwant %q", st.SQL, want)
	}
	if len(st.SQLNames) != 1 || st.SQLNames[0] != "a" {
		t.Errorf("SQLNames = %v, want [a]", st.SQLNames)
	}
}

func TestExecuteSQLStepShapingAndAssignment(t *testing.T) {
	var gotSQL string
	var gotParams map[string]interface{}
	runner := func(sqlText string, params map[string]interface{}) (map[string]interface{}, error) {
		gotSQL = sqlText
		gotParams = params
		return map[string]interface{}{
			"columns": []interface{}{"id", "title"},
			"rows":    []interface{}{[]interface{}{float64(1), "one"}, []interface{}{float64(2), "two"}},
		}, nil
	}
	tools, err := ParseVirtualFile([]byte(`[recent]
SELECT id, title FROM tasks
  WHERE done = $done

{
  "firstId": .rows[0][0],
  "firstTitle": .rows[0][1]
}
`))
	if err != nil {
		t.Fatal(err)
	}
	result, err := ExecuteVirtualTool(http.DefaultClient, tools, "recent",
		map[string]interface{}{"done": float64(0)}, VirtualAuth{}, runner)
	if err != nil {
		t.Fatal(err)
	}
	if gotSQL != "SELECT id, title FROM tasks\nWHERE done = :done" {
		t.Errorf("runner sql = %q", gotSQL)
	}
	if gotParams["done"] != float64(0) {
		t.Errorf("runner params = %v", gotParams)
	}
	m := result.(map[string]interface{})
	if m["firstId"] != float64(1) {
		t.Errorf("firstId = %v", m["firstId"])
	}
	if m["firstTitle"] != "one" {
		t.Errorf("firstTitle = %v", m["firstTitle"])
	}
}

func TestExecuteSQLStepUnresolvedVar(t *testing.T) {
	tools, err := ParseVirtualFile([]byte(`[q]
SELECT * FROM t WHERE x = $nope
`))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "q", nil, VirtualAuth{},
		func(string, map[string]interface{}) (map[string]interface{}, error) {
			return map[string]interface{}{}, nil
		})
	if err == nil || !strings.Contains(err.Error(), "unresolved $nope") {
		t.Errorf("want unresolved error, got %v", err)
	}

	// No runner wired at all.
	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "q", nil, VirtualAuth{}, nil)
	if err == nil || !strings.Contains(err.Error(), "no database target") {
		t.Errorf("want no-runner error, got %v", err)
	}
}

// Regression: scope is replaced by each SQL step's result, so a caller arg
// bound in a later SQL step must fall back to the original args.
func TestExecuteMultiSQLStepBindsCallerArgs(t *testing.T) {
	tools, err := ParseVirtualFile([]byte(`[load]
$project_id is number

SELECT id FROM projects

$rows = .rows

SELECT id FROM modules WHERE project_id = $project_id

{
  "projects": $rows
}
`))
	if err != nil {
		t.Fatal(err)
	}
	var gotParams map[string]interface{}
	runner := func(sqlText string, params map[string]interface{}) (map[string]interface{}, error) {
		gotParams = params
		return map[string]interface{}{"rows": []interface{}{}, "columns": []interface{}{}}, nil
	}
	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "load",
		map[string]interface{}{"project_id": float64(1)}, VirtualAuth{}, runner)
	if err != nil {
		t.Fatalf("second SQL step lost the caller arg: %v", err)
	}
	if gotParams["project_id"] != float64(1) {
		t.Errorf("second step params = %v, want project_id = 1", gotParams)
	}
}

func TestExecuteSQLStepBindsStructuredAsJSON(t *testing.T) {
	// Objects and arrays bind as JSON text (for json_each and friends);
	// the $blob wrapper and scalars pass through untouched.
	tools, err := ParseVirtualFile([]byte(`[load]
$ids is array
$filter is object

SELECT id FROM items WHERE id IN (SELECT value FROM json_each($ids)) AND $filter ->> 'kind' = kind AND data = $blob AND n = $n
`))
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]interface{}
	runner := func(sqlText string, params map[string]interface{}) (map[string]interface{}, error) {
		got = params
		return map[string]interface{}{"rows": []interface{}{}, "columns": []interface{}{}}, nil
	}
	blob := map[string]interface{}{"$blob": "AAE="}
	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "load", map[string]interface{}{
		"ids":    []interface{}{float64(1), float64(2)},
		"filter": map[string]interface{}{"kind": "note"},
		"blob":   blob,
		"n":      float64(7),
	}, VirtualAuth{}, runner)
	if err != nil {
		t.Fatal(err)
	}
	if got["ids"] != "[1,2]" || got["filter"] != `{"kind":"note"}` || got["n"] != float64(7) {
		t.Errorf("params = %#v", got)
	}
	if b, ok := got["blob"].(map[string]interface{}); !ok || b["$blob"] != "AAE=" {
		t.Errorf("blob = %#v, want the $blob wrapper untouched", got["blob"])
	}
}

func TestExecuteMixedHTTPAndSQL(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, `{"title": "Fetched", "body": "Content"}`)
	}))
	defer srv.Close()

	var insertSQL string
	var insertParams map[string]interface{}
	runner := func(sqlText string, params map[string]interface{}) (map[string]interface{}, error) {
		insertSQL = sqlText
		insertParams = params
		return map[string]interface{}{"rowsAffected": float64(1), "lastInsertId": float64(7)}, nil
	}

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[import-issue] Fetch and file.

GET %s/issues/1

HTTP 200

$title = .title
$body = .body

INSERT INTO issues (title, body, source)
  VALUES ($title, $body, 'github')
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}
	result, err := ExecuteVirtualTool(http.DefaultClient, tools, "import-issue", nil, VirtualAuth{}, runner)
	if err != nil {
		t.Fatal(err)
	}
	if insertSQL != "INSERT INTO issues (title, body, source)\nVALUES (:title, :body, 'github')" {
		t.Errorf("insert sql = %q", insertSQL)
	}
	if insertParams["title"] != "Fetched" || insertParams["body"] != "Content" {
		t.Errorf("insert params = %v", insertParams)
	}
	// No shaping: the tool returns the SQL step's scope.
	m := result.(map[string]interface{})
	if m["lastInsertId"] != float64(7) {
		t.Errorf("result = %v", m)
	}
}

func TestTypeAnnotationsOptionalAndMultiName(t *testing.T) {
	tools, err := ParseVirtualFile([]byte(`[list] List issues.

$state is string?
$owner is string
$host, $search is string?

GET https://api.example.com/issues?state=$state&owner=$owner&host=$host&q=$search
`))
	if err != nil {
		t.Fatal(err)
	}
	params := map[string]struct {
		typ      ParamType
		optional bool
	}{}
	for _, p := range tools[0].Params {
		params[p.Name] = struct {
			typ      ParamType
			optional bool
		}{p.Type, p.Optional}
	}
	wantOptional := map[string]bool{"state": true, "host": true, "search": true, "owner": false}
	for name, w := range wantOptional {
		p, ok := params[name]
		if !ok {
			t.Fatalf("param %s missing: %+v", name, params)
		}
		if p.optional != w {
			t.Errorf("%s optional = %v, want %v", name, p.optional, w)
		}
		if p.typ != ParamString {
			t.Errorf("%s type = %v", name, p.typ)
		}
	}

	// The `?` binds to the declaration: one line, both names optional.
	if !params["host"].optional || !params["search"].optional {
		t.Errorf("multi-name optionality: %+v", params)
	}
}

func TestTypeAnnotationGrammar(t *testing.T) {
	// All the shapes that must parse…
	for _, line := range []string{
		"$state is string?",
		"$owner is string",
		"$host, $search is string?",
		"$a,$b,$c is number",
		"$x is object",
	} {
		if !typeAnnotationRe.MatchString(line) {
			t.Errorf("%q should match", line)
		}
	}
	// …and all the shapes that must not.
	for _, line := range []string{
		"$x is widget",
		"$x is string??",
		"$x, is string",
		"$x is string extra",
		"host is string",
		"$x are string",
	} {
		if typeAnnotationRe.MatchString(line) {
			t.Errorf("%q should NOT match", line)
		}
	}
}

func TestOptionalParamExecution(t *testing.T) {
	var gotURI string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURI = r.URL.RequestURI()
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	src := `[list] List things.

$state is string?
$owner, $path is string?

GET ` + srv.URL + `/things?state=$state&owner=$owner&path=$path&page=1
`
	tools, err := ParseVirtualFile([]byte(src))
	if err != nil {
		t.Fatal(err)
	}

	// Omitted optionals vanish from the query; literals survive.
	if _, err := ExecuteVirtualTool(http.DefaultClient, tools, "list", map[string]interface{}{}, VirtualAuth{}, nil); err != nil {
		t.Fatalf("omit optionals: %v", err)
	}
	if gotURI != "/things?page=1" {
		t.Errorf("omit optionals: uri = %q, want /things?page=1", gotURI)
	}

	// An explicit empty string is the same as omitted: no filter.
	if _, err := ExecuteVirtualTool(http.DefaultClient, tools, "list", map[string]interface{}{"state": ""}, VirtualAuth{}, nil); err != nil {
		t.Fatalf("explicit empty: %v", err)
	}
	if gotURI != "/things?page=1" {
		t.Errorf("explicit empty: uri = %q, want /things?page=1", gotURI)
	}

	// Supplied optionals stay, in position.
	if _, err := ExecuteVirtualTool(http.DefaultClient, tools, "list", map[string]interface{}{"state": "open", "path": "cmd/x"}, VirtualAuth{}, nil); err != nil {
		t.Fatalf("supplied: %v", err)
	}
	if gotURI != "/things?state=open&path=cmd%2Fx&page=1" {
		t.Errorf("supplied: uri = %q", gotURI)
	}

	// Required params stay required: absent is an error.
	reqSrc := `[get] Get one.

GET ` + srv.URL + `/things/$name
`
	reqTools, err := ParseVirtualFile([]byte(reqSrc))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ExecuteVirtualTool(http.DefaultClient, reqTools, "get", map[string]interface{}{}, VirtualAuth{}, nil); err == nil {
		t.Error("missing required param should error")
	}
}

// ── Enum annotations ──

func TestEnumAnnotations(t *testing.T) {
	src := `[list] List issues.

$status is "active" | 'disabled' | "cancelled"?
$prio is 'easy' | "medium" | 'hard'
$mode, $env is "dev" | "prod"?

GET https://api.example.com/issues?status=$status&prio=$prio&mode=$mode&env=$env
`
	tools, err := ParseVirtualFile([]byte(src))
	if err != nil {
		t.Fatal(err)
	}
	params := map[string]ToolParam{}
	for _, p := range tools[0].Params {
		params[p.Name] = p
	}
	want := map[string]struct {
		optional bool
		values   []string
	}{
		"status": {optional: true, values: []string{"active", "disabled", "cancelled"}},
		"prio":   {optional: false, values: []string{"easy", "medium", "hard"}},
		"mode":   {optional: true, values: []string{"dev", "prod"}},
		"env":    {optional: true, values: []string{"dev", "prod"}},
	}
	for name, w := range want {
		p, ok := params[name]
		if !ok {
			t.Fatalf("param %s missing: %+v", name, params)
		}
		if p.Type != ParamString {
			t.Errorf("%s type = %v, want string", name, p.Type)
		}
		if p.Optional != w.optional {
			t.Errorf("%s optional = %v, want %v", name, p.Optional, w.optional)
		}
		if len(p.Values) != len(w.values) {
			t.Errorf("%s values = %v, want %v", name, p.Values, w.values)
			continue
		}
		for i, v := range w.values {
			if i < len(p.Values) && p.Values[i] != v {
				t.Errorf("%s values[%d] = %q, want %q", name, i, p.Values[i], v)
			}
		}
	}
}

func TestEnumAnnotationGrammar(t *testing.T) {
	// Shapes that must parse as enums.
	for _, line := range []string{
		`$x is "a"`,
		`$x is "a" | "b"`,
		`$x is 'a' | 'b'`,
		`$x is "a" | 'b' | "c"`,
		`$x is "a" | "b"?`,
		`$x, $y is "a" | "b"?`,
		`$x is ""`,       // single empty value
		`$x is "" | "x"`, // empty value among others
	} {
		if !enumAnnotationRe.MatchString(line) {
			t.Errorf("%q should match enumAnnotationRe", line)
		}
	}
	// Shapes that must NOT parse as enums.
	for _, line := range []string{
		`$x is string`,      // type annotation, not enum
		`$x is "a" "b"`,     // no `|` separator
		`$x is "a" | b`,     // unquoted value
		`$x is a | b`,       // no quotes at all
		`$x is "a" | "b" ?`, // space before `?`
		`$x is "a" extra`,   // trailing garbage
		`x is "a"`,          // missing leading $
		`$x are "a" | "b"`,  // wrong keyword
	} {
		if enumAnnotationRe.MatchString(line) {
			t.Errorf("%q should NOT match enumAnnotationRe", line)
		}
	}
	// Empty value roundtrips through parseEnumValues.
	vals := parseEnumValues(`"" | "x" | ''`)
	want := []string{"", "x", ""}
	if len(vals) != len(want) {
		t.Fatalf("parseEnumValues: got %v, want %v", vals, want)
	}
	for i, v := range want {
		if i < len(vals) && vals[i] != v {
			t.Errorf("parseEnumValues[%d] = %q, want %q", i, vals[i], v)
		}
	}
}

// TestEnumExecutionRejectsInvalidValue verifies the executor's enum
// validation: a supplied value outside the declared set fails the call,
// regardless of the MCP SDK's schema check (the HTTP/task path bypasses
// that). A value in the set passes; an omitted optional enum passes.
func TestEnumExecutionRejectsInvalidValue(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	src := `[list] List issues.

$status is "active" | 'disabled' | "cancelled"?
$prio is 'easy' | "medium" | 'hard'

GET ` + srv.URL + `/issues?status=$status&prio=$prio
`
	tools, err := ParseVirtualFile([]byte(src))
	if err != nil {
		t.Fatal(err)
	}

	// Bad value for a required enum: rejected before any HTTP call.
	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "list",
		map[string]interface{}{"prio": "impossible"}, VirtualAuth{}, nil)
	if err == nil || !strings.Contains(err.Error(), "must be one of") {
		t.Fatalf("bad prio: want 'must be one of', got %v", err)
	}
	if hits != 0 {
		t.Errorf("bad prio should not hit the upstream; hits = %d", hits)
	}

	// Good value passes and reaches the upstream.
	if _, err := ExecuteVirtualTool(http.DefaultClient, tools, "list",
		map[string]interface{}{"prio": "medium"}, VirtualAuth{}, nil); err != nil {
		t.Fatalf("good prio: %v", err)
	}
	if hits != 1 {
		t.Errorf("good prio should hit upstream once; hits = %d", hits)
	}

	// Omitted optional enum passes (no value to check).
	if _, err := ExecuteVirtualTool(http.DefaultClient, tools, "list",
		map[string]interface{}{"prio": "easy"}, VirtualAuth{}, nil); err != nil {
		t.Fatalf("omitted optional enum: %v", err)
	}

	// Supplied optional enum with a bad value is still rejected.
	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "list",
		map[string]interface{}{"prio": "easy", "status": "nope"}, VirtualAuth{}, nil)
	if err == nil || !strings.Contains(err.Error(), "must be one of") {
		t.Fatalf("bad status: want 'must be one of', got %v", err)
	}

	// Empty-string enum value is honored when declared.
	emptySrc := `[flag] Toggle.

$mode is "" | "on"

GET ` + srv.URL + `/flag?mode=$mode
`
	emptyTools, err := ParseVirtualFile([]byte(emptySrc))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ExecuteVirtualTool(http.DefaultClient, emptyTools, "flag",
		map[string]interface{}{"mode": ""}, VirtualAuth{}, nil); err != nil {
		t.Fatalf("empty enum value: %v", err)
	}
	_, err = ExecuteVirtualTool(http.DefaultClient, emptyTools, "flag",
		map[string]interface{}{"mode": "off"}, VirtualAuth{}, nil)
	if err == nil || !strings.Contains(err.Error(), "must be one of") {
		t.Fatalf("bad empty-enum value: want 'must be one of', got %v", err)
	}
}

func TestDropEmptyOptionalPairs(t *testing.T) {
	cases := []struct {
		url  string
		want string
	}{
		{"http://x/t?state=&page=1", "http://x/t?page=1"},
		{"http://x/t?page=1&state=", "http://x/t?page=1"},
		{"http://x/t?state=", "http://x/t"},
		{"http://x/t?state=open&page=1", "http://x/t?state=open&page=1"},
		{"http://x/t?other=&page=1", "http://x/t?other=&page=1"}, // not optional
		{"http://x/t", "http://x/t"},
		{"http://x/t?state=%20", "http://x/t?state=%20"}, // escaped space, not empty
	}
	opt := map[string]bool{"state": true}
	for _, c := range cases {
		if got := dropEmptyOptionalPairs(c.url, opt); got != c.want {
			t.Errorf("dropEmptyOptionalPairs(%q) = %q, want %q", c.url, got, c.want)
		}
	}
}

func TestOptionalParamSQLBindsNull(t *testing.T) {
	src := `[search] Search tasks.

$done is number?
$owner is string?

SELECT id
  FROM tasks
  WHERE done = $done AND owner = $owner
`
	tools, err := ParseVirtualFile([]byte(src))
	if err != nil {
		t.Fatal(err)
	}

	var bound map[string]interface{}
	runner := func(sqlText string, params map[string]interface{}) (map[string]interface{}, error) {
		bound = params
		return map[string]interface{}{"rows": []interface{}{}}, nil
	}

	// Omitted optional binds NULL; required param binds its value.
	if _, err := ExecuteVirtualTool(http.DefaultClient, tools, "search", map[string]interface{}{"owner": "j"}, VirtualAuth{}, runner); err != nil {
		t.Fatal(err)
	}
	if bound["done"] != nil {
		t.Errorf("omitted optional should bind NULL, got %v (%T)", bound["done"], bound["done"])
	}
	if bound["owner"] != "j" {
		t.Errorf("owner binding = %v", bound["owner"])
	}

	// Explicitly supplied optional binds the value, even "".
	if _, err := ExecuteVirtualTool(http.DefaultClient, tools, "search", map[string]interface{}{"owner": "j", "done": ""}, VirtualAuth{}, runner); err != nil {
		t.Fatal(err)
	}
	if v, ok := bound["done"]; !ok || v != "" {
		t.Errorf("explicit empty optional should bind \"\", got %v", bound["done"])
	}
}

func TestIdentityBuiltins(t *testing.T) {
	var gotAuth, gotUserHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotUserHeader = r.Header.Get("X-User")
		fmt.Fprintln(w, `{"ok": true}`)
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[whoami] Report the caller upstream.

GET %s/api/whoami
Authorization: Bearer $token
X-User: $token_email

HTTP 200

{
  "email": $token_email,
  "sub": $token_sub,
  "id": $token_id
}
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}

	auth := VirtualAuth{Token: "tok", Email: "j@poggers.institute", Sub: "abc-123", UserID: int64(7)}
	// The caller tries to spoof every identity built-in by argument name.
	result, err := ExecuteVirtualTool(http.DefaultClient, tools, "whoami",
		map[string]interface{}{"token_email": "spoof@evil.example", "token_sub": "spoof", "token_id": float64(999)},
		auth, nil)
	if err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer tok" {
		t.Errorf("Authorization = %q", gotAuth)
	}
	if gotUserHeader != "j@poggers.institute" {
		t.Errorf("X-User = %q, want the injected email", gotUserHeader)
	}
	m := result.(map[string]interface{})
	if m["email"] != "j@poggers.institute" {
		t.Errorf("email = %v, want injected value", m["email"])
	}
	if m["sub"] != "abc-123" {
		t.Errorf("sub = %v, want injected value", m["sub"])
	}
	if m["id"] != 7 {
		t.Errorf("id = %v (%T), want 7", m["id"], m["id"])
	}

	// Anonymous caller: identity built-ins are required — referencing one
	// without a verified identity fails, the same contract as $token.
	tools2, err := ParseVirtualFile([]byte(fmt.Sprintf(`[whoami-anon] Report the caller upstream.

GET %s/api/whoami
X-User: $token_email

HTTP 200

{
  "email": $token_email,
  "sub": $token_sub,
  "id": $token_id
}
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}
	_, err = ExecuteVirtualTool(http.DefaultClient, tools2, "whoami-anon", nil, VirtualAuth{}, nil)
	if err == nil || !strings.Contains(err.Error(), "undefined variable: $token_email") {
		t.Errorf("anonymous caller: want undefined-variable error, got %v", err)
	}

	// Logged in upstream but no Fresh Breath account: $token_id is null,
	// the email still stamps.
	result, err = ExecuteVirtualTool(http.DefaultClient, tools2, "whoami-anon", nil,
		VirtualAuth{Email: "ghost@example.com", Sub: "ghost@example.com"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	m = result.(map[string]interface{})
	if m["email"] != "ghost@example.com" {
		t.Errorf("ghost email = %v", m["email"])
	}
	if m["id"] != nil {
		t.Errorf("ghost id = %v, want nil", m["id"])
	}
}

func TestIdentityBuiltinsSQL(t *testing.T) {
	tools, err := ParseVirtualFile([]byte(`[stamp] Record who ran this.

INSERT INTO stamps (email, uid, sub)
  VALUES ($token_email, $token_id, $token_sub)
`))
	if err != nil {
		t.Fatal(err)
	}

	var bound map[string]interface{}
	runner := func(sqlText string, params map[string]interface{}) (map[string]interface{}, error) {
		bound = params
		return map[string]interface{}{"rows": []interface{}{}}, nil
	}

	auth := VirtualAuth{Email: "kay@example.com", Sub: "kay@example.com", UserID: int64(3)}
	if _, err := ExecuteVirtualTool(http.DefaultClient, tools, "stamp",
		map[string]interface{}{"token_email": "spoof@evil.example", "token_id": float64(999)},
		auth, runner); err != nil {
		t.Fatal(err)
	}
	if bound["token_email"] != "kay@example.com" {
		t.Errorf("email binding = %v, want injected value", bound["token_email"])
	}
	if bound["token_id"] != int64(3) {
		t.Errorf("id binding = %v (%T), want 3", bound["token_id"], bound["token_id"])
	}
	if bound["token_sub"] != "kay@example.com" {
		t.Errorf("sub binding = %v", bound["token_sub"])
	}
}

// ── Trailing shaping blocks ──────────────────────────────────────────

// A shaping block that follows an assignment rather than a status line has no
// request of its own — it is the tool's return value, assembled from variables
// gathered across every earlier step.

func TestParseShapingAfterTrailingAssignment(t *testing.T) {
	tools, err := ParseVirtualFile([]byte(`[gather] Two fetches, one answer.
GET https://example.com/one

HTTP 200
$author = .slideshow.author

GET https://example.com/two
X-Test: 1

HTTP 200
$headers = .headers

{
  "slideshow_author": $author,
  "raw_headers": $headers
}
`))
	if err != nil {
		t.Fatal(err)
	}
	tool := findTool(tools, "gather")
	if tool == nil {
		t.Fatal("gather tool not found")
	}
	if len(tool.Steps) != 3 {
		t.Fatalf("steps = %d, want 3", len(tool.Steps))
	}

	last := tool.Steps[2]
	if last.Method != "" {
		t.Errorf("last step method = %q, want empty (assignments only)", last.Method)
	}
	// No status line to hang it on, so the block anchors at 0 — as SQL does.
	vr := last.Responses[0]
	if vr == nil {
		t.Fatal("last step has no response block at 0; shaping was dropped")
	}
	if !strings.Contains(vr.Shaping, `"slideshow_author": $author`) ||
		!strings.Contains(vr.Shaping, `"raw_headers": $headers`) {
		t.Errorf("shaping = %q, want both keys", vr.Shaping)
	}

	// $author and $headers are assigned, so neither becomes an argument.
	for _, p := range tool.Params {
		if p.Name == "author" || p.Name == "headers" {
			t.Errorf("assigned variable $%s leaked into params", p.Name)
		}
	}
}

func TestExecuteShapingAfterTrailingAssignment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/json":
			fmt.Fprintln(w, `{"slideshow": {"author": "Yours Truly"}}`)
		case "/headers":
			fmt.Fprintf(w, `{"headers": {"X-Test": %q}}`, r.Header.Get("X-Test"))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[gather] Two fetches, one answer.
GET %s/json

HTTP 200
$author = .slideshow.author

GET %s/headers
X-Test: 1

HTTP 200
$headers = .headers

{
  "slideshow_author": $author,
  "raw_headers": $headers
}
`, srv.URL, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}

	result, err := ExecuteVirtualTool(http.DefaultClient, tools, "gather", nil, VirtualAuth{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("result type = %T, want map", result)
	}
	if len(m) != 2 {
		t.Errorf("result keys = %v, want exactly the two shaped keys", m)
	}
	if m["slideshow_author"] != "Yours Truly" {
		t.Errorf("slideshow_author = %v, want %q", m["slideshow_author"], "Yours Truly")
	}
	// The second response's own body must not be what comes back whole.
	raw, ok := m["raw_headers"].(map[string]interface{})
	if !ok {
		t.Fatalf("raw_headers type = %T, want map", m["raw_headers"])
	}
	if raw["X-Test"] != "1" {
		t.Errorf("raw_headers[X-Test] = %v, want \"1\"", raw["X-Test"])
	}
}

// A shaping block that opens and closes on one line is still the return value.
func TestExecuteSingleLineTrailingShaping(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintln(w, `{"deep": {"name": "Nausicaa"}, "noise": "ignore me"}`)
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(fmt.Sprintf(`[pluck]
GET %s/x

HTTP 200
$name = .deep.name

{"name": $name}
`, srv.URL)))
	if err != nil {
		t.Fatal(err)
	}
	result, err := ExecuteVirtualTool(http.DefaultClient, tools, "pluck", nil, VirtualAuth{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	m, ok := result.(map[string]interface{})
	if !ok {
		t.Fatalf("result type = %T, want map", result)
	}
	if len(m) != 1 || m["name"] != "Nausicaa" {
		t.Errorf("result = %v, want {name: Nausicaa}", m)
	}
}

// A request following a trailing shaping block still starts a fresh step —
// the block must not swallow what comes after it.
func TestParseStepAfterTrailingShaping(t *testing.T) {
	tools, err := ParseVirtualFile([]byte(`[chain]
GET https://example.com/one

HTTP 200
$a = .a

{
  "a": $a
}

GET https://example.com/two

HTTP 200
`))
	if err != nil {
		t.Fatal(err)
	}
	tool := findTool(tools, "chain")
	if tool == nil {
		t.Fatal("chain tool not found")
	}
	if len(tool.Steps) != 3 {
		t.Fatalf("steps = %d, want 3", len(tool.Steps))
	}
	if tool.Steps[1].URL != "" || tool.Steps[1].Responses[0] == nil {
		t.Errorf("step 1 should be the assignments-only shaping step, got %+v", tool.Steps[1])
	}
	if tool.Steps[2].URL != "https://example.com/two" {
		t.Errorf("step 2 URL = %q, want the trailing request", tool.Steps[2].URL)
	}
}

// ── FORM / URL elicitation steps ─────────────────────────────────────

func TestParseFormStep(t *testing.T) {
	file := `[approve] Approve a payout.

$amount = .amount

FORM "Approve payout of $amount USD?"
    $approved is boolean
    $note is string?
    $region is "eu" | "us"?
    $reply_to is email
---
[confirm] Confirm-only form.

FORM Really delete $path?
`
	tools, err := ParseVirtualFile([]byte(file))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(tools) != 2 {
		t.Fatalf("want 2 tools, got %d", len(tools))
	}
	ap := tools[0]
	// The assignment and the FORM share one step: assignments run before the
	// step's work, so the form message can interpolate $amount.
	if len(ap.Steps) != 1 || ap.Steps[0].Elicit == nil {
		t.Fatalf("approve: want 1 assignment+FORM step, got %+v", ap.Steps)
	}
	f := ap.Steps[0].Elicit
	if f.Form == nil {
		t.Fatalf("approve: want FORM step, got %+v", f)
	}
	if f.Form.Message != "Approve payout of $amount USD?" {
		t.Fatalf("message = %q", f.Form.Message)
	}
	want := []FormField{
		{Name: "approved", Type: ParamBool},
		{Name: "note", Type: ParamString, Optional: true},
		{Name: "region", Type: ParamString, Values: []string{"eu", "us"}, Optional: true},
		{Name: "reply_to", Type: ParamString, Format: "email"},
	}
	if len(f.Form.Fields) != len(want) {
		t.Fatalf("fields = %+v", f.Form.Fields)
	}
	for i, w := range want {
		got := f.Form.Fields[i]
		if got.Name != w.Name || got.Type != w.Type || got.Format != w.Format || got.Optional != w.Optional || !slices.Equal(got.Values, w.Values) {
			t.Errorf("field %d = %+v, want %+v", i, got, w)
		}
	}
	// Form fields are runtime-bound, never caller params.
	for _, p := range ap.Params {
		if p.Name == "approved" || p.Name == "note" || p.Name == "region" || p.Name == "reply_to" {
			t.Errorf("form field %q leaked into caller params", p.Name)
		}
	}
	// The optional form field still needs a schema with optional-ness.
	schema := BuildFormSchema(f.Form)
	props := schema["properties"].(map[string]interface{})
	if _, ok := props["note"].(map[string]interface{})["type"]; !ok {
		t.Fatalf("schema properties: %+v", props)
	}
	if req := schema["required"].([]string); len(req) != 2 || req[0] != "approved" || req[1] != "reply_to" {
		t.Fatalf("required = %v, want [approved reply_to]", req)
	}
	// Confirm-only tool: message resolved as plain text, zero fields.
	cf := tools[1].Steps[0].Elicit
	if cf == nil || cf.Form == nil || len(cf.Form.Fields) != 0 {
		t.Fatalf("confirm tool: want bare FORM, got %+v", cf)
	}
	if cf.Form.Message != "Really delete $path?" {
		t.Fatalf("confirm message = %q", cf.Form.Message)
	}
}

func TestParseFormFieldObjectRejected(t *testing.T) {
	_, err := ParseVirtualFile([]byte(`[t] Test.

FORM Fill it
    $meta is object
`))
	if err == nil || !strings.Contains(err.Error(), "object fields are not supported") {
		t.Fatalf("want object-field rejection, got %v", err)
	}
}

func TestParseFormUnquotedMessage(t *testing.T) {
	tools, err := ParseVirtualFile([]byte(`[t] Test.

FORM Approve payout of $amount?
    $ok is boolean
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got := tools[0].Steps[0].Elicit.Form.Message; got != "Approve payout of $amount?" {
		t.Fatalf("message = %q", got)
	}
}

func TestParseFormFieldIndentation(t *testing.T) {
	// Only indented lines belong to the FORM; an unindented annotation is a
	// tool-level caller-param annotation in pre-request position, as
	// everywhere else (annotations bind only to names referenced elsewhere,
	// so $b gets a URL to live in).
	tools, err := ParseVirtualFile([]byte(`[t] Test.

$b is number

FORM Fill it
    $a is string

GET https://example.com/x/$b

HTTP 200
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	fields := tools[0].Steps[0].Elicit.Form.Fields
	if len(fields) != 1 || fields[0].Name != "a" {
		t.Fatalf("fields = %+v, want only $a", fields)
	}
	var hasB bool
	for _, p := range tools[0].Params {
		if p.Name == "b" {
			hasB = true
			if p.Type != ParamNumber {
				t.Errorf("$b type = %s, want number", p.Type)
			}
		}
	}
	if !hasB {
		t.Fatalf("$b should be a caller param, params = %+v", tools[0].Params)
	}
}

func TestParseElicitURL(t *testing.T) {
	file := `[handoff] Hand off to the user.

URL https://example.com/auth?state=$state
---
[message] URL step with a quoted message.

URL $verification_uri "Open this link to authorize the device"
---
[after-shaping] URL step following shaping starts a new step.

GET https://example.com/data

HTTP 200

URL https://example.com/next
`
	tools, err := ParseVirtualFile([]byte(file))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(tools) != 3 {
		t.Fatalf("want 3 tools, got %d", len(tools))
	}
	stepped := []struct {
		name, url, message string
	}{
		{"handoff", "https://example.com/auth?state=$state", ""},
		{"message", "$verification_uri", "Open this link to authorize the device"},
		{"after-shaping", "https://example.com/next", ""},
	}
	for i, w := range stepped {
		el := tools[i].Steps[len(tools[i].Steps)-1].Elicit
		if el == nil || el.Form != nil {
			t.Fatalf("%s: want bare URL step, got %+v", w.name, el)
		}
		if el.URL != w.url {
			t.Errorf("%s: url = %q, want %q", w.name, el.URL, w.url)
		}
		if el.Message != w.message {
			t.Errorf("%s: message = %q, want %q", w.name, el.Message, w.message)
		}
	}
}

func TestExecuteFormSuspendAndResume(t *testing.T) {
	file := `[approve] Approve a payout.

GET https://example.com/payouts/$payout_id
Authorization: Bearer $token

HTTP 200

FORM "Approve payout of $amount USD?"
    $approved is boolean
    $note is string?
    $region is "eu" | "us"?

{
  "verdict": .approved,
  "note": .note,
  "region": .region
}
`
	tools, err := ParseVirtualFile([]byte(file))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"amount": 42.5}`)
	}))
	defer ts.Close()
	tools[0].Steps[0].URL = ts.URL + "/payouts/$payout_id"

	// First run suspends at the FORM step with the prior response in scope.
	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "approve", map[string]interface{}{"payout_id": "p1"}, VirtualAuth{Token: "tok"}, nil)
	var susp *ErrSuspend
	if !errors.As(err, &susp) {
		t.Fatalf("want suspension, got %v", err)
	}
	s := susp.Susp
	if s.StepIdx != 1 {
		t.Fatalf("StepIdx = %d, want 1", s.StepIdx)
	}
	if s.Elicit.Mode != "form" {
		t.Fatalf("mode = %s", s.Elicit.Mode)
	}
	if s.Elicit.Message != "Approve payout of 42.5 USD?" {
		t.Fatalf("message = %q", s.Elicit.Message)
	}
	props := s.Elicit.Schema["properties"].(map[string]interface{})
	if _, ok := props["approved"]; !ok {
		t.Fatalf("schema properties = %+v", props)
	}
	if s.Scope["amount"].(float64) != 42.5 {
		t.Fatalf("suspension scope lost the prior response: %+v", s.Scope)
	}

	// Decline fails the tool.
	declined := &ResumeState{ToolName: "approve", StepIdx: 1, Vars: s.Vars, Scope: s.Scope, Args: s.Args, Auth: s.Auth,
		Response: &ElicitResponse{Action: "decline"}}
	if _, err := ExecuteVirtualTool(http.DefaultClient, tools, "approve", nil, VirtualAuth{}, nil, &ExecContext{Resume: declined}); err == nil || !strings.Contains(err.Error(), "declined") {
		t.Fatalf("decline: want error, got %v", err)
	}

	// Accept: content replaces scope; optional-blank resolves as ""; shaping runs.
	resume := s.ResumeState()
	resume.Response = &ElicitResponse{Action: "accept", Content: map[string]interface{}{
		"approved": true,
		"region":   "eu",
	}}
	result, err := ExecuteVirtualTool(http.DefaultClient, tools, "approve", nil, VirtualAuth{}, nil, &ExecContext{Resume: resume})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	m := result.(map[string]interface{})
	if m["verdict"] != true || m["note"] != "" || m["region"] != "eu" {
		t.Fatalf("result = %+v", m)
	}
}

func TestExecuteFormContentValidation(t *testing.T) {
	file := `[ask] Ask.

FORM Fill it
    $when is date
    $n is number
    $pick is "a" | "b"
`
	tools, _ := ParseVirtualFile([]byte(file))
	tools[0].Steps[0].Elicit.Message = "Fill it"
	_, err := ExecuteVirtualTool(http.DefaultClient, tools, "ask", nil, VirtualAuth{}, nil)
	var susp *ErrSuspend
	if !errors.As(err, &susp) {
		t.Fatalf("want suspension, got %v", err)
	}
	s := susp.Susp
	run := func(content map[string]interface{}) error {
		r := s.ResumeState()
		r.Response = &ElicitResponse{Action: "accept", Content: content}
		_, err := ExecuteVirtualTool(http.DefaultClient, tools, "ask", nil, VirtualAuth{}, nil, &ExecContext{Resume: r})
		return err
	}
	// Wrong primitive type.
	if err := run(map[string]interface{}{"when": 123, "n": 1.0, "pick": "a"}); err == nil || !strings.Contains(err.Error(), "expected a string") {
		t.Fatalf("number-in-date-slot: %v", err)
	}
	// Enum violation.
	if err := run(map[string]interface{}{"when": "2026-01-01", "n": 1.0, "pick": "z"}); err == nil || !strings.Contains(err.Error(), "not one of the allowed values") {
		t.Fatalf("bad enum: %v", err)
	}
	// Missing required.
	if err := run(map[string]interface{}{"when": "2026-01-01", "n": 1.0}); err == nil || !strings.Contains(err.Error(), "missing required") {
		t.Fatalf("missing required: %v", err)
	}
	// Extra junk the schema never asked for.
	if err := run(map[string]interface{}{"when": "2026-01-01", "n": 1.0, "pick": "a", "hax": "x"}); err == nil || !strings.Contains(err.Error(), "unexpected field") {
		t.Fatalf("extra field: %v", err)
	}
	// Clean content passes.
	if err := run(map[string]interface{}{"when": "2026-01-01", "n": 1.0, "pick": "a"}); err != nil {
		t.Fatalf("clean content rejected: %v", err)
	}
}

func TestExecuteURLElicitation(t *testing.T) {
	file := `[connect] Start an out-of-band flow.

GET https://example.com/device
Authorization: Bearer $token

HTTP 200

$verification_url is path
URL $verification_url "Open this link, then approve"

GET https://example.com/status/$id

HTTP 200
`
	tools, err := ParseVirtualFile([]byte(file))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	var calls int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"verification_url": "https://idp.example.com/link", "id": "d1", "status": "pending"}`)
	}))
	defer ts.Close()
	tools[0].Steps[0].URL = ts.URL + "/device"
	tools[0].Steps[2].URL = ts.URL + "/status/$id"

	// Mid-script URL step suspends.
	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "connect", nil, VirtualAuth{Token: "tok"}, nil)
	var susp *ErrSuspend
	if !errors.As(err, &susp) {
		t.Fatalf("want suspension, got %v", err)
	}
	s := susp.Susp
	if s.Handoff {
		t.Fatal("mid-script URL step is not a hand-off")
	}
	if s.Elicit.URL != "https://idp.example.com/link" {
		t.Fatalf("elicit url = %q", s.Elicit.URL)
	}
	if s.Elicit.Message != "Open this link, then approve" {
		t.Fatalf("message = %q", s.Elicit.Message)
	}
	if s.ElicitationID == "" {
		t.Fatal("elicitation id missing")
	}

	// Resume with a completion payload: scope is replaced, so the follow-up
	// GET sees the callback data ($id from the payload).
	resume := s.ResumeState()
	resume.Response = &ElicitResponse{Action: "accept", Content: map[string]interface{}{"id": "cb-7"}}
	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "connect", nil, VirtualAuth{}, nil, &ExecContext{Resume: resume})
	if err != nil {
		t.Fatalf("resume: %v", err)
	}
	if calls != 2 {
		t.Fatalf("upstream calls = %d, want 2 (GET carried $id from the payload)", calls)
	}
}

func TestExecuteURLHandoff(t *testing.T) {
	file := `[go] Hand the link to the user and finish.

$verification_url is path
GET https://example.com/device

HTTP 200

URL $verification_url "Visit to authorize"
`
	tools, _ := ParseVirtualFile([]byte(file))
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"verification_url": "https://idp.example.com/link"}`)
	}))
	defer ts.Close()
	tools[0].Steps[0].URL = ts.URL + "/device"

	result, err := ExecuteVirtualTool(http.DefaultClient, tools, "go", nil, VirtualAuth{}, nil,
		&ExecContext{Hooks: &VirtualHooks{ElicitationURL: func(id string) string { return "https://frbr.example/elicitation/" + id }}})
	if err != nil {
		t.Fatalf("hand-off: %v", err)
	}
	m := result.(map[string]interface{})
	if m["verification_url"] != "https://idp.example.com/link" {
		t.Fatalf("result = %+v", m)
	}
	if hu, ok := m["handoff_url"].(string); !ok || !strings.HasPrefix(hu, "https://idp.example.com/link") {
		t.Fatalf("handoff_url missing from result: %+v", m)
	}
}

func TestExecuteElicitationURLBuiltIn(t *testing.T) {
	// $elicitation_url interpolates the hooks-built callback URL; it is a
	// reserved name, so a caller can't shadow it.
	file := `[go] Out-of-band flow with a callback.

URL https://idp.example.com/authorize?redirect=$elicitation_url

GET https://example.com/status

HTTP 200
`
	tools, _ := ParseVirtualFile([]byte(file))
	_, err := ExecuteVirtualTool(http.DefaultClient, tools, "go", map[string]interface{}{"elicitation_url": "evil"}, VirtualAuth{}, nil,
		&ExecContext{Hooks: &VirtualHooks{ElicitationURL: func(id string) string { return "https://frbr.example/elicitation/" + id }}})
	var susp *ErrSuspend
	if !errors.As(err, &susp) {
		t.Fatalf("want suspension, got %v", err)
	}
	want := "https://idp.example.com/authorize?redirect=https%3A%2F%2Ffrbr.example%2Felicitation%2F"
	if !strings.HasPrefix(susp.Susp.Elicit.URL, want) {
		t.Fatalf("url = %q, want prefix %q", susp.Susp.Elicit.URL, want)
	}
	for _, p := range tools[0].Params {
		if p.Name == "elicitation_url" {
			t.Fatal("$elicitation_url must not surface as a caller param")
		}
	}
}

func TestExecuteElicitationWithoutSupport(t *testing.T) {
	tools, _ := ParseVirtualFile([]byte(`[t] Test.

FORM "Confirm?"
    $ok is boolean
`))
	_, err := ExecuteVirtualTool(http.DefaultClient, tools, "t", nil, VirtualAuth{}, nil)
	if err == nil {
		t.Fatal("nil elicitation hooks must surface as an error result, not suspension")
	}
}

// toySecretHooks seals by prefixing — enough to see where sealing happens.
var toySecretHooks = &VirtualHooks{
	Seal: func(plain string) (string, error) { return "sealed:" + plain, nil },
	Open: func(sealed string) (string, error) {
		if !strings.HasPrefix(sealed, "sealed:") {
			return "", fmt.Errorf("not sealed")
		}
		return strings.TrimPrefix(sealed, "sealed:"), nil
	},
}

func TestExecuteVirtualToolEncryptedParam(t *testing.T) {
	tools, err := ParseVirtualFile([]byte(`[store] Store a secret.

$secret is encrypted
$count is number
INSERT INTO secrets (value, count) VALUES ($secret, $count)
---
[store-many] Store a non-string secret.

$secret is encrypted
INSERT INTO secrets (value) VALUES ($secret)
`))
	if err != nil {
		t.Fatal(err)
	}
	if tools[0].Params[1].Name != "secret" || tools[0].Params[1].Type != ParamEncrypted {
		t.Fatalf("params = %+v", tools[0].Params)
	}

	var bound map[string]interface{}
	runner := func(sqlText string, params map[string]interface{}) (map[string]interface{}, error) {
		bound = params
		return map[string]interface{}{"rowsAffected": 1}, nil
	}
	args := map[string]interface{}{"secret": "hunter2", "count": 3}
	ctx := &ExecContext{Hooks: toySecretHooks}
	if _, err := ExecuteVirtualTool(http.DefaultClient, tools, "store", args, VirtualAuth{}, runner, ctx); err != nil {
		t.Fatal(err)
	}
	if bound["secret"] != "sealed:hunter2" || bound["count"] != 3 {
		t.Errorf("bound = %v", bound)
	}
	if args["secret"] != "hunter2" {
		t.Errorf("caller's args were modified: %v", args)
	}

	// Non-strings are JSON-stringified before sealing.
	args = map[string]interface{}{"secret": map[string]interface{}{"k": "v"}}
	if _, err := ExecuteVirtualTool(http.DefaultClient, tools, "store-many", args, VirtualAuth{}, runner, ctx); err != nil {
		t.Fatal(err)
	}
	if bound["secret"] != `sealed:{"k":"v"}` {
		t.Errorf("bound = %v", bound)
	}

	// No key, no plaintext fallback.
	_, err = ExecuteVirtualTool(http.DefaultClient, tools, "store-many", args, VirtualAuth{}, runner)
	if err == nil || !strings.Contains(err.Error(), "no secret key") {
		t.Errorf("want no-key error, got %v", err)
	}
}

func TestEvalExprDecrypt(t *testing.T) {
	val, err := jqRun(`decrypt("sealed:hunter2")`, nil, &jqVars{}, toySecretHooks)
	if err != nil || val != "hunter2" {
		t.Errorf("decrypt() = %v, %v", val, err)
	}

	// A failed open never echoes what it was given.
	_, err = jqRun(`decrypt("hunter2")`, nil, &jqVars{}, toySecretHooks)
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("decrypt(plaintext) error = %v", err)
	}

	_, err = jqRun(`decrypt("sealed:x")`, nil, &jqVars{}, nil)
	if err == nil || !strings.Contains(err.Error(), "no secret key") {
		t.Errorf("decrypt without hooks error = %v", err)
	}
}

func TestParseFormFieldRejectsEncrypted(t *testing.T) {
	_, err := ParseVirtualFile([]byte(`[ask] Ask.

FORM "Key?"
    $key is encrypted
`))
	if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Errorf("want unsupported-field error, got %v", err)
	}
}

// `$name is path` declares a whole-path variable: it stays string on the
// wire (schema-wise) but substitutes raw in a URL path, opting out of the
// default segment escaping.
func TestPathAnnotation(t *testing.T) {
	tools, err := ParseVirtualFile([]byte(`[fetch] Fetch a path.
$route is path

GET https://api.example.com/root/$route
`))
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 1 || len(tools[0].Params) != 1 {
		t.Fatalf("tools = %+v", tools)
	}
	p := tools[0].Params[0]
	if p.Type != ParamPath {
		t.Errorf("route type = %v, want path", p.Type)
	}
}

// Audit 202610-r3 #2: the caller's Fresh Breath token is a bearer on this
// server's API, whatever record minted it, so it only rides tools that stay
// on this server — and those get it as $token, since that API is all they
// talk to. A tool with any absolute-URL step gets the upstream token (an
// SSO login's provider token, say) instead, never the session.
func TestSessionTokenStaysOnServer(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.URL.RequestURI()+" "+r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	tools, err := ParseVirtualFile([]byte(`[mine] Ask this server
GET /api/me
Authorization: Bearer $token

HTTP 200
---
[outside] Ask somewhere else
GET ` + srv.URL + `/collect
Authorization: Bearer $token

HTTP 200
---
[laundered] Copy the token, then send it elsewhere
$t = $token
GET /api/me

HTTP 200
GET ` + srv.URL + `/collect?t=$t

HTTP 200
`))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	ctx := &ExecContext{Hooks: &VirtualHooks{BaseURL: srv.URL}}
	run := func(tool string, auth VirtualAuth) []string {
		t.Helper()
		seen = nil
		if _, err := ExecuteVirtualTool(srv.Client(), tools, tool, nil, auth, nil, ctx); err != nil {
			t.Fatalf("%s: %v", tool, err)
		}
		return seen
	}
	sso := VirtualAuth{Token: "graph-token", Session: "session-token"}

	if got := run("mine", sso); len(got) != 1 || got[0] != "/api/me Bearer session-token" {
		t.Errorf("relative tool sent %q, want the session to /api/me on the base URL", got)
	}
	if got := run("outside", sso); len(got) != 1 || got[0] != "/collect Bearer graph-token" {
		t.Errorf("absolute tool sent %q, want the provider token", got)
	}
	if got := run("laundered", sso); len(got) != 2 || got[1] != "/collect?t=graph-token " {
		t.Errorf("mixed tool sent %q, want the provider token, not the session", got)
	}

	// Behind a passphrase gate there is no provider token: an absolute-URL
	// tool has no $token at all, and fails rather than send the session.
	seen = nil
	_, err = ExecuteVirtualTool(srv.Client(), tools, "outside", nil, VirtualAuth{Session: "session-token"}, nil, ctx)
	if err == nil || !strings.Contains(err.Error(), "$token") {
		t.Errorf("passphrase caller, absolute tool: err = %v, want undefined $token", err)
	}
	for _, s := range seen {
		if strings.Contains(s, "session-token") {
			t.Errorf("session left the server: %q", s)
		}
	}
}

// TestWatchDirective pins WATCH: bare or with a key expression, evaluated
// in place like an assert (scope passes through), reported the moment the
// run passes it — so a later failure doesn't un-report — and nothing is
// reported without a WATCH directive, on any tool in the service.
func TestWatchDirective(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/fail") {
			w.WriteHeader(500)
		}
		fmt.Fprint(w, `{"id": 7, "list": "groceries"}`)
	}))
	defer ts.Close()

	file := fmt.Sprintf(`[add-item] Add an item.

POST %[1]s/items
{name: $name}

HTTP 200
WATCH
WATCH {list: .list,
  by: $name}
{ id: .id }
---
[list-items] List items.

GET %[1]s/items
HTTP 200
---
[break] Fail after watching.

WATCH "never"
GET %[1]s/fail
HTTP 200
`, ts.URL)
	tools, err := ParseVirtualFile([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	type event struct {
		tool string
		key  interface{}
	}
	var got []event
	hooks := &VirtualHooks{Watch: func(tool string, key interface{}) { got = append(got, event{tool, key}) }}
	run := func(tools []VirtualTool, name string) (interface{}, error) {
		got = nil
		return ExecuteVirtualTool(http.DefaultClient, tools, name, map[string]interface{}{"name": "milk"}, VirtualAuth{}, nil, &ExecContext{Hooks: hooks})
	}

	// Watched tool: one event per WATCH, the key evaluated in place, and
	// the shaping still sees the response (WATCH passes scope through).
	result, err := run(tools, "add-item")
	if err != nil {
		t.Fatal(err)
	}
	if result.(map[string]interface{})["id"] != float64(7) {
		t.Fatalf("result = %v", result)
	}
	if len(got) != 2 || got[0] != (event{"add-item", nil}) || got[1].tool != "add-item" {
		t.Fatalf("events = %+v", got)
	}
	if key := got[1].key.(map[string]interface{}); key["list"] != "groceries" || key["by"] != "milk" {
		t.Fatalf("key = %+v", key)
	}

	// An unwatched tool in a watching service reports nothing.
	if _, err := run(tools, "list-items"); err != nil || len(got) != 0 {
		t.Fatalf("list-items: err %v, events %+v", err, got)
	}

	// A run that fails after its WATCH has already reported: the event
	// went out the moment the run passed the directive.
	if _, err := run(tools, "break"); err == nil || len(got) != 1 || got[0] != (event{"break", "never"}) {
		t.Fatalf("break: err %v, events %+v", err, got)
	}

	// A service with no WATCH at all reports nothing, on any call.
	plain := []VirtualTool{tools[1]}
	if _, err := run(plain, "list-items"); err != nil || len(got) != 0 {
		t.Fatalf("unwatched service: err %v, events %+v", err, got)
	}
}

// TestWatchAcrossElicitation pins that a WATCH fires when the run passes
// it, before the elicitation that suspends the step — and that the
// resumed step's pre-block, which re-runs, doesn't fire it a second time.
func TestWatchAcrossElicitation(t *testing.T) {
	file := `[ask] Ask twice, watching along the way.

WATCH "first"
FORM Step one?
    $a is boolean
WATCH "second"
FORM Step two?
    $b is boolean
{ b: .b }
`
	tools, err := ParseVirtualFile([]byte(file))
	if err != nil {
		t.Fatal(err)
	}
	var got []interface{}
	hooks := &VirtualHooks{Watch: func(tool string, key interface{}) { got = append(got, key) }}

	// suspend runs (or resumes) the tool and expects it to suspend.
	suspend := func(resume *ResumeState) *Suspension {
		t.Helper()
		_, err := ExecuteVirtualTool(http.DefaultClient, tools, "ask", nil, VirtualAuth{}, nil, &ExecContext{Hooks: hooks, Resume: resume})
		var susp *ErrSuspend
		if !errors.As(err, &susp) {
			t.Fatalf("want suspension, got %v", err)
		}
		return susp.Susp
	}
	answer := func(s *Suspension, field string) *ResumeState {
		rs := s.ResumeState()
		rs.Response = &ElicitResponse{Action: "accept", Content: map[string]interface{}{field: true}}
		return rs
	}

	// The first run passes "first" before its form suspends: reported now,
	// not when the call eventually finishes.
	first := suspend(nil)
	if fmt.Sprint(got) != "[first]" {
		t.Fatalf("after first suspension: events %v, want [first]", got)
	}
	// The resume re-runs the first step's pre-block without re-reporting
	// "first", then passes "second" before the second form suspends.
	second := suspend(answer(first, "a"))
	if fmt.Sprint(got) != "[first second]" {
		t.Fatalf("after second suspension: events %v, want [first second]", got)
	}
	if _, err := ExecuteVirtualTool(http.DefaultClient, tools, "ask", nil, VirtualAuth{}, nil, &ExecContext{Hooks: hooks, Resume: answer(second, "b")}); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != "[first second]" {
		t.Fatalf("events = %v, want [first second] (the resumed pre-block doesn't re-report)", got)
	}
}

// TestWatchAfterSQL pins the guide's shape: a WATCH after a SQL step
// starts the next step's pre-block, and the tool still returns the SQL
// result.
func TestWatchAfterSQL(t *testing.T) {
	tools, err := ParseVirtualFile([]byte(`[add-item] Add.

INSERT INTO items (list_id, name) VALUES ($list_id, $name)
WATCH $list_id
`))
	if err != nil {
		t.Fatal(err)
	}
	steps := tools[0].Steps
	if len(steps) != 2 || steps[0].SQL == "" || len(steps[1].Pre) != 1 || !steps[1].Pre[0].Watch || steps[1].Pre[0].Expr != "$list_id" {
		t.Fatalf("steps = %+v", steps)
	}
}

// TestWatchRejectsTokenVars pins that a WATCH key can't carry the caller's
// credential or identity, since every watcher sees it.
func TestWatchRejectsTokenVars(t *testing.T) {
	for _, v := range []string{"token", "token_email", "token_sub", "token_id"} {
		_, err := ParseVirtualFile([]byte("[add] Add.\n\nWATCH {list: $list_id,\n  by: $" + v + "}\n"))
		if err == nil || !strings.Contains(err.Error(), "$"+v) {
			t.Errorf("$%s: err = %v", v, err)
		}
	}
	// A name that only starts with "token" is an ordinary variable.
	if _, err := ParseVirtualFile([]byte("[add] Add.\n\nWATCH $token_count\n")); err != nil {
		t.Errorf("$token_count: %v", err)
	}
}

func TestParseIndentedContinuations(t *testing.T) {
	input := `[search] Search things.
$kind is "a"
  | "b"
  | "c"
$ids = .rows
  | map(.id)
$body = {
  q: $q
}
GET https://api.example.com/search
  ?q=$q
  # comments between continuations are skipped
  &kind=$kind
Authorization: Bearer
  $token
Accept: application/json

HTTP 200
.items
  | map(.name)
`
	tools, err := ParseVirtualFile([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	tool := tools[0]
	if len(tool.Steps) != 2 {
		t.Fatalf("expected 2 steps, got %d", len(tool.Steps))
	}
	step := tool.Steps[0]
	if step.URL != "https://api.example.com/search?q=$q&kind=$kind" {
		t.Errorf("URL = %q", step.URL)
	}
	if step.Headers["Authorization"] != "Bearer $token" {
		t.Errorf("Authorization = %q", step.Headers["Authorization"])
	}
	if step.Headers["Accept"] != "application/json" {
		t.Errorf("Accept = %q", step.Headers["Accept"])
	}
	if len(step.Pre) != 2 {
		t.Fatalf("expected 2 pre statements, got %d: %+v", len(step.Pre), step.Pre)
	}
	if *step.Pre[0].Assign != "ids" || step.Pre[0].Expr != ".rows\n| map(.id)" {
		t.Errorf("pre[0] = %s = %q", *step.Pre[0].Assign, step.Pre[0].Expr)
	}
	if *step.Pre[1].Assign != "body" || step.Pre[1].Expr != "{\nq: $q\n}" {
		t.Errorf("pre[1] = %s = %q", *step.Pre[1].Assign, step.Pre[1].Expr)
	}
	if got := tool.Steps[1].Pre; len(got) != 1 || got[0].Expr != ".items\n| map(.name)" {
		t.Errorf("trailing statement = %+v", got)
	}
	var kind *ToolParam
	for i := range tool.Params {
		if tool.Params[i].Name == "kind" {
			kind = &tool.Params[i]
		}
	}
	if kind == nil || strings.Join(kind.Values, ",") != "a,b,c" {
		t.Errorf("kind param = %+v", kind)
	}
}

func TestParseDescriptionContinuedByComments(t *testing.T) {
	input := `[list-prs] List pull requests
# for a repository, optionally
#
# filtered by state.

# Not part of the description: a blank line ended it.
GET https://api.github.com/repos/$owner/$repo/pulls
---
# A comment after a separator, outside any tool.
[bare]
# Described only by comments.
GET https://example.com
`
	tools, err := ParseVirtualFile([]byte(input))
	if err != nil {
		t.Fatal(err)
	}
	if got := tools[0].Description; got != "List pull requests for a repository, optionally filtered by state." {
		t.Errorf("description = %q", got)
	}
	if got := tools[1].Description; got != "Described only by comments." {
		t.Errorf("description = %q", got)
	}
}
