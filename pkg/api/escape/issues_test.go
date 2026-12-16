package escape

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	v3 "github.com/Escape-Technologies/cli/pkg/api/v3"
)

// serveIssuesError answers every request with a 400 and the given body, the way
// the public API answers a rejected list query.
func serveIssuesError(t *testing.T, body string) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	t.Setenv("ESCAPE_API_URL", server.URL)
	t.Setenv("ESCAPE_API_KEY", "00000000-0000-0000-0000-000000000000")
	t.Setenv("ESCAPE_AUTHORIZATION", "")
}

func TestListIssuesDecodesInvalidCursorError(t *testing.T) {
	serveIssuesError(t, `{"message":"Invalid cursor","details":"cursor expired"}`)

	_, _, _, err := ListIssues(context.Background(), "stale", nil, "", "", 0)

	var apiErr *v3.GenericOpenAPIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want a generated client error in the chain", err)
	}

	if apiErr.Error() != "400 Bad Request" {
		t.Fatalf("client error = %q, want %q", apiErr.Error(), "400 Bad Request")
	}

	if err.Error() != "api error: Invalid cursor: cursor expired" {
		t.Fatalf("err = %q", err.Error())
	}
}

// The validation hook answers every rejected query with message "Bad Request".
// The CLI prints each error of the chain, so a client error that failed to
// decode this body showed up as "Bad Request is not a valid ENUMPROPERTIESMESSAGE".
func TestListIssuesDecodesValidationError(t *testing.T) {
	serveIssuesError(t, `{"message":"Bad Request","details":"sortType: Invalid option: expected one of \"ASSET\"|\"LAST_SEEN\"|\"SEVERITY\""}`)

	_, _, _, err := ListIssues(context.Background(), "", nil, "FIRST_SEEN", "", 0)

	var apiErr *v3.GenericOpenAPIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want a generated client error in the chain", err)
	}

	if apiErr.Error() != "400 Bad Request" {
		t.Fatalf("client error = %q, want %q", apiErr.Error(), "400 Bad Request")
	}

	if err.Error() != `api error: Bad Request: sortType: Invalid option: expected one of "ASSET"|"LAST_SEEN"|"SEVERITY"` {
		t.Fatalf("err = %q", err.Error())
	}
}
