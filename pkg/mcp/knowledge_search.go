package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html"
)

const (
	defaultDocsSiteURL        = "https://escape.tech/docs/"
	defaultDocsSearchIndexURL = "https://escape.tech/docs/search.json"
	defaultDocsIndexTTL       = 5 * time.Minute
	maxDocsSnippetChars       = 220
	maxDocsResultsPerQuery    = 8

	// maxDocsPageChars caps the full-page text returned by GetPage /
	// knowledge_get_page. ~12k chars stays inside a model's context budget
	// while covering most docs pages end to end.
	maxDocsPageChars = 12000

	// maxDocsMarkdownBytes bounds the download of one Markdown export. It is
	// far above maxDocsPageChars on purpose: GetPage locates an anchored
	// section in the whole page before it cuts the returned window.
	maxDocsMarkdownBytes = 2 << 20

	// docsPageSectionCap is the initial capacity for sections of one docs page.
	docsPageSectionCap = 4

	// docsHTTPTimeout caps both the index fetch and any single search call.
	// Generous because the docs index is ~MB-sized JSON pulled cold once.
	docsHTTPTimeout = 15 * time.Second

	// docsErrorBodyPeekBytes bounds how much of an HTTP error body we surface
	// in the wrapped error to avoid leaking large/sensitive payloads.
	docsErrorBodyPeekBytes = 256

	// termCoverageWeight is the multiplier applied to the
	// (matched / total query terms) ratio. Tuned alongside the per-field
	// weights below to stay parity with the TS reference implementation.
	termCoverageWeight = 3
)

// DocsSearchIndex caches and queries the escape.tech/docs search index built
// by Zensical, and reads full pages from their Markdown exports.
type DocsSearchIndex struct {
	docsSiteURL    string
	searchIndexURL string
	ttl            time.Duration
	httpClient     *http.Client

	mu          sync.Mutex
	cache       []indexedDoc
	cacheUntil  time.Time
	inFlight    chan struct{}
	inFlightErr error
	inFlightRes []indexedDoc
}

// KnowledgeSearchResult is what the tool returns per match.
type KnowledgeSearchResult struct {
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet"`
}

// KnowledgeDocPage is the full page text returned by GetPage. Text is the
// page's Markdown export when the docs build publishes one, plain text rebuilt
// from the search index otherwise. It is capped at maxDocsPageChars;
// Truncated reports whether the cap was applied. A capped page starts at the
// section named by the URL fragment when there is one, and Unread lists the
// sections left out, each with the anchor URL that reads it.
type KnowledgeDocPage struct {
	Title     string        `json:"title"`
	URL       string        `json:"url"`
	Text      string        `json:"text"`
	Truncated bool          `json:"truncated"`
	Unread    []DocsSection `json:"unread_sections,omitempty"`
}

// DocsSection is one heading of a docs page and the URL of its anchor.
type DocsSection struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

type rawSearchIndexDoc struct {
	Location string `json:"location"`
	Title    string `json:"title"`
	Text     string `json:"text"`
}

type indexedDoc struct {
	location           string
	url                string
	title              string
	text               string
	normalizedTitle    string
	normalizedText     string
	normalizedLocation string
}

// NewDocsSearchIndex builds a docs search index with sensible defaults. Any
// option can be overridden by passing DocsSearchIndexOptions.
func NewDocsSearchIndex(options DocsSearchIndexOptions) *DocsSearchIndex {
	index := &DocsSearchIndex{
		// A site URL is a directory. Without a trailing slash,
		// url.ResolveReference drops the last path segment, so
		// https://escape.tech/docs plus platform/x/ would become
		// https://escape.tech/platform/x/.
		docsSiteURL:    docsSiteDirectory(firstNonEmpty(options.DocsSiteURL, defaultDocsSiteURL)),
		searchIndexURL: firstNonEmpty(options.SearchIndexURL, defaultDocsSearchIndexURL),
		ttl:            firstNonZero(options.TTL, defaultDocsIndexTTL),
		httpClient:     options.HTTPClient,
	}
	if index.httpClient == nil {
		index.httpClient = &http.Client{Timeout: docsHTTPTimeout}
	}

	return index
}

// DocsSearchIndexOptions configures the docs search index.
type DocsSearchIndexOptions struct {
	DocsSiteURL    string
	SearchIndexURL string
	TTL            time.Duration
	HTTPClient     *http.Client
}

// Search returns the top N documentation matches for the given query.
func (d *DocsSearchIndex) Search(ctx context.Context, queryInput string, limit int) ([]KnowledgeSearchResult, error) {
	if limit < 1 {
		limit = 1
	}

	if limit > maxDocsResultsPerQuery {
		limit = maxDocsResultsPerQuery
	}

	spec := toDocsQuery(queryInput)
	if spec.normalizedQuery == "" {
		return nil, nil
	}

	docs, err := d.loadDocs(ctx)
	if err != nil {
		return nil, err
	}

	ranked := make([]scoredDoc, 0, len(docs))
	for _, doc := range docs {
		s := scoreDoc(doc, spec)
		if s > 0 {
			ranked = append(ranked, scoredDoc{doc: doc, score: s})
		}
	}

	// Sort: higher score first; ties prefer non-anchor links, shorter paths,
	// and stable URL order.
	sortScoredDocs(ranked)

	if len(ranked) > limit {
		ranked = ranked[:limit]
	}

	out := make([]KnowledgeSearchResult, 0, len(ranked))
	for _, entry := range ranked {
		out = append(out, KnowledgeSearchResult{
			Title:   entry.doc.title,
			URL:     entry.doc.url,
			Snippet: snippetFor(entry.doc),
		})
	}

	return out, nil
}

// GetPage returns the full text of a documentation page identified by the URL
// or path surfaced in a Search result. The page must exist in the search index,
// so arbitrary paths are never fetched. Its Markdown export (<page>/index.md)
// is preferred because it keeps code blocks, tables, and links. Pages the docs
// build does not export (vulnerability details, release notes) are rebuilt by
// concatenating every indexed section (page/#anchor) of the page, in index
// order. The text is capped at maxDocsPageChars: a URL with a #fragment reads
// from that section, so the end of a long page stays reachable.
func (d *DocsSearchIndex) GetPage(ctx context.Context, urlOrPath string) (*KnowledgeDocPage, error) {
	// A blank input is not the home page. An empty index location and a
	// fragment-only location are the home page; docsPageKey maps those.
	if strings.TrimSpace(urlOrPath) == "" {
		return nil, ErrDocsPageNotFound
	}

	key := d.docsPageKey(urlOrPath)

	fragment := ""
	if parsed, err := url.Parse(strings.TrimSpace(urlOrPath)); err == nil {
		fragment = parsed.Fragment
	}

	docs, err := d.loadDocs(ctx)
	if err != nil {
		return nil, err
	}

	page := &KnowledgeDocPage{}
	sections := make([]string, 0, docsPageSectionCap)
	anchors := make([]indexedDoc, 0, docsPageSectionCap)
	for _, doc := range docs {
		if d.docsPageKey(doc.location) != key {
			continue
		}

		if strings.Contains(doc.location, "#") {
			anchors = append(anchors, doc)
		}

		if page.Title == "" {
			page.Title = doc.title
			page.URL = doc.url
		}

		if doc.text != "" {
			sections = append(sections, doc.text)
		}
	}

	if page.Title == "" {
		return nil, ErrDocsPageNotFound
	}

	text, cut, err := d.fetchMarkdown(ctx, page.URL)
	if err != nil {
		log.Printf("WARN knowledge_get_page: markdown export unavailable for %s: %v", page.URL, err)

		text = strings.Join(sections, "\n\n")
	}

	// Pages with no Markdown export and no indexed text (release notes
	// archives, whose posts are kept out of search on purpose) only exist as
	// HTML: read their content area rather than return the title alone.
	if strings.TrimSpace(text) == "" {
		if text, err = d.fetchHTMLText(ctx, page.URL); err != nil {
			log.Printf("WARN knowledge_get_page: html content unavailable for %s: %v", page.URL, err)
		}
	}

	if strings.TrimSpace(text) == "" {
		text = page.Title
	}

	if runes := []rune(text); len(runes) > maxDocsPageChars {
		headings := pageHeadings(text, anchors)

		start, found := 0, false
		for _, h := range headings {
			if fragment != "" && strings.HasSuffix(h.URL, "#"+fragment) {
				start, found = h.offset, true

				break
			}
		}

		// The section may be past the download limit: say so rather than
		// return the page start as if it were that section.
		if fragment != "" && !found && cut {
			return nil, fmt.Errorf("%w: #%s of %s", ErrDocsSectionTooFar, fragment, page.URL)
		}

		end := min(start+maxDocsPageChars, len(runes))
		text = string(runes[start:end])
		page.Truncated = true

		for _, h := range headings {
			if h.URL != "" && (h.offset < start || h.offset >= end) {
				page.Unread = append(page.Unread, h.DocsSection)
			}
		}
	}

	page.Text = text

	return page, nil
}

// docsHeading is a ## or ### heading of a page's Markdown and its offset in
// runes.
type docsHeading struct {
	DocsSection

	offset int
}

// pageHeadings finds the headings of a page's Markdown and gives each the URL
// of the indexed section with the same title. Sections are matched in page
// order, so a repeated title ("Configuration") gets its own anchor. A heading
// the index does not list keeps an empty URL.
func pageHeadings(text string, anchors []indexedDoc) []docsHeading {
	var headings []docsHeading

	next, offset := 0, 0
	for _, line := range strings.SplitAfter(text, "\n") {
		if strings.HasPrefix(line, "## ") || strings.HasPrefix(line, "### ") {
			title := collapseWhitespace(html.UnescapeString(strings.TrimLeft(line, "# ")))
			heading := docsHeading{DocsSection: DocsSection{Title: title}, offset: offset}

			for i := next; i < len(anchors); i++ {
				if strings.EqualFold(collapseWhitespace(html.UnescapeString(anchors[i].title)), title) {
					heading.URL = anchors[i].url
					next = i + 1

					break
				}
			}

			headings = append(headings, heading)
		}

		offset += utf8.RuneCountInString(line)
	}

	return headings
}

// Pages lists every docs page once (no section anchors), in index order,
// with its title and URL: a table of contents of the site.
func (d *DocsSearchIndex) Pages(ctx context.Context) ([]KnowledgeSearchResult, error) {
	docs, err := d.loadDocs(ctx)
	if err != nil {
		return nil, err
	}

	seen := map[string]bool{}
	pages := make([]KnowledgeSearchResult, 0, len(docs))

	for _, doc := range docs {
		key := d.docsPageKey(doc.location)
		if key == "" || strings.Contains(doc.location, "#") || seen[key] {
			continue
		}

		seen[key] = true
		pages = append(pages, KnowledgeSearchResult{Title: doc.title, URL: doc.url})
	}

	return pages, nil
}

// fetchMarkdown downloads the Markdown export Zensical publishes next to each
// selected HTML page. Any non-2xx answer (unexported page) is an error so the
// caller falls back to the search index text.
//
// cut is true when the export is over maxDocsMarkdownBytes and only its start
// was read.
func (d *DocsSearchIndex) fetchMarkdown(ctx context.Context, pageURL string) (text string, cut bool, err error) {
	parsed, err := url.Parse(pageURL)
	if err != nil {
		return "", false, fmt.Errorf("parse docs page url: %w", err)
	}

	parsed.Fragment = ""
	parsed.Path = strings.TrimSuffix(parsed.Path, "/") + "/index.md"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return "", false, fmt.Errorf("new docs markdown request: %w", err)
	}

	req.Header.Set("Accept", "text/markdown")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("docs markdown fetch: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", false, fmt.Errorf("docs markdown http %d", resp.StatusCode)
	}

	// The site answers unknown paths with its HTML 404 page; only trust a
	// Markdown body.
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/markdown") {
		return "", false, fmt.Errorf("docs markdown content type %q", resp.Header.Get("Content-Type"))
	}

	// One byte past the cap tells a page cut by the download limit, whose late
	// sections cannot be located, from a page that fits.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocsMarkdownBytes+1))
	if err != nil {
		return "", false, fmt.Errorf("read docs markdown: %w", err)
	}

	if len(body) > maxDocsMarkdownBytes {
		log.Printf("WARN knowledge_get_page: markdown export of %s is over %d bytes, its end is not readable", pageURL, maxDocsMarkdownBytes)

		return strings.TrimSpace(string(body[:maxDocsMarkdownBytes])), true, nil
	}

	return strings.TrimSpace(string(body)), false, nil
}

// fetchHTMLText downloads a docs page and returns the text of its content
// area (div.md-content), one line per block, headings as Markdown. It is the
// last resort for pages the docs build neither exports nor indexes; the
// download is capped like a Markdown export.
func (d *DocsSearchIndex) fetchHTMLText(ctx context.Context, pageURL string) (string, error) {
	parsed, err := url.Parse(pageURL)
	if err != nil {
		return "", fmt.Errorf("parse docs page url: %w", err)
	}

	parsed.Fragment = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), nil)
	if err != nil {
		return "", fmt.Errorf("new docs page request: %w", err)
	}

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("docs page fetch: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return "", fmt.Errorf("docs page http %d", resp.StatusCode)
	}

	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/html") {
		return "", fmt.Errorf("docs page content type %q", resp.Header.Get("Content-Type"))
	}

	return contentText(io.LimitReader(resp.Body, maxDocsMarkdownBytes)), nil
}

// contentText keeps the text inside the page's div.md-content, skipping
// scripts, styles and navigation. Block tags end a line so posts, list items
// and paragraphs stay apart.
func contentText(r io.Reader) string {
	tokens := html.NewTokenizer(r)

	var (
		out   strings.Builder
		line  strings.Builder
		depth int // open divs inside the content area, 0 = outside
		skip  int // open script, style or nav tags
	)

	flush := func(prefix string) {
		// "¶" is the permalink next to every heading.
		if text := strings.TrimSuffix(collapseWhitespace(line.String()), " ¶"); text != "" {
			out.WriteString(prefix + text + "\n")
		}

		line.Reset()
	}

	for {
		tt := tokens.Next()
		if tt == html.ErrorToken {
			flush("")

			return strings.TrimSpace(out.String())
		}

		name, hasAttr := tokens.TagName()
		tag := string(name)

		switch tt {
		case html.StartTagToken:
			if depth == 0 {
				if tag == "div" && hasAttr && hasClass(tokens, "md-content") {
					depth = 1
				}

				continue
			}

			switch tag {
			case "div":
				depth++
			case "script", "style", "nav":
				skip++
			case "h1", "h2", "h3", "h4", "p", "li", "article", "tr", "pre", "br":
				flush("")
			}
		case html.EndTagToken:
			if depth == 0 {
				continue
			}

			switch tag {
			case "div":
				depth--
			case "script", "style", "nav":
				skip = max(skip-1, 0)
			case "h1", "h2":
				flush("## ")
			case "h3", "h4":
				flush("### ")
			case "p", "li", "article", "tr", "pre":
				flush("")
			}
		case html.TextToken:
			if depth > 0 && skip == 0 {
				line.Write(tokens.Text())
				line.WriteByte(' ')
			}
		case html.SelfClosingTagToken, html.CommentToken, html.DoctypeToken, html.ErrorToken:
		}
	}
}

// hasClass reports whether the current start tag has class name among its
// classes. It consumes the tag's attributes.
func hasClass(tokens *html.Tokenizer, name string) bool {
	for {
		key, val, more := tokens.TagAttr()
		if string(key) == "class" && strings.Contains(" "+string(val)+" ", " "+name+" ") {
			return true
		}

		if !more {
			return false
		}
	}
}

// docsHomePageKey is the lookup key of the site root. The docs home is
// indexed with an empty location, and its sections are fragment-only
// ("#start-here"). Both share this key, so a search hit on a home section
// reads the home page.
const docsHomePageKey = "/"

// legacyDocsPathPrefix is the path every page had on the former site,
// https://docs.escape.tech/documentation/<path>, which now redirects to
// https://escape.tech/docs/<path>. Page keys drop it, so URLs and paths
// agents kept from the former site still name the same page.
const legacyDocsPathPrefix = "documentation/"

// docsSiteDirectory returns site as a directory URL. The path ends in a
// slash, so a relative index location is joined under that path instead of
// replacing it.
func docsSiteDirectory(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return strings.TrimSpace(raw)
	}

	if parsed.Path == "" {
		parsed.Path = "/"
	} else if !strings.HasSuffix(parsed.Path, "/") {
		parsed.Path += "/"
	}

	parsed.RawQuery = ""
	parsed.Fragment = ""

	return parsed.String()
}

// resolveDocsURL joins a search-index location onto the site URL. An absolute
// location is returned unchanged. A relative one stays under the site path:
// https://escape.tech/docs/ plus platform/x/ is https://escape.tech/docs/platform/x/.
func resolveDocsURL(siteURL, location string) string {
	base, err := url.Parse(docsSiteDirectory(siteURL))
	if err != nil {
		return location
	}

	ref, err := url.Parse(location)
	if err != nil {
		return location
	}

	return base.ResolveReference(ref).String()
}

// docsPageKey normalises a docs location, path, or absolute URL to the
// canonical key of the page it belongs to. The key is relative to the
// configured site URL, so a Search result under https://escape.tech/docs/
// matches the index location it was built from. Scheme, host and fragment
// are dropped, the former site's documentation/ prefix too, slashes trimmed,
// and the rest lowercased. The site root, an empty location and a
// fragment-only location share docsHomePageKey.
func (d *DocsSearchIndex) docsPageKey(value string) string {
	raw := strings.TrimSpace(value)
	if raw == "" || strings.HasPrefix(raw, "#") {
		return docsHomePageKey
	}

	parsed, err := url.Parse(raw)
	if err != nil {
		return ""
	}

	path := parsed.Path
	if path == "" {
		path = parsed.Opaque
	}

	if path == "" {
		return docsHomePageKey
	}

	sitePath := "/"
	if site, serr := url.Parse(d.docsSiteURL); serr == nil && site.Path != "" {
		sitePath = site.Path
		if !strings.HasSuffix(sitePath, "/") {
			sitePath += "/"
		}
	}

	if sitePath != "/" {
		prefix := strings.TrimSuffix(sitePath, "/")

		switch {
		case path == prefix || path == sitePath:
			return docsHomePageKey
		case strings.HasPrefix(path, sitePath):
			path = strings.TrimPrefix(path, sitePath)
		}
	}

	// The Markdown exports link to each other as <page>/index.md: same page.
	path = strings.TrimSuffix(strings.Trim(path, "/"), "index.md")

	path = strings.ToLower(strings.Trim(path, "/"))
	if path+"/" == legacyDocsPathPrefix {
		return docsHomePageKey
	}

	path = strings.TrimPrefix(path, legacyDocsPathPrefix)
	if path == "" {
		return docsHomePageKey
	}

	return path
}

type docsQuerySpec struct {
	normalizedQuery string
	terms           []string
}

var docsQueryStopWords = map[string]struct{}{
	"a": {}, "an": {}, "and": {}, "documentation": {}, "doc": {}, "docs": {},
	"for": {}, "from": {}, "give": {}, "guide": {}, "how": {}, "i": {}, "in": {},
	"is": {}, "link": {}, "links": {}, "me": {}, "of": {}, "on": {}, "please": {},
	"show": {}, "the": {}, "to": {}, "url": {}, "urls": {},
}

func toDocsQuery(query string) docsQuerySpec {
	normalized := normalizeForSearch(query)
	raw := strings.Fields(normalized)
	stemmed := make([]string, 0, len(raw))
	for _, token := range raw {
		if token == "" {
			continue
		}

		stemmed = append(stemmed, StemToken(token))
	}

	filtered := make([]string, 0, len(stemmed))
	for _, token := range stemmed {
		if _, isStop := docsQueryStopWords[token]; isStop {
			continue
		}

		filtered = append(filtered, token)
	}

	if len(filtered) == 0 {
		filtered = stemmed
	}

	// Deduplicate while preserving order.
	seen := make(map[string]struct{}, len(filtered))
	unique := make([]string, 0, len(filtered))
	for _, token := range filtered {
		if _, dup := seen[token]; dup {
			continue
		}

		seen[token] = struct{}{}
		unique = append(unique, token)
	}

	return docsQuerySpec{
		normalizedQuery: strings.Join(unique, " "),
		terms:           unique,
	}
}

func scoreDoc(doc indexedDoc, query docsQuerySpec) float64 {
	if query.normalizedQuery == "" || len(query.terms) == 0 {
		return 0
	}

	var score float64

	if doc.normalizedTitle == query.normalizedQuery ||
		doc.normalizedTitle == query.normalizedQuery+"s" {
		score += 4
	} else if strings.HasPrefix(doc.normalizedTitle, query.normalizedQuery) {
		score += 2
	}

	if strings.Contains(doc.normalizedTitle, query.normalizedQuery) {
		score += 8
	}

	if strings.Contains(doc.normalizedLocation, query.normalizedQuery) {
		score += 6
	}

	if strings.Contains(doc.normalizedText, query.normalizedQuery) {
		score += 4
	}

	matched := 0
	for _, term := range query.terms {
		did := false
		if strings.Contains(doc.normalizedTitle, term) {
			score += 2.5
			did = true
		}

		if strings.Contains(doc.normalizedLocation, term) {
			score += 1.5
			did = true
		}

		if strings.Contains(doc.normalizedText, term) {
			score++
			did = true
		}

		if did {
			matched++
		}
	}

	score += (float64(matched) / float64(len(query.terms))) * termCoverageWeight

	if strings.Contains(doc.location, "#") {
		score -= 0.35
	}

	return score
}

func snippetFor(doc indexedDoc) string {
	if doc.text != "" {
		return truncateRunes(doc.text, maxDocsSnippetChars)
	}

	return truncateRunes(doc.title, maxDocsSnippetChars)
}

func (d *DocsSearchIndex) loadDocs(ctx context.Context) ([]indexedDoc, error) {
	d.mu.Lock()
	if len(d.cache) > 0 && time.Now().Before(d.cacheUntil) {
		defer d.mu.Unlock()
		return d.cache, nil
	}

	if d.inFlight != nil {
		ch := d.inFlight
		d.mu.Unlock()
		select {
		case <-ch:
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.inFlightErr != nil {
				return nil, d.inFlightErr
			}

			return d.inFlightRes, nil
		case <-ctx.Done():
			return nil, fmt.Errorf("docs index wait: %w", ctx.Err())
		}
	}

	d.inFlight = make(chan struct{})
	d.mu.Unlock()

	docs, err := d.fetchDocs(ctx)

	d.mu.Lock()
	d.inFlightErr = err
	d.inFlightRes = docs
	close(d.inFlight)
	d.inFlight = nil
	if err == nil {
		d.cache = docs
		d.cacheUntil = time.Now().Add(d.ttl)
	}

	d.mu.Unlock()

	return docs, err
}

func (d *DocsSearchIndex) fetchDocs(ctx context.Context) ([]indexedDoc, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.searchIndexURL, nil)
	if err != nil {
		return nil, fmt.Errorf("new docs index request: %w", err)
	}

	req.Header.Set("Accept", "application/json")

	resp, err := d.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docs index fetch: %w", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, docsErrorBodyPeekBytes))
		return nil, fmt.Errorf("docs index http %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var payload struct {
		Items []rawSearchIndexDoc `json:"items"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode docs index: %w", err)
	}

	docs := make([]indexedDoc, 0, len(payload.Items))
	// An empty location is the site home. Its sections are fragment-only and
	// share the home lookup key, so the row stays in the index.
	for _, raw := range payload.Items {
		docs = append(docs, toIndexedDoc(raw, d.docsSiteURL))
	}

	return docs, nil
}

func toIndexedDoc(raw rawSearchIndexDoc, docsSiteURL string) indexedDoc {
	cleanText := collapseWhitespace(htmlToText(raw.Text))
	cleanTitle := collapseWhitespace(raw.Title)
	if cleanTitle == "" {
		cleanTitle = raw.Location
	}

	absolute := resolveDocsURL(docsSiteURL, raw.Location)

	return indexedDoc{
		location:           raw.Location,
		url:                absolute,
		title:              cleanTitle,
		text:               cleanText,
		normalizedTitle:    normalizeForSearch(cleanTitle),
		normalizedText:     normalizeForSearch(cleanText),
		normalizedLocation: normalizeForSearch(raw.Location),
	}
}

// htmlToText flattens the HTML fragments Zensical stores as index text. Only
// text nodes are kept (entities decoded), so attribute values never leak in.
// Tags become spaces so adjacent list items or cells do not merge into one
// word.
func htmlToText(value string) string {
	tokens := html.NewTokenizer(strings.NewReader(value))

	var text strings.Builder
	for {
		switch tokens.Next() {
		case html.ErrorToken:
			return text.String()
		case html.TextToken:
			text.Write(tokens.Text())
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			text.WriteByte(' ')
		case html.CommentToken, html.DoctypeToken:
		}
	}
}

func normalizeForSearch(value string) string {
	var out strings.Builder
	out.Grow(len(value))
	lastWasSpace := false
	for _, r := range strings.ToLower(value) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			out.WriteRune(r)
			lastWasSpace = false
		default:
			if !lastWasSpace {
				out.WriteRune(' ')
				lastWasSpace = true
			}
		}
	}

	return strings.TrimSpace(out.String())
}

func collapseWhitespace(value string) string {
	fields := strings.Fields(value)
	return strings.Join(fields, " ")
}

func firstNonEmpty(primary, fallback string) string {
	if strings.TrimSpace(primary) != "" {
		return primary
	}

	return fallback
}

func firstNonZero(primary, fallback time.Duration) time.Duration {
	if primary > 0 {
		return primary
	}

	return fallback
}

func truncateRunes(value string, maxChars int) string {
	runes := []rune(value)
	if len(runes) <= maxChars {
		return value
	}

	return string(runes[:maxChars]) + "..."
}

type scoredDoc struct {
	doc   indexedDoc
	score float64
}

func sortScoredDocs(entries []scoredDoc) {
	// sort.Slice would be nicer but we need a stable tie-break, so keep an
	// explicit insertion-style sort: the TS version uses the same multi-level
	// comparator, and n here is small (≤ 200).
	for i := 1; i < len(entries); i++ {
		j := i
		for j > 0 && compareScoredDocs(entries[j-1], entries[j]) > 0 {
			entries[j-1], entries[j] = entries[j], entries[j-1]
			j--
		}
	}
}

func compareScoredDocs(left, right scoredDoc) int {
	if left.score != right.score {
		if right.score > left.score {
			return 1
		}

		return -1
	}

	leftAnchor := 0
	rightAnchor := 0
	if strings.Contains(left.doc.location, "#") {
		leftAnchor = 1
	}

	if strings.Contains(right.doc.location, "#") {
		rightAnchor = 1
	}

	if leftAnchor != rightAnchor {
		return leftAnchor - rightAnchor
	}

	if len(left.doc.location) != len(right.doc.location) {
		return len(left.doc.location) - len(right.doc.location)
	}

	return strings.Compare(left.doc.url, right.doc.url)
}

// ErrDocsIndexUnavailable is returned when the docs index can't be fetched.
var ErrDocsIndexUnavailable = errors.New("docs index unavailable")

// ErrDocsPageNotFound is returned by GetPage when the docs index has no entry
// for the requested URL or path.
var ErrDocsPageNotFound = errors.New("docs page not found")

// ErrDocsSectionTooFar is an anchored read of a section past the download
// limit of its page.
var ErrDocsSectionTooFar = errors.New("docs section is past the page download limit")
