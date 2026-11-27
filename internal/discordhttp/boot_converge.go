package discordhttp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
)

// BootConvergence reports what ConvergeAtBoot did.
type BootConvergence struct {
	Commands int
	Guilds   int
	// GuildListErr is set when the guild list could not be fetched. The
	// global commands are registered anyway; only the cleanup of old
	// guild-scoped copies was skipped.
	GuildListErr error
}

// ConvergeAtBoot registers the global commands as soon as the process starts,
// listing the bot's guilds over REST instead of waiting for the gateway's
// guild cache. Registration used to run only on GuildsReady, which never
// fires when the gateway cannot parse a guild: one new channel type in one
// server kept every command change from reaching Discord for weeks.
func ConvergeAtBoot(ctx context.Context, client *http.Client, apiBase, token, applicationID string) (BootConvergence, error) {
	guilds, listErr := ListBotGuilds(ctx, client, apiBase, token)
	if listErr != nil {
		guilds = nil
	}
	if err := ConvergeCommands(ctx, client, apiBase, token, applicationID, guilds); err != nil {
		return BootConvergence{GuildListErr: listErr}, err
	}
	return BootConvergence{Commands: len(GlobalCommands()), Guilds: len(guilds), GuildListErr: listErr}, nil
}

// guildPageSize is Discord's maximum for GET /users/@me/guilds.
const guildPageSize = 200

// ListBotGuilds returns the ids of every guild the bot is in, following
// Discord's pagination.
func ListBotGuilds(ctx context.Context, client *http.Client, apiBase, token string) ([]string, error) {
	if client == nil {
		client = http.DefaultClient
	}
	if apiBase == "" {
		apiBase = "https://discord.com/api/v10"
	}
	var ids []string
	after := ""
	for {
		query := url.Values{"limit": {fmt.Sprint(guildPageSize)}}
		if after != "" {
			query.Set("after", after)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, apiBase+"/users/@me/guilds?"+query.Encode(), nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bot "+token)
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("discord list guilds: status %d", resp.StatusCode)
		}
		var page []struct {
			ID string `json:"id"`
		}
		if err = json.Unmarshal(body, &page); err != nil {
			return nil, err
		}
		for _, g := range page {
			ids = append(ids, g.ID)
		}
		if len(page) < guildPageSize {
			return ids, nil
		}
		after = page[len(page)-1].ID
	}
}
