package server

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"poggers.institute/freshbreath/internal/db"
)

// toolNamesViaInMemory connects an in-memory MCP client to mcps and
// returns the names advertised by tools/list. This is the only way to
// read a *mcp.Server's registered tools, since the SDK keeps them
// unexported.
func toolNamesViaInMemory(t *testing.T, mcps *mcp.Server) []string {
	t.Helper()
	ctx := context.Background()
	t1, t2 := mcp.NewInMemoryTransports()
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

	// The initialize handshake happens implicitly during Connect.
	res, err := cs.ListTools(ctx, &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	names := make([]string, 0, len(res.Tools))
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	return names
}

func TestCentralMCPToolsPerRole(t *testing.T) {
	srv := newTestServer(t)

	// The full admin-API tool surface (42 tools) bucketed by minimum role.
	// Mirrors the HTTP routes in handler.go's requireAnyRole groups.
	allAppTools := []string{
		"list_apps", "get_app", "get_app_services", // all-roles
		"list_app_files", "search_app_files", "read_app_files", "write_app_files", "delete_app_file", "deploy_app", // all-roles; writes and deploys gated per call
	}
	// get_app_members is admin+ with the other member tools: the roster is
	// not shown to members, on MCP any more than in the panel.
	allAppManageTools := []string{"update_app", "delete_app", "get_app_members", "set_app_members"}
	allAppCreateTools := []string{"create_app", "set_app_services"}                                                                                                         // Member+; core holds a Member to their hosts and services
	allServiceTools := []string{"list_services", "get_service", "get_service_apps", "list_service_files", "read_service_file", "write_service_file", "delete_service_file"} // all-roles; files gated per service
	allServiceManageTools := []string{"create_service", "update_service", "delete_service", "set_service_members"}
	allUserTools := []string{"list_users", "get_user", "create_user", "update_user", "delete_user", "get_user_apps", "set_user_apps", "get_user_ssh_key", "generate_user_ssh_key", "delete_user_ssh_key", "create_user_passphrase_link"}
	allAuthTools := []string{"list_auth"}
	allAuthManageTools := []string{"create_auth", "update_auth", "delete_auth"}
	allRoleTools := []string{"list_roles"}
	allAuditTools := []string{"list_audit"}
	allPersonalTools := []string{"get_me", "update_me", "get_my_ssh_key", "generate_my_ssh_key", "delete_my_ssh_key", "get_guide"} // available to every authenticated role
	allSettingsTools := []string{"get_settings", "update_settings"}
	allDBTools := []string{"db_list_databases", "db_schema", "db_query", "db_execute"} // all roles; gateDBTarget decides per call

	wantSuperuser := concat(allAppTools, allAppCreateTools, allAppManageTools, allServiceTools, allServiceManageTools, allAuthTools, allAuthManageTools, allUserTools, allRoleTools, allAuditTools, allPersonalTools, allSettingsTools, allDBTools)
	wantAdmin := concat(allAppTools, allAppCreateTools, allAppManageTools, allServiceTools, allServiceManageTools, allAuthTools, allAuthManageTools, allUserTools, allRoleTools, allAuditTools, allPersonalTools, allDBTools)
	wantMember := concat(allAppTools, allAppCreateTools, allServiceTools, allAuthTools, allRoleTools, allAuditTools, allPersonalTools, allDBTools)
	wantReadOnly := concat(allAppTools, allServiceTools, allAuthTools, allRoleTools, allAuditTools, allPersonalTools, allDBTools)

	cases := []struct {
		role     string
		want     []string
		mustHave []string
		mustLack []string
	}{
		{"Superuser", wantSuperuser, []string{"get_settings", "update_settings", "create_app", "delete_user", "list_services", "create_auth", "db_query", "db_execute"}, nil},
		{"Admin", wantAdmin, []string{"create_app", "list_users", "list_services", "delete_service", "create_auth", "delete_auth", "db_query", "db_execute"}, []string{"get_settings", "update_settings"}},
		{"Member", wantMember, []string{"create_app", "set_app_services", "list_apps", "get_app", "get_app_services", "list_services", "list_auth", "write_service_file", "list_roles", "list_audit", "get_me", "update_me", "get_my_ssh_key", "db_query"},
			[]string{"update_app", "delete_app", "get_app_members", "set_app_members", "create_service", "set_service_members", "create_auth", "list_users", "create_user", "delete_user", "create_user_passphrase_link", "get_settings", "update_settings"}},
		{"Read-only", wantReadOnly, []string{"list_apps", "get_me", "list_roles", "list_services", "list_auth", "db_query"},
			[]string{"create_app", "set_app_services", "delete_app", "list_users", "create_auth", "delete_service", "get_settings"}},
	}

	for _, tc := range cases {
		t.Run(tc.role, func(t *testing.T) {
			got := toolNamesViaInMemory(t, srv.buildCentralMCPServerForRole(tc.role))

			for _, name := range tc.want {
				if !slices.Contains(got, name) {
					t.Errorf("%s: missing tool %q", tc.role, name)
				}
			}
			for _, name := range got {
				if !slices.Contains(tc.want, name) {
					t.Errorf("%s: unexpected tool %q", tc.role, name)
				}
			}
			for _, name := range tc.mustHave {
				if !slices.Contains(got, name) {
					t.Errorf("%s: missing expected tool %q", tc.role, name)
				}
			}
			for _, name := range tc.mustLack {
				if slices.Contains(got, name) {
					t.Errorf("%s: should not expose %q to this role", tc.role, name)
				}
			}
		})
	}
}

func TestCentralMCPServerCaching(t *testing.T) {
	srv := newTestServer(t)
	a := srv.centralMCPServerForRole("Admin")
	b := srv.centralMCPServerForRole("Admin")
	if a != b {
		t.Error("centralMCPServerForRole should return the same *mcp.Server for a role on repeated calls")
	}
	su := srv.centralMCPServerForRole("Superuser")
	if su == a {
		t.Error("different roles should yield different servers")
	}
	// Empty role falls back to Read-only (defensive), not a crash.
	ro := srv.centralMCPServerForRole("")
	ro2 := srv.centralMCPServerForRole("Read-only")
	if ro != ro2 {
		t.Error("empty role should fall back to Read-only and hit the same cache entry")
	}
}

func TestRoleInAdminPlus(t *testing.T) {
	cases := map[string]bool{
		"Superuser": true,
		"Admin":     true,
		"Member":    false,
		"Read-only": false,
		"":          false,
	}
	for role, want := range cases {
		if got := roleIn(role, rolesAdminPlus); got != want {
			t.Errorf("roleIn(%q, rolesAdminPlus) = %v, want %v", role, got, want)
		}
	}
}

// concat flattens the given slices into one. (tired of append boilerplate.)
func concat[S ~[]E, E any](ss ...S) S {
	var out S
	for _, s := range ss {
		out = append(out, s...)
	}
	return out
}

// TestCentralMCPDeleteToolsSwitch: turning mcp_delete_tools off hides every
// delete_* tool from tools/list and refuses a direct call, on the already
// cached server; turning it back on restores them.
func TestCentralMCPDeleteToolsSwitch(t *testing.T) {
	srv := newTestServer(t)
	super := &db.User{ID: 1, Role: "Superuser"}
	mcps := srv.centralMCPServerForRole("Superuser")

	if !slices.Contains(toolNamesViaInMemory(t, mcps), "delete_app") {
		t.Fatal("delete_app should be listed by default")
	}

	off := false
	if err := srv.coreUpdateSettings(super, settingsUpdate{McpDeleteTools: &off}); err != nil {
		t.Fatal(err)
	}
	names := toolNamesViaInMemory(t, mcps)
	for _, n := range names {
		if isDeleteTool(n) {
			t.Errorf("%s still listed with delete tools off", n)
		}
	}
	if !slices.Contains(names, "list_apps") {
		t.Error("list_apps should still be listed")
	}
	if v := srv.settingsView()["mcp_delete_tools"]; v != false {
		t.Errorf("settings view mcp_delete_tools = %v", v)
	}

	ctx := context.Background()
	t1, t2 := mcp.NewInMemoryTransports()
	ss, err := mcps.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "v0.0.1"}, nil).Connect(ctx, t2, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "delete_app", Arguments: map[string]any{"id": "1"}})
	if err != nil {
		t.Fatal(err)
	}
	if text := res.Content[0].(*mcp.TextContent).Text; !res.IsError || !strings.Contains(text, "turned off") {
		t.Errorf("delete_app call should be refused while delete tools are off, got %q", text)
	}

	on := true
	if err := srv.coreUpdateSettings(super, settingsUpdate{McpDeleteTools: &on}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(toolNamesViaInMemory(t, mcps), "delete_app") {
		t.Error("delete_app should be listed again once turned back on")
	}
}
