package uade

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The portal probe compares a request with credentials against one with no
// Authorization header at all. "No header" has to be exactly that: an empty
// username still produced "Basic Og==", which is a (wrong) credential, not
// its absence.
func TestSkipBasicAuthSendsNoAuthorizationHeader(t *testing.T) {
	var seen []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	client, err := NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = client.Fetch(context.Background(), "/", "user", "pass"); err != nil {
		t.Fatal(err)
	}
	client.SkipBasicAuth = true
	if _, err = client.Fetch(context.Background(), "/", "user", "pass"); err != nil {
		t.Fatal(err)
	}
	if _, err = client.PostbackWithCredentials(context.Background(), "/", FormState{}, map[string]string{}, "user", "pass"); err != nil {
		t.Fatal(err)
	}

	if seen[0] == "" {
		t.Fatal("default request carried no credentials; the existing behavior changed")
	}
	if seen[1] != "" || seen[2] != "" {
		t.Fatalf("SkipBasicAuth requests sent Authorization %q / %q", seen[1], seen[2])
	}
}
