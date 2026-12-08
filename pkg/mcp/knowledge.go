package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"

	mcpgo "github.com/mark3labs/mcp-go/mcp"
	mcpserver "github.com/mark3labs/mcp-go/server"
)

const (
	knowledgeToolName        = "knowledge_answer_question"
	knowledgeGetPageToolName = "knowledge_get_page"
	defaultPlatformBaseURL   = "https://app.escape.tech"
	knowledgePlatformBaseEnv = "PLATFORM_BASE_URL"
	knowledgeDocsIndexEnv    = "DOCS_SEARCH_INDEX_URL"
	knowledgeDocsSiteEnv     = "DOCS_SITE_URL"
	knowledgeDefaultLimit    = 5
	knowledgeMaxLimit        = 8

	// platformLinkLimit caps how many curated platform deep links the
	// knowledge tool surfaces per answer. The selector returns these in
	// score order; more than 3 dilutes the actionable CTA.
	platformLinkLimit = 3
)

// KnowledgeToolNames are the documentation tools RegisterKnowledgeTools adds.
// Guidance may name these; it may not invent others.
func KnowledgeToolNames() []string {
	return []string{knowledgeToolName, knowledgeGetPageToolName}
}

// KnowledgeOptions configures the answer_question tool. Zero-value fields
// fall back to the production defaults (docs.escape.tech, app.escape.tech).
type KnowledgeOptions struct {
	DocsSiteURL     string
	DocsIndexURL    string
	PlatformBaseURL string
	DocsTTL         int64
}

// RegisterKnowledgeTools registers the knowledge_answer_question and
// knowledge_get_page tools on the given server.
func RegisterKnowledgeTools(server *mcpserver.MCPServer, opts KnowledgeOptions) error {
	docsSite := firstNonEmpty(opts.DocsSiteURL, firstNonEmpty(os.Getenv(knowledgeDocsSiteEnv), defaultDocsSiteURL))
	docsIndex := firstNonEmpty(opts.DocsIndexURL, firstNonEmpty(os.Getenv(knowledgeDocsIndexEnv), defaultDocsSearchIndexURL))
	platformBase := firstNonEmpty(opts.PlatformBaseURL, firstNonEmpty(os.Getenv(knowledgePlatformBaseEnv), defaultPlatformBaseURL))

	index := NewDocsSearchIndex(DocsSearchIndexOptions{
		DocsSiteURL:    docsSite,
		SearchIndexURL: docsIndex,
	})

	selector, err := NewPlatformLinkSelector(platformBase)
	if err != nil {
		return fmt.Errorf("build platform link selector: %w", err)
	}

	tool := mcpgo.NewTool(
		knowledgeToolName,
		mcpgo.WithDescription(
			"Answer Escape product/documentation questions and return authoritative docs/platform links. "+
				"Call this for any conceptual, how-to, setup, troubleshooting, or link-request question before replying. "+
				"Results include links and short snippets; call knowledge_get_page with a result URL to read the full page.",
		),
		mcpgo.WithString(
			"question",
			mcpgo.Required(),
			mcpgo.Description("Customer or internal question to answer."),
		),
		mcpgo.WithString(
			"topic",
			mcpgo.Description("Optional category hint (for example: sso, scan, asm, mcp)."),
		),
		mcpgo.WithNumber(
			"limit",
			mcpgo.Description("Maximum number of documentation matches to return."),
		),
		// Read-only lookup: the default annotations (destructive=true) discourage
		// reasoning models (DEEPSEEKV32 etc.) from calling the tool even when
		// the system prompt explicitly asks them to.
		mcpgo.WithReadOnlyHintAnnotation(true),
		mcpgo.WithDestructiveHintAnnotation(false),
		mcpgo.WithIdempotentHintAnnotation(true),
		mcpgo.WithOpenWorldHintAnnotation(false),
	)

	registerTool(server, tool, buildKnowledgeHandler(index, selector, docsSite, platformBase))
	registerTool(server, buildKnowledgeGetPageTool(), buildKnowledgeGetPageHandler(index))

	return nil
}

func buildKnowledgeGetPageTool() mcpgo.Tool {
	return mcpgo.NewTool(
		knowledgeGetPageToolName,
		mcpgo.WithDescription(
			"Fetch the full Markdown of an Escape documentation page, including code blocks and configuration examples. "+
				"Use after knowledge_answer_question when the short snippets are not enough: "+
				"pass the page URL (or path) from one of its results.",
		),
		mcpgo.WithString(
			"url",
			mcpgo.Required(),
			mcpgo.Description(
				"Docs page URL or path returned by knowledge_answer_question, e.g. "+
					"https://docs.escape.tech/documentation/platform/private-location/ or /documentation/platform/private-location/. "+
					"Anchors (#section) are ignored; the whole page is returned.",
			),
		),
		mcpgo.WithReadOnlyHintAnnotation(true),
		mcpgo.WithDestructiveHintAnnotation(false),
		mcpgo.WithIdempotentHintAnnotation(true),
		mcpgo.WithOpenWorldHintAnnotation(false),
	)
}

func buildKnowledgeGetPageHandler(index *DocsSearchIndex) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, request mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		if _, err := AuthFromContext(ctx); err != nil {
			return mcpgo.NewToolResultError(err.Error()), nil
		}

		target := strings.TrimSpace(request.GetString("url", ""))
		if target == "" {
			return mcpgo.NewToolResultError(
				`Invalid input. Expected {"url":"https://docs.escape.tech/... or /documentation/..."}.`,
			), nil
		}

		page, err := index.GetPage(ctx, target)
		if errors.Is(err, ErrDocsPageNotFound) {
			return mcpgo.NewToolResultError(fmt.Sprintf(
				"No documentation page found for %q. Call knowledge_answer_question first and pass a URL from its results.",
				target,
			)), nil
		}

		if err != nil {
			return mcpgo.NewToolResultError(fmt.Sprintf(
				"Failed to load the documentation page for %q: %v", target, err,
			)), nil
		}

		lines := []string{
			"# " + page.Title,
			page.URL,
			"",
			page.Text,
		}
		if page.Truncated {
			lines = append(lines, "", fmt.Sprintf("[page truncated at %d characters]", maxDocsPageChars))
		}

		if len(page.Unread) > 0 {
			lines = append(lines, "", "Sections not shown, read one with its URL:")
			for _, section := range page.Unread {
				lines = append(lines, fmt.Sprintf("- %s: %s", section.Title, section.URL))
			}
		}

		payload := map[string]any{
			"title":     page.Title,
			"url":       page.URL,
			"text":      page.Text,
			"truncated": page.Truncated,
			"unread":    page.Unread,
		}

		return mcpgo.NewToolResultStructured(payload, strings.Join(lines, "\n")), nil
	}
}

func buildKnowledgeHandler(
	index *DocsSearchIndex,
	selector *PlatformLinkSelector,
	docsSite string,
	platformBase string,
) mcpserver.ToolHandlerFunc {
	return func(ctx context.Context, request mcpgo.CallToolRequest) (*mcpgo.CallToolResult, error) {
		if _, err := AuthFromContext(ctx); err != nil {
			return mcpgo.NewToolResultError(err.Error()), nil
		}

		question := strings.TrimSpace(request.GetString("question", ""))
		if question == "" {
			return mcpgo.NewToolResultError(
				`Invalid input. Expected {"question":"...","topic"?: "...","limit"?: number}.`,
			), nil
		}

		topic := strings.TrimSpace(request.GetString("topic", ""))
		limit := int(request.GetFloat("limit", float64(knowledgeDefaultLimit)))
		if limit < 1 {
			limit = knowledgeDefaultLimit
		}

		if limit > knowledgeMaxLimit {
			limit = knowledgeMaxLimit
		}

		query := question
		if topic != "" {
			query = topic + " " + question
		}

		docsQuery := BuildDocsQuery(query)
		intent := DetectLinkIntent(query)

		// loadDocs returns (matches, indexUnavailable). indexUnavailable=true
		// only when index.Search itself errored (network/decoding failure);
		// "no matches found" returns (nil, false). The fallback formatter
		// reads this signal so the user knows the difference between
		// "we have no relevant docs" and "we couldn't reach the docs index".
		loadDocs := func() ([]KnowledgeSearchResult, bool) {
			if docsQuery == "" {
				return nil, false
			}

			matches, err := index.Search(ctx, docsQuery, limit)
			if err != nil {
				log.Printf("WARN knowledge_answer_question: docs index search failed: %v", err)
				return nil, true
			}

			return matches, false
		}

		// Selector context: query + docs titles ONLY. Snippets contaminate the
		// token bag with vocabulary from the docs body ("create", "deploy",
		// "install", ...), which drags in irrelevant routes like /asm/create/
		// for a "what is a private location" question.
		platformContextFrom := func(matches []KnowledgeSearchResult) string {
			parts := make([]string, 0, 1+len(matches))
			parts = append(parts, query)
			for _, match := range matches {
				parts = append(parts, match.Title)
			}

			return strings.Join(parts, " ")
		}

		if intent.ExplicitLinkRequest && intent.Target != LinkTargetNone {
			var docsMatches []KnowledgeSearchResult
			if intent.Target == LinkTargetDocs || intent.Target == LinkTargetBoth {
				docsMatches, _ = loadDocs()
			}

			var platformLinks []PlatformLink
			if intent.Target == LinkTargetPlatform || intent.Target == LinkTargetBoth {
				platformLinks = selector.Select(platformContextFrom(docsMatches), platformLinkLimit)
			}

			return formatDirectedLinkResult(
				question, intent, docsMatches, platformLinks, docsSite, docsQuery, platformBase,
			), nil
		}

		matches, indexUnavailable := loadDocs()
		if len(matches) == 0 {
			return formatFallbackResult(
				question, selector.Select(query, platformLinkLimit), docsSite, docsQuery, platformBase, indexUnavailable,
			), nil
		}

		platformLinks := selector.Select(platformContextFrom(matches), platformLinkLimit)

		return formatGeneralResult(question, platformLinks, matches), nil
	}
}

func formatDirectedLinkResult(
	question string,
	intent LinkIntent,
	docsMatches []KnowledgeSearchResult,
	platformLinks []PlatformLink,
	docsSite string,
	docsQuery string,
	platformBase string,
) *mcpgo.CallToolResult {
	lines := prependPrimaryPlatformCTA([]string{"Question: " + question}, platformLinks)

	if intent.Target == LinkTargetDocs || intent.Target == LinkTargetBoth {
		appendDocumentationLinks(&lines, docsMatches, docsSite, docsQuery)
	}

	if intent.Target == LinkTargetPlatform || intent.Target == LinkTargetBoth {
		appendPlatformLinks(&lines, platformLinks, platformBase)
	}

	payload := map[string]any{
		"question":      question,
		"docsMatches":   docsMatches,
		"platformLinks": platformLinks,
		"primaryPlatformLink": func() any {
			if len(platformLinks) == 0 {
				return nil
			}

			return platformLinks[0]
		}(),
	}

	return mcpgo.NewToolResultStructured(payload, strings.Join(lines, "\n"))
}

func formatFallbackResult(
	question string,
	platformLinks []PlatformLink,
	docsSite string,
	docsQuery string,
	platformBase string,
	indexUnavailable bool,
) *mcpgo.CallToolResult {
	lead := "I could not find strong documentation matches right now."
	if indexUnavailable {
		lead = "The documentation search index is temporarily unreachable; I am falling back to top-level links."
	}

	lines := []string{
		"Question: " + question,
		"",
		lead,
		"Try rephrasing with product terms (for example: scans, profiles, asm, api).",
		fmt.Sprintf("Docs home: [Documentation home](%s)", docsHomeURL(docsSite)),
	}
	if docsQuery != "" {
		lines = append(lines, fmt.Sprintf("Docs search: [Documentation search](%s)", docsSearchURL(docsSite, docsQuery)))
	}

	appendPlatformLinks(&lines, platformLinks, platformBase)

	payload := map[string]any{
		"question":         question,
		"docsMatches":      []KnowledgeSearchResult{},
		"platformLinks":    platformLinks,
		"fallback":         true,
		"indexUnavailable": indexUnavailable,
	}

	return mcpgo.NewToolResultStructured(payload, strings.Join(lines, "\n"))
}

func formatGeneralResult(
	question string,
	platformLinks []PlatformLink,
	matches []KnowledgeSearchResult,
) *mcpgo.CallToolResult {
	lines := prependPrimaryPlatformCTA([]string{"Question: " + question}, platformLinks)
	lines = append(lines, "", fmt.Sprintf("Top documentation matches (%d):", len(matches)))
	for i, match := range matches {
		lines = append(lines, fmt.Sprintf("%d. [%s](%s)", i+1, match.Title, match.URL))
		lines = append(lines, "   "+match.Snippet)
	}

	if len(platformLinks) > 0 {
		lines = append(lines, "", "Relevant platform links:")
		for _, link := range platformLinks {
			lines = append(lines, fmt.Sprintf("- [%s](%s)", link.Label, link.URL))
		}
	}

	lines = append(lines, "",
		"If this requires tenant-specific data, use the CLI-backed tools (for example issues_list or scans_list) "+
			"and call list_capabilities to discover the rest; combine their results with these docs. "+
			"Use knowledge_get_page with a result URL to read any page above in full.")

	payload := map[string]any{
		"question":      question,
		"docsMatches":   matches,
		"platformLinks": platformLinks,
		"primaryPlatformLink": func() any {
			if len(platformLinks) == 0 {
				return nil
			}

			return platformLinks[0]
		}(),
	}

	return mcpgo.NewToolResultStructured(payload, strings.Join(lines, "\n"))
}

// prependPrimaryPlatformCTA inserts an explicit "Open in Escape platform"
// line immediately after the Question header so the LLM cannot miss the
// primary actionable URL when it summarises the tool result. The Copilot
// system prompt tells the LLM to render URLs as clickable markdown; giving
// the link its own top-level heading dramatically raises the odds that it
// makes it into the final answer.
func prependPrimaryPlatformCTA(lines []string, platformLinks []PlatformLink) []string {
	if len(platformLinks) == 0 {
		return lines
	}

	primary := platformLinks[0]
	cta := fmt.Sprintf("Open in Escape platform: [%s](%s)", primary.Label, primary.URL)

	return append(lines, "", cta)
}

func appendDocumentationLinks(lines *[]string, matches []KnowledgeSearchResult, docsSite, docsQuery string) {
	*lines = append(*lines, "", "Documentation links:")
	if len(matches) > 0 {
		for i, match := range matches {
			*lines = append(*lines, fmt.Sprintf("%d. [%s](%s)", i+1, match.Title, match.URL))
		}

		return
	}

	*lines = append(*lines, fmt.Sprintf("1. [Documentation home](%s)", docsHomeURL(docsSite)))
	if docsQuery != "" {
		*lines = append(*lines, fmt.Sprintf("2. [Documentation search](%s)", docsSearchURL(docsSite, docsQuery)))
	}
}

func appendPlatformLinks(lines *[]string, platformLinks []PlatformLink, platformBase string) {
	*lines = append(*lines, "", "Platform links:")
	if len(platformLinks) > 0 {
		for i, link := range platformLinks {
			*lines = append(*lines, fmt.Sprintf("%d. [%s](%s)", i+1, link.Label, link.URL))
		}

		return
	}

	*lines = append(*lines, fmt.Sprintf("1. [Escape platform](%s)", ensureTrailingSlash(platformBase)))
}

func docsHomeURL(docsSite string) string {
	if base, err := url.Parse(docsSite); err == nil {
		return base.ResolveReference(&url.URL{Path: "/documentation/"}).String()
	}

	return strings.TrimRight(docsSite, "/") + "/documentation/"
}

func docsSearchURL(docsSite, query string) string {
	base, err := url.Parse(docsSite)
	if err != nil {
		return strings.TrimRight(docsSite, "/") + "/documentation/?q=" + url.QueryEscape(query)
	}

	ref := &url.URL{Path: "/documentation/", RawQuery: "q=" + url.QueryEscape(query)}

	return base.ResolveReference(ref).String()
}

func ensureTrailingSlash(value string) string {
	if strings.HasSuffix(value, "/") {
		return value
	}

	return value + "/"
}

// Encode helper kept here so we don't pull the json package for formatting.
// Defer to encoding/json if we ever need more complex formatting.
var _ = json.Marshal
