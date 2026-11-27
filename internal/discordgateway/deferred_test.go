package discordgateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/Ogstra/uade-bot/internal/discordhttp"
)

type recordedEdit struct {
	appID, token string
	response     discordhttp.InteractionResponse
}

func captureEdits(t *testing.T) (*[]recordedEdit, *sync.Mutex) {
	t.Helper()
	var mu sync.Mutex
	edits := []recordedEdit{}
	previous := editOriginal
	editOriginal = func(_ context.Context, appID, token string, response discordhttp.InteractionResponse) error {
		mu.Lock()
		defer mu.Unlock()
		edits = append(edits, recordedEdit{appID, token, response})
		return nil
	}
	t.Cleanup(func() { editOriginal = previous })
	return &edits, &mu
}

func deferredDispatcher(run func(context.Context) (discordhttp.InteractionResponse, error)) fakeDispatcher {
	return fakeDispatcher{fn: func(context.Context, discordhttp.Interaction) (discordhttp.InteractionResponse, error) {
		return discordhttp.InteractionResponse{Type: 5, Data: map[string]any{"flags": 64}, Deferred: run}, nil
	}}
}

// A slow command answers "thinking" right away, then edits that answer with
// the real result once the slow work is done.
func TestDeferredCommandAcknowledgesThenEditsTheAnswer(t *testing.T) {
	edits, mu := captureEdits(t)
	final := discordhttp.InteractionResponse{Type: 4, Data: map[string]any{"embeds": []any{map[string]any{"description": "listo"}}, "flags": 64}}
	var first discordhttp.InteractionResponse
	respond := func(_ context.Context, _, _ string, response discordhttp.InteractionResponse) error {
		first = response
		return nil
	}

	err := runInteractionPipeline(deferredDispatcher(func(context.Context) (discordhttp.InteractionResponse, error) { return final, nil }), "id", "tok", discordhttp.Interaction{ApplicationID: "app"}, respond)
	if err != nil {
		t.Fatal(err)
	}

	if first.Type != 5 {
		t.Fatalf("first callback type = %d, want 5 (deferred)", first.Type)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(*edits) != 1 || (*edits)[0].appID != "app" || (*edits)[0].token != "tok" {
		t.Fatalf("edits = %+v, want one edit of the original response", *edits)
	}
	data, _ := (*edits)[0].response.Data.(map[string]any)
	if embeds, _ := data["embeds"].([]any); len(embeds) != 1 {
		t.Fatalf("edited response = %+v, want the final card", (*edits)[0].response)
	}
}

// The slow part gets far more than the 2.4s interaction deadline: that limit
// only applies to the first acknowledgement.
func TestDeferredWorkGetsItsOwnLongDeadline(t *testing.T) {
	captureEdits(t)
	var remaining time.Duration
	run := func(ctx context.Context) (discordhttp.InteractionResponse, error) {
		if deadline, ok := ctx.Deadline(); ok {
			remaining = time.Until(deadline)
		}
		return discordhttp.InteractionResponse{Type: 4, Data: map[string]any{"content": "ok"}}, nil
	}
	respond := func(context.Context, string, string, discordhttp.InteractionResponse) error { return nil }

	if err := runInteractionPipeline(deferredDispatcher(run), "id", "tok", discordhttp.Interaction{ApplicationID: "app"}, respond); err != nil {
		t.Fatal(err)
	}
	if remaining < 30*time.Second {
		t.Fatalf("deferred deadline = %v, want well beyond the interaction deadline", remaining)
	}
}

// A failure in the slow part still replaces the "thinking" placeholder, with
// the generic error -- never leaving the user staring at it forever.
func TestDeferredFailureStillEditsTheAnswer(t *testing.T) {
	edits, mu := captureEdits(t)
	respond := func(context.Context, string, string, discordhttp.InteractionResponse) error { return nil }

	_ = runInteractionPipeline(deferredDispatcher(func(context.Context) (discordhttp.InteractionResponse, error) {
		return discordhttp.InteractionResponse{}, errors.New("boom")
	}), "id", "tok", discordhttp.Interaction{ApplicationID: "app"}, respond)

	mu.Lock()
	defer mu.Unlock()
	if len(*edits) != 1 {
		t.Fatalf("edits = %d, want 1", len(*edits))
	}
	if got := contentOf(t, (*edits)[0].response); got != internalErrorMessage {
		t.Fatalf("edited content = %q, want the generic error", got)
	}
}

// The edit goes to the interaction webhook's @original message with PATCH,
// carries the card, and drops flags (fixed when the placeholder was sent).
func TestEditOriginalPatchesTheInteractionWebhook(t *testing.T) {
	var method, path string
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method, path = r.Method, r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&body)
		if r.Header.Get("Authorization") != "" {
			t.Error("edit sent an Authorization header; the token in the URL is the credential")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	response := discordhttp.InteractionResponse{Type: 4, Data: map[string]any{"embeds": []any{map[string]any{"description": "x"}}, "flags": 64, "allowed_mentions": map[string]any{"parse": []string{}}}}
	if err := EditOriginal(context.Background(), server.Client(), server.URL, "app", "tok", response); err != nil {
		t.Fatal(err)
	}

	if method != http.MethodPatch || path != "/webhooks/app/tok/messages/@original" {
		t.Fatalf("%s %s, want PATCH /webhooks/app/tok/messages/@original", method, path)
	}
	if _, ok := body["flags"]; ok {
		t.Fatal("edit carried flags")
	}
	if _, ok := body["embeds"]; !ok {
		t.Fatal("edit dropped the card")
	}
}
