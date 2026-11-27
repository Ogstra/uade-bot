package discordgateway

import (
	"encoding/json"
	"testing"

	"github.com/disgoorg/disgo/gateway"
)

// A guild with a channel type the library did not know (20, the server-hub
// channel) made disgo v0.18 reject the whole GUILD_CREATE: the guild never
// became ready and command registration, which waited for that, never ran.
// The event must parse.
func TestGuildCreateWithAServerHubChannelParses(t *testing.T) {
	payload := `{"id":"1","name":"g","owner_id":"2","features":[],"roles":[],"emojis":[],"stickers":[],"members":[],"voice_states":[],"presences":[],"threads":[],"stage_instances":[],"guild_scheduled_events":[],"soundboard_sounds":[],"joined_at":"2026-07-12T18:07:57.425000+00:00","large":false,"member_count":9,"unavailable":false,"channels":[{"id":"10","type":0,"name":"general","position":0,"permission_overwrites":[],"flags":0},{"id":"11","type":20,"name":"server-hub","position":0,"permission_overwrites":[],"flags":0}]}`

	var event gateway.EventGuildCreate
	if err := json.Unmarshal([]byte(payload), &event); err != nil {
		t.Fatalf("GUILD_CREATE with a type 20 channel rejected: %v", err)
	}
	if event.ID.String() != "1" {
		t.Fatalf("guild id = %s", event.ID)
	}
}
