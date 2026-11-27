package uade

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// dropFirst closes the connection without answering for the first n requests
// -- what the portal does intermittently to authenticated requests -- and
// answers normally afterwards.
func dropFirst(t *testing.T, n int32, status int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= n {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				t.Fatal(err)
			}
			conn.Close()
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(server.Close)
	return server, &calls
}

func TestFetchRetriesOnceWhenThePortalDropsTheConnection(t *testing.T) {
	server, calls := dropFirst(t, 1, http.StatusOK)
	client, _ := NewClient(server.URL)

	body, err := client.Fetch(context.Background(), "/", "u", "p")

	if err != nil || body != "ok" {
		t.Fatalf("body=%q err=%v, want the retry to succeed", body, err)
	}
	if calls.Load() != 2 {
		t.Fatalf("requests = %d, want 2", calls.Load())
	}
}

func TestPostbackRetriesOnceWhenThePortalDropsTheConnection(t *testing.T) {
	server, calls := dropFirst(t, 1, http.StatusOK)
	client, _ := NewClient(server.URL)

	if _, err := client.PostbackWithCredentials(context.Background(), "/", FormState{}, map[string]string{"q": "1"}, "u", "p"); err != nil {
		t.Fatalf("err = %v, want the retry to succeed", err)
	}
	if calls.Load() != 2 {
		t.Fatalf("requests = %d, want 2", calls.Load())
	}
}

// Only once: a portal that keeps dropping gets two attempts, not a loop.
func TestFetchGivesUpAfterOneRetry(t *testing.T) {
	server, calls := dropFirst(t, 100, http.StatusOK)
	client, _ := NewClient(server.URL)

	if _, err := client.Fetch(context.Background(), "/", "u", "p"); err == nil {
		t.Fatal("want an error when every attempt is dropped")
	}
	if calls.Load() != 2 {
		t.Fatalf("requests = %d, want exactly 2", calls.Load())
	}
}

// A real answer is never retried: 401, 429 and 5xx are the portal's word.
func TestFetchDoesNotRetryARealAnswer(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusInternalServerError} {
		server, calls := dropFirst(t, 0, status)
		client, _ := NewClient(server.URL)

		_, _ = client.Fetch(context.Background(), "/", "u", "p")

		if calls.Load() != 1 {
			t.Fatalf("status %d: requests = %d, want 1", status, calls.Load())
		}
	}
}
