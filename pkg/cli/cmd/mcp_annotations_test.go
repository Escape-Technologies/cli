package cmd

import (
	"encoding/json"
	"strings"
	"testing"

	climcp "github.com/Escape-Technologies/cli/pkg/mcp"
	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

func annotatedSpecs(t *testing.T) map[string]climcp.ToolSpec {
	t.Helper()

	specs, err := buildMCPToolSpecs(rootCmd, CommandSchemaRegistry())
	if err != nil {
		t.Fatalf("buildMCPToolSpecs: %v", err)
	}

	byName := make(map[string]climcp.ToolSpec, len(specs))
	for _, spec := range specs {
		byName[spec.Name] = spec
	}

	return byName
}

func hint(value *bool) string {
	if value == nil {
		return "unset"
	}

	if *value {
		return "true"
	}

	return "false"
}

func TestOpenWorldMCPCommandsExist(t *testing.T) {
	paths := map[string]bool{}
	for _, spec := range annotatedSpecs(t) {
		paths[spec.Path] = true
	}

	for path := range openWorldMCPCommands {
		if !paths[path] {
			t.Errorf("openWorldMCPCommands lists %q, which is not an MCP tool", path)
		}
	}
}

// A new MCP tool must get an explicit behavior. Add its verb to
// mcpVerbBehavior, or its path to destructiveMCPCommands /
// destructiveHintMCPCommands.
func TestEveryMCPToolHasAnnotations(t *testing.T) {
	for name, spec := range annotatedSpecs(t) {
		if classifyMCPCommand(spec.Path) == mcpToolUnclassified {
			t.Errorf("%s (%s) has no MCP behavior: add its verb to mcpVerbBehavior", name, spec.Path)
			continue
		}

		a := spec.Tool.Annotations
		if a.ReadOnlyHint == nil || a.DestructiveHint == nil || a.IdempotentHint == nil || a.OpenWorldHint == nil {
			t.Errorf("%s: missing hints %+v", name, a)
		}

		if spec.Tool.Title == "" || a.Title == "" {
			t.Errorf("%s: missing title", name)
		}
	}
}

func TestConfirmGatedToolsAreDestructive(t *testing.T) {
	for name, spec := range annotatedSpecs(t) {
		if !spec.Destructive {
			continue
		}

		a := spec.Tool.Annotations
		if hint(a.DestructiveHint) != "true" || hint(a.ReadOnlyHint) != "false" {
			t.Errorf("%s is behind confirm but destructive=%s readOnly=%s", name, hint(a.DestructiveHint), hint(a.ReadOnlyHint))
		}
	}
}

func TestMCPToolAnnotations(t *testing.T) {
	specs := annotatedSpecs(t)

	cases := []struct {
		name        string
		readOnly    string
		destructive string
		idempotent  string
		openWorld   string
		confirm     bool
	}{
		// Granting access is as risky as removing it: both are behind the confirm gate.
		{name: "roles_bind", readOnly: "false", destructive: "true", idempotent: "false", confirm: true},
		{name: "roles_create", readOnly: "false", destructive: "true", idempotent: "false", confirm: true},
		{name: "roles_update", readOnly: "false", destructive: "true", idempotent: "false", confirm: true},
		{name: "users_invite", readOnly: "false", destructive: "true", idempotent: "false", openWorld: "true", confirm: true},
		{name: "roles_unbind", readOnly: "false", destructive: "true", idempotent: "false", confirm: true},
		{name: "users_deactivate", readOnly: "false", destructive: "true", idempotent: "false", confirm: true},
		{name: "scans_cancel", readOnly: "false", destructive: "true", idempotent: "false"},
		{name: "issues_list", readOnly: "true", destructive: "false", idempotent: "true"},
		{name: "integrations_jira_projects", readOnly: "true", destructive: "false", idempotent: "true", openWorld: "true"},
		{name: "issues_get", readOnly: "true", destructive: "false", idempotent: "true"},
		{name: "profiles_update", readOnly: "false", destructive: "false", idempotent: "true"},
		{name: "scans_start", readOnly: "false", destructive: "false", idempotent: "false", openWorld: "true"},
		{name: "integrations_test", readOnly: "false", destructive: "false", idempotent: "false", openWorld: "true"},
		{name: "profiles_delete", readOnly: "false", destructive: "true", idempotent: "false", confirm: true},
	}

	for _, tc := range cases {
		spec, ok := specs[tc.name]
		if !ok {
			t.Errorf("missing MCP tool %q", tc.name)
			continue
		}

		a := spec.Tool.Annotations
		got := [3]string{hint(a.ReadOnlyHint), hint(a.DestructiveHint), hint(a.IdempotentHint)}
		want := [3]string{tc.readOnly, tc.destructive, tc.idempotent}
		if got != want {
			t.Errorf("%s: readOnly/destructive/idempotent = %v, want %v", tc.name, got, want)
		}

		wantOpenWorld := tc.openWorld
		if wantOpenWorld == "" {
			wantOpenWorld = "false"
		}

		if got := hint(a.OpenWorldHint); got != wantOpenWorld {
			t.Errorf("%s: openWorld = %s, want %s", tc.name, got, wantOpenWorld)
		}

		if spec.Destructive != tc.confirm {
			t.Errorf("%s: confirm gate = %v, want %v", tc.name, spec.Destructive, tc.confirm)
		}
	}
}

func TestMCPToolTitle(t *testing.T) {
	cases := map[string]string{
		"escape-cli roles bind":                                "Roles: bind",
		"escape-cli issues remediation generate":               "Issues remediation: generate",
		"escape-cli profiles create-ai-pentest":                "Profiles: create AI pentest",
		"escape-cli asm trigger":                               "ASM: trigger",
		"escape-cli me":                                        "Me",
		"escape-cli org-settings scanner-configuration create": "Org settings scanner configuration: create",
	}

	for path, want := range cases {
		if got := mcpToolTitle(path); got != want {
			t.Errorf("mcpToolTitle(%q) = %q, want %q", path, got, want)
		}
	}
}

// Compact stubs are the default tools/list shape: they must carry the same
// title and hints as the full tool.
func TestMCPStubKeepsAnnotations(t *testing.T) {
	spec, ok := annotatedSpecs(t)["roles_bind"]
	if !ok {
		t.Fatal("missing MCP tool roles_bind")
	}

	stub, err := climcp.BuildStubTool(spec)
	if err != nil {
		t.Fatalf("BuildStubTool: %v", err)
	}

	encoded, err := json.Marshal(stub)
	if err != nil {
		t.Fatalf("marshal stub: %v", err)
	}

	var listed struct {
		Title       string               `json:"title"`
		Annotations mcpgo.ToolAnnotation `json:"annotations"`
	}
	if err := json.Unmarshal(encoded, &listed); err != nil {
		t.Fatalf("unmarshal stub: %v", err)
	}

	if listed.Title != "Roles: bind" || hint(listed.Annotations.DestructiveHint) != "true" || hint(listed.Annotations.ReadOnlyHint) != "false" {
		t.Fatalf("stub lost its annotations: %s", strings.TrimSpace(string(encoded)))
	}
}
