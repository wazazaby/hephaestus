package main

import (
	"context"
	"encoding/json"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/wazazaby/ashcam-go"
	"go.uber.org/zap"
)

var nameOption = []*discordgo.ApplicationCommandOption{{
	Type:         discordgo.ApplicationCommandOptionString,
	Name:         "name",
	Description:  "Volcano name",
	Required:     true,
	Autocomplete: true,
}}

var commands = []*discordgo.ApplicationCommand{
	{Name: "volcano", Description: "Facts, alert level and a live view of a volcano", Options: nameOption},
	{Name: "webcam", Description: "Latest webcam images of a volcano", Options: nameOption},
	{Name: "timelapse", Description: "The last 24 hours of a volcano as a GIF", Options: nameOption},
	{Name: "compare", Description: "A webcam view next to its clear day reference", Options: nameOption},
	{Name: "notice", Description: "The latest observatory bulletin about a volcano", Options: nameOption},
	{Name: "status", Description: "Volcanoes currently above the normal alert level"},
	{Name: "activity", Description: "Webcam images recently flagged as showing volcanic activity"},
	{Name: "random", Description: "A random volcano"},
	{
		Name:                     "alerts",
		Description:              "Post alert level changes in a channel, or stop posting them when no channel is given",
		DefaultMemberPermissions: new(int64(discordgo.PermissionManageGuild)),
		Options: []*discordgo.ApplicationCommandOption{{
			Type:         discordgo.ApplicationCommandOptionChannel,
			Name:         "channel",
			Description:  "Where to post",
			ChannelTypes: []discordgo.ChannelType{discordgo.ChannelTypeGuildText},
		}},
	},
}

// alertsFile keeps the channels subscribed with /alerts across restarts.
const alertsFile = "alerts.json"

type bot struct {
	logger  *zap.Logger
	client  *ashcam.Client
	current atomic.Pointer[snapshot]

	alertsMu sync.Mutex
	// alertChannels maps a server to the channel its alerts are posted in.
	alertChannels map[string]string
}

// reply is what a command answers with: a text, or embeds that can point at
// attached files.
type reply struct {
	content string
	embeds  []*discordgo.MessageEmbed
	files   []*discordgo.File
}

// handle answers a slash command, or the autocomplete of its volcano name.
func (b *bot) handle(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) {
	snap := b.current.Load()
	data := i.ApplicationCommandData()

	if i.Type == discordgo.InteractionApplicationCommandAutocomplete {
		query := strings.ToLower(data.Options[0].StringValue())
		var choices []*discordgo.ApplicationCommandOptionChoice
		for _, v := range snap.volcanoes {
			if len(choices) < 25 && strings.Contains(strings.ToLower(v.Name), query) && snap.usable(data.Name, v) {
				choices = append(choices, &discordgo.ApplicationCommandOptionChoice{Name: v.Name, Value: v.VNum})
			}
		}
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionApplicationCommandAutocompleteResult,
			Data: &discordgo.InteractionResponseData{Choices: choices},
		})
		return
	}

	// USGS can be slower than the 3 seconds Discord gives us to answer.
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
	}); err != nil {
		b.logger.Error("unable to acknowledge interaction", zap.Error(err))
		return
	}

	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	r, err := b.answer(ctx, s, i, snap)
	if err != nil {
		b.logger.Error("unable to answer command", zap.String("command", data.Name), zap.Error(err))
		r = reply{content: "USGS is not answering right now, try again in a bit."}
	}
	edit := discordgo.WebhookEdit{Files: r.files}
	if r.content != "" {
		edit.Content = &r.content
	} else {
		edit.Embeds = &r.embeds
	}
	if _, err := s.InteractionResponseEdit(i.Interaction, &edit); err != nil {
		b.logger.Error("unable to respond to interaction", zap.String("command", data.Name), zap.Error(err))
	}
}

func (b *bot) answer(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, snap *snapshot) (reply, error) {
	data := i.ApplicationCommandData()

	switch data.Name {
	case "status":
		return reply{embeds: []*discordgo.MessageEmbed{statusEmbed(snap)}}, nil
	case "activity":
		embeds, err := activityEmbeds(ctx, b.client, snap)
		if err == nil && len(embeds) == 0 {
			return reply{content: "USGS flagged no image as volcanic activity in the last 30 days."}, nil
		}
		return reply{embeds: embeds}, err
	case "alerts":
		return reply{content: b.subscribe(s, i.GuildID, data.Options)}, nil
	}

	// Every other command is about one volcano.
	var v volcano
	if data.Name == "random" {
		withWebcams := slices.DeleteFunc(slices.Clone(snap.volcanoes), func(v volcano) bool {
			return len(snap.webcams[v.VNum]) == 0
		})
		v = withWebcams[rand.IntN(len(withWebcams))]
	} else {
		// The value is a volcano number when picked from the autocomplete,
		// whatever the user typed otherwise.
		query := data.Options[0].StringValue()
		idx := slices.IndexFunc(snap.volcanoes, func(v volcano) bool {
			return v.VNum == query || strings.EqualFold(v.Name, query)
		})
		if idx < 0 {
			return reply{content: "I don't know that volcano, pick one from the suggestions."}, nil
		}
		v = snap.volcanoes[idx]
	}
	if !snap.usable(data.Name, v) {
		return reply{content: "I have nothing to show for " + v.Name + " here, the suggestions only list the volcanoes that work."}, nil
	}
	color, _ := colorOf(v.ColorCode)
	cams := snap.webcams[v.VNum]

	switch data.Name {
	case "webcam":
		return reply{embeds: webcamEmbeds(cams, color)}, nil
	case "compare":
		return reply{embeds: compareEmbeds(cams[slices.IndexFunc(cams, hasClearImage)], color)}, nil
	case "timelapse":
		animation, err := timelapse(ctx, b.client, cams[0])
		if err != nil {
			return reply{}, err
		}
		return reply{
			files: []*discordgo.File{{Name: "timelapse.gif", ContentType: "image/gif", Reader: animation}},
			embeds: []*discordgo.MessageEmbed{{
				Title:       cams[0].Name,
				URL:         cams[0].ExternalURL,
				Description: "The last 24 hours.",
				Color:       color,
				Image:       &discordgo.MessageEmbedImage{URL: "attachment://timelapse.gif"},
			}},
		}, nil
	case "notice":
		embed, err := noticeEmbed(ctx, v)
		return reply{embeds: []*discordgo.MessageEmbed{embed}}, err
	}
	embed, err := volcanoEmbed(ctx, snap, v)
	return reply{embeds: []*discordgo.MessageEmbed{embed}}, err
}

// subscribe points the alerts of a server at a channel, or stops them when no
// channel is given, and returns what to tell the user.
func (b *bot) subscribe(s *discordgo.Session, guild string, options []*discordgo.ApplicationCommandInteractionDataOption) string {
	if guild == "" {
		return "Alerts only work in a server."
	}

	b.alertsMu.Lock()
	defer b.alertsMu.Unlock()
	content := "Alert level changes are no longer posted in this server."
	if len(options) == 0 {
		delete(b.alertChannels, guild)
	} else {
		channel := options[0].ChannelValue(nil).ID
		// Posting right away proves the bot can write there.
		if _, err := s.ChannelMessageSend(channel, "🌋 Volcano alert level changes will be posted here."); err != nil {
			return "I can't post in <#" + channel + ">, give me access to it first."
		}
		b.alertChannels[guild] = channel
		content = "Alert level changes will be posted in <#" + channel + ">."
	}

	saved, _ := json.Marshal(b.alertChannels)
	if err := os.WriteFile(alertsFile, saved, 0o600); err != nil {
		b.logger.Error("unable to save alerts file", zap.Error(err))
	}
	return content
}

// watch reloads the volcanoes every 5 minutes and posts the alert level
// changes in the channels subscribed with /alerts.
func (b *bot) watch(ctx context.Context, session *discordgo.Session) {
	for range time.Tick(5 * time.Minute) {
		snap, err := load(ctx, b.client)
		if err != nil {
			b.logger.Error("unable to refresh volcanoes", zap.Error(err))
			continue
		}
		embeds := alertEmbeds(b.current.Swap(snap), snap)

		b.alertsMu.Lock()
		channels := slices.Collect(maps.Values(b.alertChannels))
		b.alertsMu.Unlock()
		for _, embed := range embeds {
			b.logger.Info("alert level changed", zap.String("alert", embed.Title))
			for _, channel := range channels {
				if _, err := session.ChannelMessageSendEmbed(channel, embed); err != nil {
					b.logger.Error("unable to post alert", zap.String("channel", channel), zap.Error(err))
				}
			}
		}
	}
}
