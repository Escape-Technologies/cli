package cmd

import (
	"strings"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
)

// mcpToolBehavior is what an MCP tool does to the organization's data. It
// drives the readOnly/destructive/idempotent annotations that MCP clients use
// to decide which calls need the user's approval.
//
// Annotations are hints for clients, not enforcement. The confirm gate
// (destructiveMCPCommands) is unchanged by this file.
type mcpToolBehavior int

const (
	mcpToolUnclassified mcpToolBehavior = iota
	// mcpToolReadOnly reads data and changes nothing.
	mcpToolReadOnly
	// mcpToolWrite adds data or starts work. Calling it twice does it twice.
	mcpToolWrite
	// mcpToolIdempotentWrite sets a state. Calling it twice with the same
	// arguments has no extra effect.
	mcpToolIdempotentWrite
	// mcpToolDestructive deletes data, mutates in bulk, stops work that
	// cannot be resumed, or changes who has access to what.
	mcpToolDestructive
)

// destructiveHintMCPCommands are destructive for clients but are not behind
// the confirm gate. Role and user changes are here because granting access
// is at least as risky for a security team as removing it.
var destructiveHintMCPCommands = map[string]struct{}{
	"escape-cli roles bind":            {},
	"escape-cli roles create":          {},
	"escape-cli roles update":          {},
	"escape-cli users invite":          {},
	"escape-cli scans cancel":          {},
	"escape-cli regression-tests stop": {},
}

// openWorldMCPCommands reach outside Escape: they send traffic to the
// customer's targets, call or read a third-party tool, or email people. Every other
// CLI-backed tool only reads or changes Escape state.
var openWorldMCPCommands = map[string]struct{}{
	"escape-cli asm trigger":                   {},
	"escape-cli authentications start":         {},
	"escape-cli continuous-scans start":        {},
	"escape-cli integrations azure-areas":      {},
	"escape-cli integrations jira-issue-types": {},
	"escape-cli integrations jira-projects":    {},
	"escape-cli integrations repositories":     {},
	"escape-cli integrations sync":             {},
	"escape-cli integrations test":             {},
	"escape-cli issues notify":                 {},
	"escape-cli issues trigger-workflow":       {},
	"escape-cli jobs send-artefacts":           {},
	"escape-cli regression-tests run":          {},
	"escape-cli retests start":                 {},
	"escape-cli scans start":                   {},
	"escape-cli users invite":                  {},
	"escape-cli validations start":             {},
}

// mcpVerbBehavior classifies a command by its last word. A new command with a
// verb missing here fails TestEveryMCPToolHasAnnotations, so each new tool
// gets an explicit decision.
var mcpVerbBehavior = map[string]mcpToolBehavior{
	// Reads.
	"agents":           mcpToolReadOnly,
	"azure-areas":      mcpToolReadOnly,
	"compliance":       mcpToolReadOnly,
	"configuration":    mcpToolReadOnly,
	"coverage":         mcpToolReadOnly,
	"enabled":          mcpToolReadOnly,
	"endpoints":        mcpToolReadOnly,
	"executions":       mcpToolReadOnly,
	"export":           mcpToolReadOnly,
	"funnel":           mcpToolReadOnly,
	"get":              mcpToolReadOnly,
	"get-schema":       mcpToolReadOnly,
	"get-with-events":  mcpToolReadOnly,
	"history":          mcpToolReadOnly,
	"issues":           mcpToolReadOnly,
	"jira-issue-types": mcpToolReadOnly,
	"jira-projects":    mcpToolReadOnly,
	"list":             mcpToolReadOnly,
	"list-activities":  mcpToolReadOnly,
	"logs":             mcpToolReadOnly,
	"me":               mcpToolReadOnly,
	"messages":         mcpToolReadOnly,
	"per-application":  mcpToolReadOnly,
	"problems":         mcpToolReadOnly,
	"read":             mcpToolReadOnly,
	"reasoning":        mcpToolReadOnly,
	"repositories":     mcpToolReadOnly,
	"runs":             mcpToolReadOnly,
	"scenarios":        mcpToolReadOnly,
	"stats":            mcpToolReadOnly,
	"statistics":       mcpToolReadOnly,
	"targets":          mcpToolReadOnly,
	"trends":           mcpToolReadOnly,
	"wait":             mcpToolReadOnly,

	// Additive writes and actions.
	"answer":            mcpToolWrite,
	"bulk-import":       mcpToolWrite,
	"comment":           mcpToolWrite,
	"create":            mcpToolWrite,
	"create-ai-pentest": mcpToolWrite,
	"create-graphql":    mcpToolWrite,
	"create-rest":       mcpToolWrite,
	"create-webapp":     mcpToolWrite,
	"feedback":          mcpToolWrite,
	"generate":          mcpToolWrite,
	"message":           mcpToolWrite,
	"notify":            mcpToolWrite,
	"run":               mcpToolWrite,
	"send-artefacts":    mcpToolWrite,
	"start":             mcpToolWrite,
	"sync":              mcpToolWrite,
	"test":              mcpToolWrite,
	"trigger":           mcpToolWrite,
	"trigger-export":    mcpToolWrite,
	"trigger-workflow":  mcpToolWrite,
	"upload":            mcpToolWrite,

	// Writes that set a state.
	"disable":              mcpToolIdempotentWrite,
	"enable":               mcpToolIdempotentWrite,
	"ignore":               mcpToolIdempotentWrite,
	"pause":                mcpToolIdempotentWrite,
	"rename":               mcpToolIdempotentWrite,
	"reorder":              mcpToolIdempotentWrite,
	"tags":                 mcpToolIdempotentWrite,
	"update":               mcpToolIdempotentWrite,
	"update-configuration": mcpToolIdempotentWrite,

	// Destructive.
	"bulk-delete":   mcpToolDestructive,
	"bulk-update":   mcpToolDestructive,
	"bulk-workflow": mcpToolDestructive,
	"cancel":        mcpToolDestructive,
	"deactivate":    mcpToolDestructive,
	"delete":        mcpToolDestructive,
	"stop":          mcpToolDestructive,
	"unbind":        mcpToolDestructive,
}

func classifyMCPCommand(path string) mcpToolBehavior {
	if isDestructiveMCPCommand(path) {
		return mcpToolDestructive
	}

	if _, ok := destructiveHintMCPCommands[path]; ok {
		return mcpToolDestructive
	}

	words := strings.Fields(path)
	if len(words) == 0 {
		return mcpToolUnclassified
	}

	return mcpVerbBehavior[words[len(words)-1]]
}

// applyMCPToolAnnotations sets the title and behavior hints of a CLI-backed
// tool. An unclassified command keeps the MCP defaults (not read-only,
// destructive), which is the safe side for clients.
func applyMCPToolAnnotations(tool *mcpgo.Tool, path string) {
	title := mcpToolTitle(path)
	tool.Title = title
	tool.Annotations.Title = title

	behavior := classifyMCPCommand(path)
	if behavior == mcpToolUnclassified {
		return
	}

	readOnly := behavior == mcpToolReadOnly
	destructive := behavior == mcpToolDestructive
	idempotent := behavior == mcpToolReadOnly || behavior == mcpToolIdempotentWrite
	_, openWorld := openWorldMCPCommands[path]

	tool.Annotations.ReadOnlyHint = &readOnly
	tool.Annotations.DestructiveHint = &destructive
	tool.Annotations.IdempotentHint = &idempotent
	tool.Annotations.OpenWorldHint = &openWorld
}

var mcpTitleWords = map[string]string{
	"ai":  "AI",
	"asm": "ASM",
}

// mcpToolTitle turns "escape-cli roles bind" into "Roles: bind" and
// "escape-cli issues remediation generate" into "Issues remediation: generate".
func mcpToolTitle(path string) string {
	words := strings.Fields(strings.TrimPrefix(path, "escape-cli "))
	if len(words) == 0 {
		return ""
	}

	humanize := func(word string) string {
		parts := strings.Split(word, "-")
		for i, part := range parts {
			if upper, ok := mcpTitleWords[part]; ok {
				parts[i] = upper
			}
		}

		return strings.Join(parts, " ")
	}

	capitalize := func(text string) string {
		if text == "" {
			return text
		}

		return strings.ToUpper(text[:1]) + text[1:]
	}

	if len(words) == 1 {
		return capitalize(humanize(words[0]))
	}

	group := make([]string, 0, len(words)-1)
	for _, word := range words[:len(words)-1] {
		group = append(group, humanize(word))
	}

	return capitalize(strings.Join(group, " ")) + ": " + humanize(words[len(words)-1])
}
