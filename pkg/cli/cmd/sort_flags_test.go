package cmd

import (
	"slices"
	"strings"
	"testing"

	v3 "github.com/Escape-Technologies/cli/pkg/api/v3"
)

// The sort values of a list command come from the API's sortType enum, generated into
// v3.Allowed<Operation>SortTypeEnumValues. Tests compare with that list rather than with
// literals, so a value the API adds reaches the CLI by regeneration alone.

func TestKnowledgeFilesListHelpListsSortValues(t *testing.T) {
	usage := knowledgeFilesListCmd.Flags().Lookup("sort-by").Usage
	if usage != "sort field: CREATED_AT, KIND, NAME, STATUS" {
		t.Fatalf("usage = %q", usage)
	}
}

func TestAssetsListHelpListsAPISortValues(t *testing.T) {
	usage := assetsListCmd.Flags().Lookup("sort-by").Usage
	want := "sort field: " + strings.ReplaceAll(enumStringList(v3.AllowedListAssetsSortTypeEnumValues), ",", ", ")
	if usage != want {
		t.Fatalf("usage = %q, want %q", usage, want)
	}

	if strings.Contains(usage, "CREATED_AT") {
		t.Fatalf("usage still offers CREATED_AT, which GET /v3/assets rejects: %q", usage)
	}
}

func TestMCPAssetsListSortByIsTheAPIEnum(t *testing.T) {
	spec := mcpSpec(t, "assets_list")
	sortBy := schemaProperty(t, spec.Tool.RawInputSchema, flagProperty(t, spec, "sort-by"))

	got := strings.Join(enumFromProperty(t, sortBy), ",")
	if got != enumStringList(v3.AllowedListAssetsSortTypeEnumValues) {
		t.Fatalf("assets_list sort_by enum = %q, want %q", got, enumStringList(v3.AllowedListAssetsSortTypeEnumValues))
	}
}

func TestScanTargetsHelpListsTypeSort(t *testing.T) {
	usage := scanTargetsCmd.Flags().Lookup("sort-by").Usage
	want := "sort field: " + strings.ReplaceAll(enumStringList(v3.AllowedListScanTargetsSortTypeEnumValues), ",", ", ")
	if usage != want {
		t.Fatalf("usage = %q, want %q", usage, want)
	}

	if !strings.Contains(usage, "TYPE") {
		t.Fatalf("usage does not offer TYPE, which GET /v3/scans/{scanId}/targets accepts: %q", usage)
	}
}

func TestMCPScanTargetsSortByIsTheAPIEnum(t *testing.T) {
	spec := mcpSpec(t, "scans_targets")
	sortBy := schemaProperty(t, spec.Tool.RawInputSchema, flagProperty(t, spec, "sort-by"))

	got := enumFromProperty(t, sortBy)
	if strings.Join(got, ",") != enumStringList(v3.AllowedListScanTargetsSortTypeEnumValues) {
		t.Fatalf("scans_targets sort_by enum = %v, want %q", got, enumStringList(v3.AllowedListScanTargetsSortTypeEnumValues))
	}

	if !slices.Contains(got, "TYPE") {
		t.Fatalf("scans_targets sort_by enum = %v, want TYPE", got)
	}
}
