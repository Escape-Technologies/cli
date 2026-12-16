package cmd

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/Escape-Technologies/cli/pkg/cli/out"
)

// saveIssueListFlags snapshots the globals read by issueListFilters and restores them.
func saveIssueListFlags(t *testing.T) {
	t.Helper()
	prevStatus := issueStatus
	prevSeverities := issueSeverity
	prevProfileIDs := profileIDs
	prevAssetIDs := assetIDs
	prevDomains := domains
	prevIssueIDs := issueIDs
	prevScanIDs := scanIDs
	prevTagsIDs := tagsIDs
	prevSearch := search
	prevJiraTicket := jiraTicket
	prevRisks := risks
	prevAssetClasses := assetClasses
	prevScannerKinds := issueScannerKinds
	prevNames := issueNames
	prevProjectIDs := issueProjectIDs
	prevTargetIDs := issueTargetIDs
	prevCategories := issueCategories
	prevAssetTypes := issueAssetTypes
	prevAssetStatuses := issueAssetStatuses
	prevSecurityTestUids := issueSecurityTestUids
	prevBlacklistedIDs := issueBlacklistedIDs
	prevBlacklistedNames := issueBlacklistedNames
	prevAiFalsePositive := issueAiFalsePositive
	prevAgentic := issueAgentic
	prevNoTags := issueNoTags
	prevDnf := issueDnf
	t.Cleanup(func() {
		issueStatus = prevStatus
		issueSeverity = prevSeverities
		profileIDs = prevProfileIDs
		assetIDs = prevAssetIDs
		domains = prevDomains
		issueIDs = prevIssueIDs
		scanIDs = prevScanIDs
		tagsIDs = prevTagsIDs
		search = prevSearch
		jiraTicket = prevJiraTicket
		risks = prevRisks
		assetClasses = prevAssetClasses
		issueScannerKinds = prevScannerKinds
		issueNames = prevNames
		issueProjectIDs = prevProjectIDs
		issueTargetIDs = prevTargetIDs
		issueCategories = prevCategories
		issueAssetTypes = prevAssetTypes
		issueAssetStatuses = prevAssetStatuses
		issueSecurityTestUids = prevSecurityTestUids
		issueBlacklistedIDs = prevBlacklistedIDs
		issueBlacklistedNames = prevBlacklistedNames
		issueAiFalsePositive = prevAiFalsePositive
		issueAgentic = prevAgentic
		issueNoTags = prevNoTags
		issueDnf = prevDnf
	})

	issueStatus = nil
	issueSeverity = nil
	profileIDs = nil
	assetIDs = nil
	domains = nil
	issueIDs = nil
	scanIDs = nil
	tagsIDs = nil
	search = ""
	jiraTicket = ""
	risks = nil
	assetClasses = nil
	issueScannerKinds = nil
	issueNames = nil
	issueProjectIDs = nil
	issueTargetIDs = nil
	issueCategories = nil
	issueAssetTypes = nil
	issueAssetStatuses = nil
	issueSecurityTestUids = nil
	issueBlacklistedIDs = nil
	issueBlacklistedNames = nil
	issueAiFalsePositive = ""
	issueAgentic = ""
	issueNoTags = false
	issueDnf = ""
}

func TestIssueListFiltersDefaultsToNilBooleans(t *testing.T) {
	saveIssueListFlags(t)

	filters := issueListFilters()
	if filters.AiFalsePositive != "" {
		t.Errorf("AiFalsePositive = %q, want empty when --ai-false-positive is unset", filters.AiFalsePositive)
	}

	if filters.Agentic != "" {
		t.Errorf("Agentic = %q, want empty when --agentic is unset", filters.Agentic)
	}

	if filters.NoTags != nil {
		t.Errorf("NoTags = %v, want nil when --no-tags is unset", *filters.NoTags)
	}

	if filters.Dnf != "" {
		t.Errorf("Dnf = %q, want empty when --dnf is unset", filters.Dnf)
	}
}

func TestIssueListFiltersCarryNewFlags(t *testing.T) {
	saveIssueListFlags(t)

	issueProjectIDs = []string{"00000000-0000-0000-0000-000000000001"}
	issueTargetIDs = []string{"00000000-0000-0000-0000-000000000002"}
	issueCategories = []string{"INJECTION"}
	issueAssetTypes = []string{"API"}
	issueAssetStatuses = []string{"EXPOSED"}
	issueSecurityTestUids = []string{"ISSUE_SQL_INJECTION"}
	issueBlacklistedIDs = []string{"00000000-0000-0000-0000-000000000003"}
	issueBlacklistedNames = []string{"SQL injection"}
	issueAiFalsePositive = "false"
	issueAgentic = "true"
	issueNoTags = true
	issueDnf = `{"and":[{"severity":"HIGH"}]}`

	filters := issueListFilters()
	if len(filters.ProjectIDs) != 1 || filters.ProjectIDs[0] != issueProjectIDs[0] {
		t.Errorf("ProjectIDs = %v, want %v", filters.ProjectIDs, issueProjectIDs)
	}

	if len(filters.TargetIDs) != 1 || filters.TargetIDs[0] != issueTargetIDs[0] {
		t.Errorf("TargetIDs = %v, want %v", filters.TargetIDs, issueTargetIDs)
	}

	if len(filters.Categories) != 1 || filters.Categories[0] != "INJECTION" {
		t.Errorf("Categories = %v, want [INJECTION]", filters.Categories)
	}

	if len(filters.AssetTypes) != 1 || filters.AssetTypes[0] != "API" {
		t.Errorf("AssetTypes = %v, want [API]", filters.AssetTypes)
	}

	if len(filters.AssetStatuses) != 1 || filters.AssetStatuses[0] != "EXPOSED" {
		t.Errorf("AssetStatuses = %v, want [EXPOSED]", filters.AssetStatuses)
	}

	if len(filters.SecurityTestUids) != 1 || filters.SecurityTestUids[0] != "ISSUE_SQL_INJECTION" {
		t.Errorf("SecurityTestUids = %v, want [ISSUE_SQL_INJECTION]", filters.SecurityTestUids)
	}

	if len(filters.BlacklistedIDs) != 1 || filters.BlacklistedIDs[0] != issueBlacklistedIDs[0] {
		t.Errorf("BlacklistedIDs = %v, want %v", filters.BlacklistedIDs, issueBlacklistedIDs)
	}

	if len(filters.BlacklistedNames) != 1 || filters.BlacklistedNames[0] != "SQL injection" {
		t.Errorf("BlacklistedNames = %v, want [SQL injection]", filters.BlacklistedNames)
	}

	if filters.AiFalsePositive != "false" {
		t.Errorf("AiFalsePositive = %q, want false", filters.AiFalsePositive)
	}

	if filters.Agentic != "true" {
		t.Errorf("Agentic = %q, want true", filters.Agentic)
	}

	if filters.NoTags == nil || !*filters.NoTags {
		t.Errorf("NoTags = %v, want true", filters.NoTags)
	}

	if filters.Dnf != issueDnf {
		t.Errorf("Dnf = %q, want %q", filters.Dnf, issueDnf)
	}
}

func TestIssueListFiltersTrimDnf(t *testing.T) {
	saveIssueListFlags(t)

	issueDnf = `  {"and":[{"severity":"HIGH"}]}  `

	filters := issueListFilters()
	if filters.Dnf != `{"and":[{"severity":"HIGH"}]}` {
		t.Errorf("Dnf = %q, want the trimmed expression", filters.Dnf)
	}
}

// serveIssueList answers GET /v3/issues with an empty page and records the
// query of each request, so a test sees what `issues list` sent.
func serveIssueList(t *testing.T) *[]url.Values {
	t.Helper()
	queries := []url.Values{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v3/issues" {
			t.Errorf("request path = %s, want /v3/issues", r.URL.Path)
		}

		queries = append(queries, r.URL.Query())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"nextCursor":null,"totalCount":0,"data":[]}`))
	}))
	t.Cleanup(server.Close)
	t.Setenv("ESCAPE_API_URL", server.URL)
	t.Setenv("ESCAPE_API_KEY", "00000000-0000-0000-0000-000000000000")
	t.Setenv("ESCAPE_AUTHORIZATION", "")
	if err := out.SetOutput("json"); err != nil {
		t.Fatalf("set output: %v", err)
	}

	t.Cleanup(func() { _ = out.SetOutput("pretty") })

	return &queries
}

// saveIssueSortFlags restores --sort-by and --sort-direction, which RunE normalizes in place.
func saveIssueSortFlags(t *testing.T, sortType, direction string) {
	t.Helper()
	prevType := issueSortType
	prevDirection := issueSortDirection
	t.Cleanup(func() {
		issueSortType = prevType
		issueSortDirection = prevDirection
	})

	issueSortType = sortType
	issueSortDirection = direction
}

func TestIssueListSendsLastSeenDescending(t *testing.T) {
	saveIssueListFlags(t)
	saveIssueSortFlags(t, "last_seen", "DESC")
	queries := serveIssueList(t)
	issueListCmd.SetContext(context.Background())

	if err := issueListCmd.RunE(issueListCmd, nil); err != nil {
		t.Fatalf("RunE: %v", err)
	}

	if len(*queries) != 1 {
		t.Fatalf("requests = %d, want 1", len(*queries))
	}

	query := (*queries)[0]
	if query.Get("sortType") != "LAST_SEEN" || query.Get("sortDirection") != "desc" {
		t.Fatalf("query = %v, want sortType=LAST_SEEN sortDirection=desc", query)
	}
}

func TestIssueListSendsAssetSort(t *testing.T) {
	saveIssueListFlags(t)
	saveIssueSortFlags(t, "asset", "")
	queries := serveIssueList(t)
	issueListCmd.SetContext(context.Background())

	if err := issueListCmd.RunE(issueListCmd, nil); err != nil {
		t.Fatalf("RunE: %v", err)
	}

	if len(*queries) != 1 || (*queries)[0].Get("sortType") != "ASSET" {
		t.Fatalf("queries = %v, want one request with sortType=ASSET", *queries)
	}
}

func TestIssueListRejectsFirstSeenBeforeAPI(t *testing.T) {
	saveIssueListFlags(t)
	saveIssueSortFlags(t, "FIRST_SEEN", "")
	queries := serveIssueList(t)
	issueListCmd.SetContext(context.Background())

	err := issueListCmd.RunE(issueListCmd, nil)

	if err == nil || err.Error() != `invalid --sort-by "FIRST_SEEN"; valid values: ASSET, LAST_SEEN, SEVERITY` {
		t.Fatalf("err = %v", err)
	}

	if len(*queries) != 0 {
		t.Fatalf("requests = %d, want none", len(*queries))
	}
}

func TestIssueListRejectsStatusBeforeAPI(t *testing.T) {
	saveIssueListFlags(t)
	saveIssueSortFlags(t, "STATUS", "")
	queries := serveIssueList(t)
	issueListCmd.SetContext(context.Background())

	err := issueListCmd.RunE(issueListCmd, nil)

	if err == nil || err.Error() != `invalid --sort-by "STATUS"; valid values: ASSET, LAST_SEEN, SEVERITY` {
		t.Fatalf("err = %v", err)
	}

	if len(*queries) != 0 {
		t.Fatalf("requests = %d, want none", len(*queries))
	}
}

func TestIssueListHelpListsAcceptedSortValues(t *testing.T) {
	usage := issueListCmd.Flags().Lookup("sort-by").Usage
	if usage != "sort field: ASSET, LAST_SEEN, SEVERITY" {
		t.Fatalf("usage = %q", usage)
	}
}
