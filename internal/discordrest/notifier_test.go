package discordrest

import (
	"reflect"
	"testing"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/snowflake/v2"
)

func TestMessageCreateDeniesMentionsByDefault(t *testing.T) {
	message := dmMessageCreate("hostile @everyone <@123456789>", "uade-0123456789abcdef0123", nil)
	if message.Nonce != "uade-0123456789abcdef0123" || !message.EnforceNonce {
		t.Fatalf("nonce/enforce = %q/%v", message.Nonce, message.EnforceNonce)
	}
	if message.AllowedMentions == nil {
		t.Fatal("AllowedMentions = nil")
	}
	if len(message.AllowedMentions.Parse) != 0 || len(message.AllowedMentions.Roles) != 0 || len(message.AllowedMentions.Users) != 0 {
		t.Fatalf("DM allowed mentions = %#v, want deny all", message.AllowedMentions)
	}
}

func TestMessageCreateEmptyNonceDisablesEnforcementAndDeniesMentions(t *testing.T) {
	message := dmMessageCreate("hostile @everyone <@123456789>", "", nil)
	if message.Nonce != "" || message.EnforceNonce {
		t.Fatalf("empty nonce/enforce = %q/%v, want empty/false", message.Nonce, message.EnforceNonce)
	}
	if message.AllowedMentions == nil || len(message.AllowedMentions.Parse) != 0 || len(message.AllowedMentions.Roles) != 0 || len(message.AllowedMentions.Users) != 0 {
		t.Fatalf("DM allowed mentions = %#v, want deny all", message.AllowedMentions)
	}
}

func TestMessageCreateGenericDeniesMentionsByDefault(t *testing.T) {
	message := genericMessageCreate("hostile @everyone <@123456789>", nil)
	if message.EnforceNonce || message.Nonce != "" {
		t.Fatalf("generic nonce/enforce = %q/%v, want empty/false", message.Nonce, message.EnforceNonce)
	}
	if message.AllowedMentions == nil || len(message.AllowedMentions.Parse) != 0 || len(message.AllowedMentions.Roles) != 0 || len(message.AllowedMentions.Users) != 0 {
		t.Fatalf("generic allowed mentions = %#v, want deny all", message.AllowedMentions)
	}
}

func TestMessageCreateMentionAllowsOnlyOwner(t *testing.T) {
	message, err := mentionMessageCreate("123456789", "<@123456789> hostile @everyone <@987654321>", "uade-abcdef0123456789abcd", nil)
	if err != nil {
		t.Fatal(err)
	}
	if !message.EnforceNonce || message.AllowedMentions == nil {
		t.Fatalf("enforce/allowed mentions = %v/%#v", message.EnforceNonce, message.AllowedMentions)
	}
	if len(message.AllowedMentions.Parse) != 0 || len(message.AllowedMentions.Roles) != 0 {
		t.Fatalf("parse/roles = %#v/%#v, want empty", message.AllowedMentions.Parse, message.AllowedMentions.Roles)
	}
	wantUsers := []snowflake.ID{snowflake.ID(123456789)}
	if !reflect.DeepEqual(message.AllowedMentions.Users, wantUsers) {
		t.Fatalf("users = %#v, want %#v", message.AllowedMentions.Users, wantUsers)
	}
}

func TestNotifierConstructs(t *testing.T) { _ = New("") }

func TestVacancyActionRow(t *testing.T) {
	row := VacancyActionRow("42")
	buttons := actionRowButtons(row)
	if len(buttons) != 3 {
		t.Fatalf("buttons = %d, want 3", len(buttons))
	}
	if buttons[0].CustomID != "pausar_job:42" || buttons[0].Style != discord.ButtonStyleSecondary || buttons[0].Label != "Pausar" {
		t.Fatalf("pause button = %+v", buttons[0])
	}
	if buttons[1].CustomID != "detener_job:42" || buttons[1].Style != discord.ButtonStyleDanger || buttons[1].Label != "Detener busqueda" {
		t.Fatalf("stop button = %+v", buttons[1])
	}
	if buttons[2].Style != discord.ButtonStyleLink || buttons[2].URL != uadePortalURL || buttons[2].Label != "Abrir UADE" {
		t.Fatalf("link button = %+v", buttons[2])
	}
}

func TestVacancyInsistentActionRow(t *testing.T) {
	row := VacancyInsistentActionRow("42")
	buttons := actionRowButtons(row)
	if len(buttons) != 4 {
		t.Fatalf("buttons = %d, want 4", len(buttons))
	}
	if buttons[0].CustomID != "silenciar_job:42" || buttons[0].Style != discord.ButtonStylePrimary || buttons[0].Label != "Silenciar alarma" {
		t.Fatalf("silence button = %+v", buttons[0])
	}
	if buttons[1].CustomID != "pausar_job:42" || buttons[2].CustomID != "detener_job:42" || buttons[3].Style != discord.ButtonStyleLink {
		t.Fatalf("remaining buttons = %+v", buttons[1:])
	}
}

// actionRowButtons lists the buttons of an action row (disgo v0.20 dropped
// ActionRowComponent.Buttons).
func actionRowButtons(row discord.ActionRowComponent) []discord.ButtonComponent {
	var out []discord.ButtonComponent
	for _, component := range row.Components {
		if button, ok := component.(discord.ButtonComponent); ok {
			out = append(out, button)
		}
	}
	return out
}
