package discordhttp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type bootDiscord struct {
	mu         sync.Mutex
	puts       []string
	guildPages [][]string
	failGuilds bool
	guildCalls int
}

func (b *bootDiscord) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b.mu.Lock()
		defer b.mu.Unlock()
		if r.Header.Get("Authorization") != "Bot token" {
			t.Errorf("%s %s without the bot token", r.Method, r.URL.Path)
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/users/@me/guilds":
			b.guildCalls++
			if b.failGuilds {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			page := []map[string]string{}
			if b.guildCalls-1 < len(b.guildPages) {
				for _, id := range b.guildPages[b.guildCalls-1] {
					page = append(page, map[string]string{"id": id})
				}
			}
			_ = json.NewEncoder(w).Encode(page)
		case r.Method == http.MethodPut:
			b.puts = append(b.puts, r.URL.Path)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("[]"))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}
}

// Registering the commands must not depend on Discord's gateway parsing a
// guild: a single unparseable GUILD_CREATE (a new channel type) kept the
// commands from being registered for weeks, silently.
func TestBootConvergenceListsGuildsOverRESTAndRegisters(t *testing.T) {
	fake := &bootDiscord{guildPages: [][]string{{"g1", "g2"}}}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()

	result, err := ConvergeAtBoot(context.Background(), server.Client(), server.URL, "token", "app")

	if err != nil || result.GuildListErr != nil {
		t.Fatalf("err=%v guildErr=%v", err, result.GuildListErr)
	}
	want := "/applications/app/commands,/applications/app/guilds/g1/commands,/applications/app/guilds/g2/commands"
	if strings.Join(fake.puts, ",") != want {
		t.Fatalf("PUTs = %v, want %s", fake.puts, want)
	}
	if result.Commands != len(GlobalCommands()) || result.Guilds != 2 {
		t.Fatalf("result = %+v", result)
	}
}

// If the guild list cannot be fetched, the global commands are still
// registered; only the cleanup of old guild-scoped copies is skipped.
func TestBootConvergenceRegistersEvenWhenGuildsCannotBeListed(t *testing.T) {
	fake := &bootDiscord{failGuilds: true}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()

	result, err := ConvergeAtBoot(context.Background(), server.Client(), server.URL, "token", "app")

	if err != nil {
		t.Fatalf("global registration failed: %v", err)
	}
	if result.GuildListErr == nil {
		t.Fatal("guild listing failure not reported")
	}
	if len(fake.puts) != 1 || fake.puts[0] != "/applications/app/commands" {
		t.Fatalf("PUTs = %v, want only the global set", fake.puts)
	}
}

// Discord returns at most 200 guilds per page; a full page means ask again.
func TestListBotGuildsFollowsPagination(t *testing.T) {
	first := make([]string, 200)
	for i := range first {
		first[i] = "a" + string(rune('A'+i%26)) + strings.Repeat("x", i/26)
	}
	fake := &bootDiscord{guildPages: [][]string{first, {"last"}}}
	server := httptest.NewServer(fake.handler(t))
	defer server.Close()

	guilds, err := ListBotGuilds(context.Background(), server.Client(), server.URL, "token")

	if err != nil || len(guilds) != 201 || guilds[200] != "last" {
		t.Fatalf("guilds=%d err=%v", len(guilds), err)
	}
}
