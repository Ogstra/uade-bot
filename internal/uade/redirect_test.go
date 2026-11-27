package uade

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A refused redirect reports where it was going -- only the host, which is
// not secret, never the path or the query that carries param= -- so a
// diagnosis can tell "the portal sends us elsewhere" from a network failure.
func TestRefusedRedirectNamesOnlyTheTargetHost(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://otro-host.uade.edu.ar/Login.aspx?param=SECRETO", http.StatusFound)
	}))
	defer server.Close()
	client, err := NewClient(server.URL)
	if err != nil {
		t.Fatal(err)
	}

	_, err = client.Fetch(context.Background(), "/x?param=SECRETO", "u", "p")

	var redirect *RedirectError
	if !errors.As(err, &redirect) {
		t.Fatalf("err = %v, want a RedirectError", err)
	}
	if redirect.Host != "otro-host.uade.edu.ar" {
		t.Fatalf("host = %q", redirect.Host)
	}
	if strings.Contains(redirect.Error(), "SECRETO") || strings.Contains(redirect.Error(), "Login.aspx") {
		t.Fatalf("redirect error leaks the target path or query: %q", redirect.Error())
	}
}
