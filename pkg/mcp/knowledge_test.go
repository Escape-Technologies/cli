package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	mcpserver "github.com/mark3labs/mcp-go/server"
)

func TestStemToken_MatchesTSBehaviour(t *testing.T) {
	t.Parallel()

	cases := []struct {
		in, want string
	}{
		{"Issues", "issue"},
		{"Issue", "issue"},
		{"POLICIES", "policy"},
		{"processes", "process"},
		{"Scans", "scan"},
		{"categories", "category"},
		{"is", "is"},
		{"", ""},
		// "API" with punctuation survives and becomes "api".
		{"API!", "api"},
	}
	for _, tc := range cases {
		got := StemToken(tc.in)
		if got != tc.want {
			t.Errorf("StemToken(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDetectLinkIntent(t *testing.T) {
	t.Parallel()

	cases := []struct {
		query    string
		target   LinkTarget
		explicit bool
	}{
		{"what is a private location?", LinkTargetBoth, true}, // knowledge prefix + knowledge hint → defaults to 'both'
		{"link to the docs", LinkTargetDocs, true},
		{"show me the dashboard", LinkTargetPlatform, false},
		{"give me the platform URL and docs URL", LinkTargetBoth, true},
		{"list my scans", LinkTargetNone, false}, // action prefix
	}
	for _, tc := range cases {
		t.Run(tc.query, func(t *testing.T) {
			got := DetectLinkIntent(tc.query)
			if got.Target != tc.target {
				t.Errorf("target = %q, want %q", got.Target, tc.target)
			}

			if got.ExplicitLinkRequest != tc.explicit {
				t.Errorf("explicit = %v, want %v", got.ExplicitLinkRequest, tc.explicit)
			}
		})
	}
}

func TestBuildDocsQuery_StripsNoise(t *testing.T) {
	t.Parallel()

	got := BuildDocsQuery("Please show me the link to the documentation on SSO")
	// "please", "show", "me", "the", "link", "to", "documentation" all in QUERY_NOISE.
	if !strings.Contains(got, "sso") {
		t.Errorf("expected 'sso' in %q", got)
	}

	if strings.Contains(got, "please") {
		t.Errorf("expected noise words stripped from %q", got)
	}
}

func TestPlatformLinkSelector_MatchesRelevantRoutes(t *testing.T) {
	t.Parallel()

	selector, err := NewPlatformLinkSelector("https://app.escape.tech")
	if err != nil {
		t.Fatalf("NewPlatformLinkSelector: %v", err)
	}

	got := selector.Select("show me the issues dashboard", 3)
	if len(got) == 0 {
		t.Fatalf("expected at least one link for 'issues' query")
	}

	// At least one result should include "issues" in the URL path.
	found := false
	for _, link := range got {
		if strings.Contains(link.URL, "issue") {
			found = true
			break
		}
	}

	if !found {
		t.Fatalf("expected an issues-related link, got %+v", got)
	}
}

func TestPlatformLinkSelector_FindsThePentestingSectionsForPentest(t *testing.T) {
	t.Parallel()

	selector, err := NewPlatformLinkSelector("https://app.escape.tech")
	if err != nil {
		t.Fatalf("NewPlatformLinkSelector: %v", err)
	}

	first := map[string]string{
		"pentest profiles":         "https://app.escape.tech/app-pentesting/profiles/",
		"network pentest profiles": "https://app.escape.tech/network-pentesting/profiles/",
	}
	for query, want := range first {
		got := selector.Select(query, 1)
		if len(got) != 1 || got[0].URL != want {
			t.Errorf("Select(%q) = %+v, want %s first", query, got, want)
		}
	}
}

func TestDocsSearchIndex_SearchScoresMatches(t *testing.T) {
	t.Parallel()

	index := newDocsIndexFixture(t, []rawSearchIndexDoc{
		{Location: "documentation/platform/private-location/", Title: "Private Locations", Text: "<p>A private location is a <code>self-hosted</code> scanner&#39;s tunnel.</p>"},
		{Location: "documentation/api-reference/", Title: "API reference", Text: "<p>Endpoints and payloads.</p>"},
	}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	results, err := index.Search(ctx, "private location", 5)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}

	if len(results) == 0 {
		t.Fatalf("expected at least one result")
	}

	if !strings.Contains(strings.ToLower(results[0].Title), "private") {
		t.Errorf("expected top result to be about 'private', got %q", results[0].Title)
	}

	if !strings.HasPrefix(results[0].URL, "https://docs.escape.tech/") {
		t.Errorf("expected absolute URL, got %q", results[0].URL)
	}

	if want := "A private location is a self-hosted scanner's tunnel."; results[0].Snippet != want {
		t.Errorf("snippet = %q, want HTML stripped to %q", results[0].Snippet, want)
	}
}

// newDocsIndexFixture serves the given docs entries in the Zensical
// search.json shape, plus Markdown exports keyed by URL path, through a fake
// transport so production URLs stay intact. Other paths answer with an HTML
// 404 like the real site.
func newDocsIndexFixture(t *testing.T, docs []rawSearchIndexDoc, markdown map[string]string) *DocsSearchIndex {
	t.Helper()

	return newDocsIndexAt(t, "https://docs.escape.tech/", docs, markdown)
}

// newDocsIndexAt is newDocsIndexFixture with the site URL the index locations
// resolve against. The search index itself is always served at the same
// search.json path, so a test can vary the site without moving the fixture.
func newDocsIndexAt(t *testing.T, site string, docs []rawSearchIndexDoc, markdown map[string]string) *DocsSearchIndex {
	t.Helper()

	body, err := json.Marshal(map[string]any{"config": map[string]any{}, "items": docs})
	if err != nil {
		t.Fatalf("marshal docs index: %v", err)
	}

	return newDocsIndexFromBody(t, site, body, markdown)
}

// newDocsIndexFromBody serves a search.json body (a real index, or a slice of
// one) at the fixture search.json URL and resolves its locations against site.
func newDocsIndexFromBody(t *testing.T, site string, body []byte, markdown map[string]string) *DocsSearchIndex {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("/search.json", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		content, ok := markdown[r.URL.Path]
		if !ok {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("<html>Not found</html>"))

			return
		}

		contentType := "text/markdown; charset=utf-8"
		if !strings.HasSuffix(r.URL.Path, ".md") {
			contentType = "text/html; charset=utf-8"
		}

		w.Header().Set("Content-Type", contentType)
		_, _ = w.Write([]byte(content))
	})

	return NewDocsSearchIndex(DocsSearchIndexOptions{
		DocsSiteURL:    site,
		SearchIndexURL: "https://docs.escape.tech/search.json",
		TTL:            time.Minute,
		HTTPClient:     &http.Client{Transport: handlerTransport{mux}},
	})
}

// handlerTransport answers every request with an in-process handler.
type handlerTransport struct{ handler http.Handler }

func (h handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, r)

	return rec.Result(), nil
}

func privateLocationDocs() []rawSearchIndexDoc {
	return []rawSearchIndexDoc{
		{Location: "documentation/private-location/", Title: "Private Location", Text: "<p>Intro about private locations.</p>"},
		{Location: "documentation/private-location/#setup", Title: "Setup", Text: "<p>Setup steps for a private location.</p>"},
		{Location: "documentation/other/", Title: "Other", Text: "<p>Unrelated page.</p>"},
	}
}

func TestHTMLToText_IgnoresAttributes(t *testing.T) {
	t.Parallel()

	got := collapseWhitespace(htmlToText(`<ul><li><code title="a > b">hello</code></li><li>x &amp; y</li></ul>`))
	if got != "hello x & y" {
		t.Errorf("htmlToText = %q, want %q", got, "hello x & y")
	}
}

func TestDocsSearchIndex_GetPagePrefersMarkdown(t *testing.T) {
	t.Parallel()

	markdown := "# Private Location\n\n```yaml\nlocation: private\n```"
	index := newDocsIndexFixture(t, privateLocationDocs(), map[string]string{
		"/documentation/private-location/index.md": markdown,
	})

	page, err := index.GetPage(context.Background(), "/documentation/private-location/#setup")
	if err != nil {
		t.Fatalf("GetPage: %v", err)
	}

	if page.Text != markdown {
		t.Errorf("text = %q, want the Markdown export %q", page.Text, markdown)
	}

	if page.URL != "https://docs.escape.tech/documentation/private-location/" {
		t.Errorf("url = %q", page.URL)
	}
}

func TestDocsSearchIndex_GetPageAcceptsMarkdownExportURL(t *testing.T) {
	t.Parallel()

	index := newDocsIndexFixture(t, privateLocationDocs(), map[string]string{
		"/documentation/private-location/index.md": "# Private Location",
	})

	// Markdown exports link to other pages with their index.md URL.
	page, err := index.GetPage(context.Background(), "https://docs.escape.tech/documentation/private-location/index.md")
	if err != nil {
		t.Fatalf("GetPage: %v", err)
	}

	if page.URL != "https://docs.escape.tech/documentation/private-location/" {
		t.Errorf("url = %q", page.URL)
	}
}

func TestDocsSearchIndex_PagesListsEachPageOnce(t *testing.T) {
	t.Parallel()

	index := newDocsIndexFixture(t, privateLocationDocs(), nil)

	pages, err := index.Pages(context.Background())
	if err != nil {
		t.Fatalf("Pages: %v", err)
	}

	seen := map[string]bool{}
	for _, p := range pages {
		if strings.Contains(p.URL, "#") || seen[p.URL] {
			t.Errorf("page %q listed twice or with an anchor", p.URL)
		}

		seen[p.URL] = true
	}

	if !seen["https://docs.escape.tech/documentation/private-location/"] {
		t.Errorf("pages = %+v, want the private location page", pages)
	}
}

func TestDocsSearchIndex_GetPageAggregatesSections(t *testing.T) {
	t.Parallel()

	index := newDocsIndexFixture(t, privateLocationDocs(), nil)
	ctx := context.Background()

	page, err := index.GetPage(ctx, "https://docs.escape.tech/documentation/private-location/")
	if err != nil {
		t.Fatalf("GetPage by absolute URL: %v", err)
	}

	if page.Title != "Private Location" {
		t.Errorf("title = %q, want %q", page.Title, "Private Location")
	}

	if page.URL != "https://docs.escape.tech/documentation/private-location/" {
		t.Errorf("url = %q", page.URL)
	}

	if !strings.Contains(page.Text, "Intro about private locations.") ||
		!strings.Contains(page.Text, "Setup steps for a private location.") {
		t.Errorf("expected page to aggregate intro + section text, got %q", page.Text)
	}

	if strings.Contains(page.Text, "Unrelated") {
		t.Errorf("expected other pages to stay out, got %q", page.Text)
	}

	if page.Truncated {
		t.Errorf("expected no truncation for a short page")
	}

	byPath, err := index.GetPage(ctx, "/documentation/private-location#setup")
	if err != nil {
		t.Fatalf("GetPage by path with anchor: %v", err)
	}

	if byPath.Text != page.Text {
		t.Errorf("path lookup should match URL lookup: %q vs %q", byPath.Text, page.Text)
	}
}

func TestDocsSearchIndex_GetPageUnknownURL(t *testing.T) {
	t.Parallel()

	index := newDocsIndexFixture(t, privateLocationDocs(), nil)

	for _, input := range []string{"documentation/does-not-exist/", "https://docs.escape.tech/nope/", "   "} {
		if _, err := index.GetPage(context.Background(), input); !errors.Is(err, ErrDocsPageNotFound) {
			t.Errorf("GetPage(%q) err = %v, want ErrDocsPageNotFound", input, err)
		}
	}
}

func TestDocsSearchIndex_GetPageTruncates(t *testing.T) {
	t.Parallel()

	long := strings.Repeat("x", maxDocsPageChars+100)
	index := newDocsIndexFixture(t, []rawSearchIndexDoc{
		{Location: "documentation/long-page/", Title: "Long Page", Text: long},
	}, nil)

	page, err := index.GetPage(context.Background(), "documentation/long-page/")
	if err != nil {
		t.Fatalf("GetPage: %v", err)
	}

	if !page.Truncated {
		t.Errorf("expected truncated=true for a %d-char page", len(long))
	}

	if len([]rune(page.Text)) != maxDocsPageChars {
		t.Errorf("text length = %d, want cap %d", len([]rune(page.Text)), maxDocsPageChars)
	}
}

func TestBuildKnowledgeGetPageHandler(t *testing.T) {
	t.Parallel()

	handler := buildKnowledgeGetPageHandler(newDocsIndexFixture(t, privateLocationDocs(), nil))

	// Auth gate.
	res, err := handler(context.Background(), newCallToolRequest(map[string]any{"url": "documentation/private-location/"}))
	if err != nil {
		t.Fatalf("handler err: %v", err)
	}

	if !res.IsError {
		t.Fatalf("expected auth error, got: %+v", res)
	}

	// Missing url.
	res, _ = handler(newAuthedContext(), newCallToolRequest(map[string]any{"url": "  "}))
	if !res.IsError {
		t.Fatalf("expected validation error for blank url")
	}

	// Unknown page.
	res, _ = handler(newAuthedContext(), newCallToolRequest(map[string]any{"url": "documentation/nope/"}))
	if !res.IsError {
		t.Fatalf("expected not-found error for unknown page")
	}

	if !strings.Contains(textFromResult(t, res), "No documentation page found") {
		t.Errorf("unexpected not-found message: %s", textFromResult(t, res))
	}

	// Happy path returns full aggregated text + structured payload.
	res, _ = handler(newAuthedContext(), newCallToolRequest(map[string]any{
		"url": "https://docs.escape.tech/documentation/private-location/",
	}))
	if res.IsError {
		t.Fatalf("unexpected error result: %+v", res)
	}

	text := textFromResult(t, res)
	requireContains(t, text, "# Private Location")
	requireContains(t, text, "Intro about private locations.")
	requireContains(t, text, "Setup steps for a private location.")

	payload := structuredFromResult(t, res)
	if payload["title"] != "Private Location" {
		t.Errorf("payload title = %v", payload["title"])
	}

	if truncated, _ := payload["truncated"].(bool); truncated {
		t.Errorf("payload truncated should be false")
	}
}

func TestRegisterKnowledgeTools_AddsGetPageTool(t *testing.T) {
	t.Parallel()

	server := mcpserver.NewMCPServer("test", "0.0.0", mcpserver.WithToolCapabilities(false))
	if err := RegisterKnowledgeTools(server, KnowledgeOptions{}); err != nil {
		t.Fatalf("RegisterKnowledgeTools: %v", err)
	}

	tools := server.ListTools()
	registration, ok := tools[knowledgeGetPageToolName]
	if !ok {
		t.Fatalf("expected %q to be registered, got %v", knowledgeGetPageToolName, tools)
	}

	annotations := registration.Tool.Annotations
	if annotations.ReadOnlyHint == nil || !*annotations.ReadOnlyHint {
		t.Errorf("knowledge_get_page should carry readOnlyHint=true")
	}

	if annotations.DestructiveHint == nil || *annotations.DestructiveHint {
		t.Errorf("knowledge_get_page should carry destructiveHint=false")
	}

	if annotations.IdempotentHint == nil || !*annotations.IdempotentHint {
		t.Errorf("knowledge_get_page should carry idempotentHint=true")
	}
}

func TestFormatGeneralResult_ReferencesRealTools(t *testing.T) {
	t.Parallel()

	matches := []KnowledgeSearchResult{
		{Title: "Private Location", URL: "https://docs.escape.tech/documentation/private-location/", Snippet: "intro"},
	}
	res := formatGeneralResult("what is a private location", nil, matches)

	text := textFromResult(t, res)
	requireContains(t, text, "issues_list")
	requireContains(t, text, "list_capabilities")
	requireContains(t, text, "knowledge_get_page")
	requireMissing(t, text, "insights/actions")
}

func TestDocsSearchIndex_GetPageReadsTheAnchoredSectionOfALongPage(t *testing.T) {
	t.Parallel()

	docs := []rawSearchIndexDoc{
		{Location: "documentation/issues/", Title: "Issues", Text: "<p>Intro.</p>"},
		{Location: "documentation/issues/#triage", Title: "Triage &amp; Review", Text: "<p>Triage.</p>"},
		{Location: "documentation/issues/#rescans", Title: "How Scans Change Issue Status", Text: "<p>Rescans.</p>"},
	}
	// Longer than the 12k-rune window and than its 4-bytes-per-rune worst case,
	// so the anchored section is past any cut tied to the window.
	filler := strings.Repeat("word ", maxDocsPageChars)
	markdown := "# Issues\n\n## Triage &amp; Review\n\n" + filler + "\n\n## How Scans Change Issue Status\n\nReopen and resolve rules."
	index := newDocsIndexFixture(t, docs, map[string]string{"/documentation/issues/index.md": markdown})

	whole, err := index.GetPage(context.Background(), "/documentation/issues/")
	if err != nil {
		t.Fatalf("GetPage: %v", err)
	}

	if !whole.Truncated || strings.Contains(whole.Text, "Reopen and resolve") {
		t.Fatalf("a page over the cap is cut before its last section")
	}

	want := []DocsSection{{Title: "How Scans Change Issue Status", URL: "https://docs.escape.tech/documentation/issues/#rescans"}}
	if !reflect.DeepEqual(whole.Unread, want) {
		t.Errorf("unread = %+v, want %+v", whole.Unread, want)
	}

	section, err := index.GetPage(context.Background(), "https://docs.escape.tech/documentation/issues/#rescans")
	if err != nil {
		t.Fatalf("GetPage: %v", err)
	}

	if !strings.HasPrefix(section.Text, "## How Scans Change Issue Status") {
		t.Errorf("anchored read starts with %q", section.Text[:40])
	}

	if len(section.Unread) != 1 || section.Unread[0].URL != "https://docs.escape.tech/documentation/issues/#triage" {
		t.Errorf("unread = %+v, want the triage section before the anchor", section.Unread)
	}
}

func TestDocsSearchIndex_GetPageFailsOnASectionPastTheDownloadLimit(t *testing.T) {
	t.Parallel()

	docs := []rawSearchIndexDoc{
		{Location: "documentation/huge/", Title: "Huge", Text: "<p>Intro.</p>"},
		{Location: "documentation/huge/#tail", Title: "Tail", Text: "<p>Tail.</p>"},
	}
	markdown := "# Huge\n\n" + strings.Repeat("word ", maxDocsMarkdownBytes/5) + "\n\n## Tail\n\nLast words."
	index := newDocsIndexFixture(t, docs, map[string]string{"/documentation/huge/index.md": markdown})

	if _, err := index.GetPage(context.Background(), "/documentation/huge/#tail"); !errors.Is(err, ErrDocsSectionTooFar) {
		t.Fatalf("err = %v, want ErrDocsSectionTooFar", err)
	}

	if page, err := index.GetPage(context.Background(), "/documentation/huge/"); err != nil || !page.Truncated {
		t.Fatalf("a read without anchor still returns the page start: %v", err)
	}
}

func TestDocsSearchIndex_GetPageReadsTheHTMLOfAnUnexportedEmptyPage(t *testing.T) {
	t.Parallel()

	// A release notes archive: indexed with no text, no Markdown export.
	docs := []rawSearchIndexDoc{{Location: "release-notes/all/2026/", Title: "2026", Text: ""}}
	index := newDocsIndexFixture(t, docs, map[string]string{
		"/release-notes/all/2026/": `<html><body><nav>Menu</nav><div class="md-content" data-md-component="content">
<article class="md-post"><h2 id="x">#120 · Faster scans<a class="headerlink" href="#x">¶</a></h2><p>Scans now <b>start</b> faster.</p>
<script>var x = 1;</script><div class="md-post__meta"><p>Read more</p></div></article>
<article class="md-post"><h2>#119 · SSO</h2><ul><li>Okta</li><li>Entra ID</li></ul></article>
</div><footer>Footer</footer></body></html>`,
	})

	page, err := index.GetPage(context.Background(), "https://docs.escape.tech/release-notes/all/2026/")
	if err != nil {
		t.Fatalf("GetPage: %v", err)
	}

	want := "## #120 · Faster scans\nScans now start faster.\nRead more\n## #119 · SSO\nOkta\nEntra ID"
	if page.Text != want {
		t.Errorf("text = %q, want %q", page.Text, want)
	}
}

func TestNewDocsSearchIndex_DefaultsToEscapeTechDocs(t *testing.T) {
	t.Parallel()

	index := NewDocsSearchIndex(DocsSearchIndexOptions{})
	if index.docsSiteURL != "https://escape.tech/docs/" {
		t.Errorf("docsSiteURL = %q, want https://escape.tech/docs/", index.docsSiteURL)
	}

	if index.searchIndexURL != "https://escape.tech/docs/search.json" {
		t.Errorf("searchIndexURL = %q, want https://escape.tech/docs/search.json", index.searchIndexURL)
	}
}

func TestDocsLocationResolvesAgainstTheSiteURL(t *testing.T) {
	t.Parallel()

	docs := []rawSearchIndexDoc{{
		Location: "platform/x/",
		Title:    "Relative Target",
		Text:     "<p>A relative index location.</p>",
	}}
	cases := []struct {
		site string
		want string
	}{
		{"https://docs.escape.tech/", "https://docs.escape.tech/platform/x/"},
		{"https://docs.escape.tech", "https://docs.escape.tech/platform/x/"},
		{"https://escape.tech/docs/", "https://escape.tech/docs/platform/x/"},
		{"https://escape.tech/docs", "https://escape.tech/docs/platform/x/"},
	}

	for _, tc := range cases {
		t.Run(tc.site, func(t *testing.T) {
			t.Parallel()

			index := newDocsIndexAt(t, tc.site, docs, nil)

			results, err := index.Search(context.Background(), "relative target", 5)
			if err != nil {
				t.Fatalf("Search: %v", err)
			}

			if len(results) == 0 || results[0].URL != tc.want {
				t.Fatalf("Search URL = %+v, want %s", results, tc.want)
			}

			page, err := index.GetPage(context.Background(), results[0].URL)
			if err != nil {
				t.Fatalf("GetPage: %v", err)
			}

			if page.URL != tc.want {
				t.Errorf("GetPage URL = %q, want %q", page.URL, tc.want)
			}
		})
	}
}

func TestDocsLocationKeepsAnAbsoluteURL(t *testing.T) {
	t.Parallel()

	const absolute = "https://cdn.example/kept/"

	index := newDocsIndexAt(t, "https://escape.tech/docs/", []rawSearchIndexDoc{{
		Location: absolute,
		Title:    "Absolute Target",
		Text:     "<p>Kept.</p>",
	}}, nil)

	results, err := index.Search(context.Background(), "absolute target", 5)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}

	if len(results) == 0 || results[0].URL != absolute {
		t.Fatalf("Search URL = %+v, want %s", results, absolute)
	}
}

// newSiteDocs is the shape of the escape.tech/docs index: relative locations
// with no documentation/ prefix, the home page at the empty location and its
// sections fragment-only.
func newSiteDocs() []rawSearchIndexDoc {
	return []rawSearchIndexDoc{
		{Location: "", Title: "Escape Documentation", Text: "<p>Welcome to the docs home.</p>"},
		{Location: "#start-here", Title: "Start here", Text: "<p>First steps on the home page.</p>"},
		{Location: "platform/private-location/", Title: "Private Locations", Text: "<p>Intro about private locations.</p>"},
		{Location: "platform/private-location/#setup", Title: "Setup", Text: "<p>Setup steps for a private location.</p>"},
		{Location: "platform/other/", Title: "Other", Text: "<p>Unrelated page.</p>"},
	}
}

func TestDocsSearchIndex_NewSiteResultsStayUnderDocsPath(t *testing.T) {
	t.Parallel()

	index := newDocsIndexAt(t, "https://escape.tech/docs/", newSiteDocs(), nil)

	results, err := index.Search(context.Background(), "private location", 5)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}

	if len(results) == 0 {
		t.Fatalf("expected at least one result")
	}

	for _, r := range results {
		if !strings.HasPrefix(r.URL, "https://escape.tech/docs/platform/private-location/") {
			t.Errorf("result URL = %q, want it under https://escape.tech/docs/platform/private-location/", r.URL)
		}
	}
}

// TestDocsSearchIndex_GetPageAcceptsEveryPageForm covers what agents pass to
// knowledge_get_page: the new URL, a path relative to the site, and the URL
// or path of the former docs.escape.tech site, which redirects to the new one.
func TestDocsSearchIndex_GetPageAcceptsEveryPageForm(t *testing.T) {
	t.Parallel()

	const want = "https://escape.tech/docs/platform/private-location/"

	index := newDocsIndexAt(t, "https://escape.tech/docs/", newSiteDocs(), map[string]string{
		"/docs/platform/private-location/index.md": "# Private Locations",
	})

	inputs := []string{
		"https://escape.tech/docs/platform/private-location/",
		"https://escape.tech/docs/platform/private-location/#setup",
		"https://escape.tech/docs/platform/private-location/index.md",
		"/platform/private-location/",
		"platform/private-location",
		"/docs/platform/private-location/",
		"https://docs.escape.tech/documentation/platform/private-location/",
		"https://docs.escape.tech/documentation/platform/private-location/#setup",
		"/documentation/platform/private-location/",
		"documentation/platform/private-location",
	}

	for _, input := range inputs {
		page, err := index.GetPage(context.Background(), input)
		if err != nil {
			t.Errorf("GetPage(%q): %v", input, err)

			continue
		}

		if page.URL != want || page.Text != "# Private Locations" {
			t.Errorf("GetPage(%q) = %q (%q), want %s and its Markdown export", input, page.URL, page.Text, want)
		}
	}
}

func TestDocsSearchIndex_GetPageReadsTheHome(t *testing.T) {
	t.Parallel()

	index := newDocsIndexAt(t, "https://escape.tech/docs/", newSiteDocs(), nil)

	inputs := []string{
		"https://escape.tech/docs/",
		"https://escape.tech/docs",
		"https://escape.tech/docs/#start-here",
		"#start-here",
		"/",
		"https://docs.escape.tech/documentation/",
	}

	for _, input := range inputs {
		page, err := index.GetPage(context.Background(), input)
		if err != nil {
			t.Errorf("GetPage(%q): %v", input, err)

			continue
		}

		if page.Title != "Escape Documentation" || page.URL != "https://escape.tech/docs/" {
			t.Errorf("GetPage(%q) = %q at %q, want the docs home", input, page.Title, page.URL)
		}

		if !strings.Contains(page.Text, "Welcome to the docs home.") ||
			!strings.Contains(page.Text, "First steps on the home page.") {
			t.Errorf("GetPage(%q) text = %q, want the home and its sections", input, page.Text)
		}
	}
}

func TestDocsSearchIndex_GetPageBlankInputIsNotTheHome(t *testing.T) {
	t.Parallel()

	index := newDocsIndexAt(t, "https://escape.tech/docs/", newSiteDocs(), nil)

	for _, input := range []string{"", "   ", "platform/nope/", "/documentation/nope/"} {
		if _, err := index.GetPage(context.Background(), input); !errors.Is(err, ErrDocsPageNotFound) {
			t.Errorf("GetPage(%q) err = %v, want ErrDocsPageNotFound", input, err)
		}
	}
}

// TestGetPageReadsTheSearchResultUnderBothBases uses a slice of a real
// search.json of the new docs: the home (empty location, sections such as
// #start-here) and one page whose section is a real Search hit. GetPage is
// given the URL Search returned, fragment included.
func TestGetPageReadsTheSearchResultUnderBothBases(t *testing.T) {
	t.Parallel()

	body, err := os.ReadFile("testdata/m5-search.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}

	sites := []string{"https://docs.escape.tech/", "https://escape.tech/docs/"}
	for _, site := range sites {
		t.Run(site, func(t *testing.T) {
			t.Parallel()

			index := newDocsIndexFromBody(t, site, body, nil)
			homeHit := searchFragment(t, index, "start here", "#start-here")

			home, err := index.GetPage(context.Background(), homeHit.URL)
			if err != nil {
				t.Fatalf("GetPage(%q): %v", homeHit.URL, err)
			}

			if home.Title != "Escape Documentation" {
				t.Errorf("home title = %q, want the home page", home.Title)
			}

			if !strings.Contains(home.Text, "offensive-security platform") ||
				!strings.Contains(home.Text, "Introduction to Escape") {
				t.Errorf("home text = %q, want the page and its #start-here section", home.Text)
			}

			if !strings.HasPrefix(home.URL, site) {
				t.Errorf("home URL = %q, want it under %s", home.URL, site)
			}

			hit := searchFragment(t, index, "automated notifications", "#automated-notifications")

			page, err := index.GetPage(context.Background(), hit.URL)
			if err != nil {
				t.Fatalf("GetPage(%q): %v", hit.URL, err)
			}

			if strings.Contains(page.URL, "#") {
				t.Errorf("page URL = %q, want the page without the fragment", page.URL)
			}

			if !strings.HasPrefix(page.URL, site) || !strings.Contains(page.URL, "platform/scan-quality/roadmap/") {
				t.Errorf("page URL = %q, want %s plus the roadmap page", page.URL, site)
			}

			if !strings.Contains(page.Text, "Scan Failed workflow trigger") {
				t.Errorf("page text = %q, want the section the Search hit named", page.Text)
			}

			// The same page, asked for without the fragment Search returned.
			plain, err := index.GetPage(context.Background(), page.URL)
			if err != nil {
				t.Fatalf("GetPage(%q): %v", page.URL, err)
			}

			if plain.Text != page.Text {
				t.Errorf("fragment lookup text differs from the page lookup")
			}
		})
	}
}

func searchFragment(t *testing.T, index *DocsSearchIndex, query, fragment string) KnowledgeSearchResult {
	t.Helper()

	results, err := index.Search(context.Background(), query, maxDocsResultsPerQuery)
	if err != nil {
		t.Fatalf("Search(%q): %v", query, err)
	}

	for _, result := range results {
		if strings.Contains(result.URL, "#") && strings.Contains(result.URL, fragment) {
			return result
		}
	}

	t.Fatalf("Search(%q) returned no %s URL: %+v", query, fragment, results)

	return KnowledgeSearchResult{}
}

func TestDocsHomeAndSearchURLsStayUnderTheSitePath(t *testing.T) {
	t.Parallel()

	cases := []struct {
		site, home, search string
	}{
		{defaultDocsSiteURL, "https://escape.tech/docs/", "https://escape.tech/docs/?q=private+location+%26+rbac%3F"},
		{"https://escape.tech/docs", "https://escape.tech/docs/", "https://escape.tech/docs/?q=private+location+%26+rbac%3F"},
		{"https://docs.escape.tech/", "https://docs.escape.tech/", "https://docs.escape.tech/?q=private+location+%26+rbac%3F"},
	}

	for _, tc := range cases {
		if got := docsHomeURL(tc.site); got != tc.home {
			t.Errorf("docsHomeURL(%q) = %q, want %q", tc.site, got, tc.home)
		}

		if got := docsSearchURL(tc.site, "private location & rbac?"); got != tc.search {
			t.Errorf("docsSearchURL(%q) = %q, want %q", tc.site, got, tc.search)
		}
	}
}
