package main

import (
	"bytes"
	"cmp"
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

	var v volcano
	switch data.Name {
	case "status", "activity", "alerts":
	case "random":
		withWebcams := slices.DeleteFunc(slices.Clone(snap.volcanoes), func(v volcano) bool {
			return len(snap.webcams[v.VNum]) == 0
		})
		v = withWebcams[rand.IntN(len(withWebcams))]
	default:
		// The value is a volcano number when picked from the autocomplete,
		// whatever the user typed otherwise.
		query := data.Options[0].StringValue()
		idx := slices.IndexFunc(snap.volcanoes, func(v volcano) bool {
			return v.VNum == query || strings.EqualFold(v.Name, query)
		})
		if idx >= 0 {
			v = snap.volcanoes[idx]
		}
	}
	color, _ := colorOf(v.ColorCode)
	cams := snap.webcams[v.VNum]

	var (
		content string
		embeds  []*discordgo.MessageEmbed
		files   []*discordgo.File
		err     error
	)
	switch {
	case data.Name == "status":
		embeds = append(embeds, statusEmbed(snap))
	case data.Name == "activity":
		var res ashcam.ImagesResponse
		res, err = b.client.GetInterestingImages(ctx, 30)
		slices.SortFunc(res.Images, func(a, b ashcam.Image) int { return cmp.Compare(b.Timestamp, a.Timestamp) })
		for _, img := range res.Images[:min(len(res.Images), 4)] {
			embeds = append(embeds, &discordgo.MessageEmbed{
				Title:     cmp.Or(snap.names[img.WebcamCode], img.WebcamCode),
				Color:     0xe74c3c,
				Image:     &discordgo.MessageEmbedImage{URL: img.URL},
				Timestamp: img.Date.Format(time.RFC3339),
			})
		}
		if err == nil && len(embeds) == 0 {
			content = "USGS flagged no image as volcanic activity in the last 30 days."
		}
	case data.Name == "alerts" && i.GuildID == "":
		content = "Alerts only work in a server."
	case data.Name == "alerts":
		b.alertsMu.Lock()
		if len(data.Options) == 0 {
			delete(b.alertChannels, i.GuildID)
			content = "Alert level changes are no longer posted in this server."
		} else {
			channel := data.Options[0].ChannelValue(nil).ID
			// Posting right away proves the bot can write there.
			if _, err := s.ChannelMessageSend(channel, "🌋 Volcano alert level changes will be posted here."); err != nil {
				content = "I can't post in <#" + channel + ">, give me access to it first."
			} else {
				b.alertChannels[i.GuildID] = channel
				content = "Alert level changes will be posted in <#" + channel + ">."
			}
		}
		saved, _ := json.Marshal(b.alertChannels)
		b.alertsMu.Unlock()
		if err := os.WriteFile(alertsFile, saved, 0o600); err != nil {
			b.logger.Error("unable to save alerts file", zap.Error(err))
		}
	case v.VNum == "":
		content = "I don't know that volcano, pick one from the suggestions."
	case !snap.usable(data.Name, v):
		content = "I have nothing to show for " + v.Name + " here, the suggestions only list the volcanoes that work."
	case data.Name == "webcam":
		for _, w := range cams[:min(len(cams), 4)] {
			embeds = append(embeds, &discordgo.MessageEmbed{
				Title:     w.Name,
				URL:       w.ExternalURL,
				Color:     color,
				Image:     &discordgo.MessageEmbedImage{URL: w.NewestImage.URL},
				Timestamp: w.NewestImage.Date.Format(time.RFC3339),
			})
		}
	case data.Name == "compare":
		w := cams[slices.IndexFunc(cams, hasClearImage)]
		embeds = append(embeds,
			&discordgo.MessageEmbed{
				Title: w.Name + ", on a clear day",
				Color: color,
				Image: &discordgo.MessageEmbedImage{URL: w.ClearImageURL},
			},
			&discordgo.MessageEmbed{
				Title:     w.Name + ", now",
				Color:     color,
				Image:     &discordgo.MessageEmbedImage{URL: w.NewestImage.URL},
				Timestamp: w.NewestImage.Date.Format(time.RFC3339),
			},
		)
	case data.Name == "timelapse":
		var animation *bytes.Buffer
		animation, err = timelapse(ctx, b.client, cams[0])
		if err == nil {
			files = append(files, &discordgo.File{Name: "timelapse.gif", ContentType: "image/gif", Reader: animation})
			embeds = append(embeds, &discordgo.MessageEmbed{
				Title:       cams[0].Name,
				URL:         cams[0].ExternalURL,
				Description: "The last 24 hours.",
				Color:       color,
				Image:       &discordgo.MessageEmbedImage{URL: "attachment://timelapse.gif"},
			})
		}
	case data.Name == "notice":
		var embed *discordgo.MessageEmbed
		embed, err = noticeEmbed(ctx, v)
		embeds = append(embeds, embed)
	default:
		var embed *discordgo.MessageEmbed
		embed, err = volcanoEmbed(ctx, snap, v)
		embeds = append(embeds, embed)
	}

	edit := discordgo.WebhookEdit{Files: files}
	switch {
	case err != nil:
		b.logger.Error("unable to answer command", zap.String("command", data.Name), zap.String("volcano", v.Name), zap.Error(err))
		edit.Content = new("USGS is not answering right now, try again in a bit.")
	case content != "":
		edit.Content = &content
	default:
		edit.Embeds = &embeds
	}
	if _, err := s.InteractionResponseEdit(i.Interaction, &edit); err != nil {
		b.logger.Error("unable to respond to interaction", zap.String("command", data.Name), zap.Error(err))
	}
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
