package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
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
	{Name: "sun", Description: "Sunrise, sunset and daylight at a volcano", Options: nameOption},
	{Name: "history", Description: "What a volcano did over the last year, from its notices for aviation", Options: nameOption},
	{Name: "month", Description: "The last 30 days of a volcano as a GIF, one image a day", Options: nameOption},
	{Name: "quiz", Description: "Guess the volcano from a webcam image"},
	{
		Name:        "map",
		Description: "The monitored volcanoes of a region on a map, colored by alert level",
		Options: []*discordgo.ApplicationCommandOption{{
			Type:        discordgo.ApplicationCommandOptionString,
			Name:        "region",
			Description: "Which region, the one of the most active volcano by default",
			Choices: []*discordgo.ApplicationCommandOptionChoice{
				{Name: "Alaska", Value: "Alaska"},
				{Name: "The West", Value: "The West"},
				{Name: "Hawaii", Value: "Hawaii"},
			},
		}},
	},
	{
		Name:                     "digest",
		Description:              "Post a daily summary in a channel, or stop posting it when no channel is given",
		DefaultMemberPermissions: new(int64(discordgo.PermissionManageGuild)),
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:         discordgo.ApplicationCommandOptionChannel,
				Name:         "channel",
				Description:  "Where to post",
				ChannelTypes: []discordgo.ChannelType{discordgo.ChannelTypeGuildText},
			},
			{
				Type:        discordgo.ApplicationCommandOptionInteger,
				Name:        "hour",
				Description: "The hour to post at, in UTC (8 by default)",
				MinValue:    new(0.0),
				MaxValue:    23,
			},
		},
	},
	{
		Name:                     "follows",
		Description:              "What /alerts, /digest and /follow have set up in this server",
		DefaultMemberPermissions: new(int64(discordgo.PermissionManageGuild)),
	},
	{
		Name:        "nearby",
		Description: "Webcams around a volcano, nearest first",
		Options: append(slices.Clone(nameOption), &discordgo.ApplicationCommandOption{
			Type:        discordgo.ApplicationCommandOptionInteger,
			Name:        "radius",
			Description: "How far to look, in km (100 by default)",
			MinValue:    new(1.0),
			MaxValue:    500,
		}),
	},
	{
		Name:                     "follow",
		Description:              "Post the new daytime webcam images of a volcano in this channel, or stop when no volcano is given",
		DefaultMemberPermissions: new(int64(discordgo.PermissionManageGuild)),
		Options: []*discordgo.ApplicationCommandOption{
			{
				Type:         discordgo.ApplicationCommandOptionString,
				Name:         "name",
				Description:  "Volcano name",
				Autocomplete: true,
			},
			{
				Type:        discordgo.ApplicationCommandOptionInteger,
				Name:        "every",
				Description: "Minutes to leave between two images (30 by default)",
				MinValue:    new(5.0),
				MaxValue:    1440,
			},
		},
	},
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

// These files keep what /alerts, /follow and /digest set up across restarts.
const (
	alertsFile  = "alerts.json"
	followsFile = "follows.json"
	digestsFile = "digests.json"
)

// digest is the daily summary of a server.
type digest struct {
	Channel string `json:"channel"`
	// Hour is the UTC hour it is posted at, Day the last day it was.
	Hour int    `json:"hour"`
	Day  string `json:"day"`
}

// follow is a webcam whose new images are posted in a channel.
type follow struct {
	Guild   string `json:"guild"`
	Webcam  string `json:"webcam"`
	Name    string `json:"name"`
	Minutes int64  `json:"minutes"`
}

type bot struct {
	logger  *zap.Logger
	client  *ashcam.Client
	current atomic.Pointer[snapshot]

	alertsMu sync.Mutex
	// alertChannels maps a server to the channel its alerts are posted in,
	// digests to its daily summary.
	alertChannels map[string]string
	digests       map[string]digest

	followsMu sync.Mutex
	// follows maps a channel to the webcam followed in it, stops to what ends it.
	follows map[string]follow
	stops   map[string]context.CancelFunc
}

func option(data discordgo.ApplicationCommandInteractionData, name string) (*discordgo.ApplicationCommandInteractionDataOption, bool) {
	idx := slices.IndexFunc(data.Options, func(o *discordgo.ApplicationCommandInteractionDataOption) bool { return o.Name == name })
	if idx < 0 {
		return nil, false
	}
	return data.Options[idx], true
}

// reply is what a command answers with: a text, or embeds that can point at
// attached files and come with buttons.
type reply struct {
	content    string
	embeds     []*discordgo.MessageEmbed
	files      []*discordgo.File
	components []discordgo.MessageComponent
}

func (b *bot) save(file string, v any) {
	saved, _ := json.Marshal(v)
	if err := os.WriteFile(file, saved, 0o600); err != nil {
		b.logger.Error("unable to save file", zap.String("file", file), zap.Error(err))
	}
}

// handle answers a slash command, the autocomplete of its volcano name, or a
// click on a quiz button.
func (b *bot) handle(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) {
	snap := b.current.Load()
	if i.Type == discordgo.InteractionMessageComponent {
		b.guess(s, i, snap)
		return
	}
	data := i.ApplicationCommandData()

	if i.Type == discordgo.InteractionApplicationCommandAutocomplete {
		// The name is the only option with an autocomplete.
		name, _ := option(data, "name")
		query := strings.ToLower(name.StringValue())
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
	if r.components != nil {
		edit.Components = &r.components
	}
	if _, err := s.InteractionResponseEdit(i.Interaction, &edit); err != nil {
		b.logger.Error("unable to respond to interaction", zap.String("command", data.Name), zap.Error(err))
	}
}

func (b *bot) answer(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, snap *snapshot) (reply, error) {
	data := i.ApplicationCommandData()
	// A follow outlives the command that starts it, so it gets the bot's context.
	botCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()

	name, named := option(data, "name")
	switch {
	case data.Name == "status":
		return reply{embeds: []*discordgo.MessageEmbed{statusEmbed(snap)}}, nil
	case data.Name == "activity":
		embeds, err := activityEmbeds(ctx, b.client, snap)
		if err == nil && len(embeds) == 0 {
			return reply{content: "USGS flagged no image as volcanic activity in the last 30 days."}, nil
		}
		return reply{embeds: embeds}, err
	case data.Name == "alerts":
		return reply{content: b.subscribe(s, i.GuildID, data.Options)}, nil
	case data.Name == "follow" && !named:
		return reply{content: b.setFollow(botCtx, s, i, nil, 0)}, nil
	case data.Name == "digest":
		return reply{content: b.setDigest(ctx, s, i.GuildID, data, snap)}, nil
	case data.Name == "follows":
		return reply{content: b.setup(i.GuildID)}, nil
	case data.Name == "quiz":
		return b.quiz(ctx, snap)
	case data.Name == "map":
		region := "Alaska"
		if o, ok := option(data, "region"); ok {
			region = o.StringValue()
		} else {
			top := slices.MaxFunc(snap.volcanoes, func(a, b volcano) int { return cmp.Compare(rank(a.ColorCode), rank(b.ColorCode)) })
			at := snap.infos[top.VNum]
			for name, r := range regions {
				if at.Longitude >= r[0] && at.Latitude >= r[1] && at.Longitude <= r[2] && at.Latitude <= r[3] {
					region = name
				}
			}
		}
		drawn, legend, err := volcanoMap(ctx, b.client, snap, region)
		if err != nil {
			return reply{}, err
		}
		return reply{
			files: []*discordgo.File{{Name: "map.jpg", ContentType: "image/jpeg", Reader: drawn}},
			embeds: []*discordgo.MessageEmbed{{
				Title:       "Monitored volcanoes, " + region,
				URL:         "https://volcanoes.usgs.gov/hans-public/",
				Description: cmp.Or(strings.Join(legend, "\n"), "🟢 Every volcano here is quiet."),
				Color:       0xe67e22,
				Image:       &discordgo.MessageEmbedImage{URL: "attachment://map.jpg"},
				Footer:      &discordgo.MessageEmbedFooter{Text: "Map: USGS The National Map"},
			}},
		}, nil
	}

	// Every other command is about one volcano.
	var v volcano
	if data.Name == "random" {
		watched := snap.withWebcams()
		v = watched[rand.IntN(len(watched))]
	} else {
		// The value is a volcano number when picked from the autocomplete,
		// whatever the user typed otherwise.
		query := name.StringValue()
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
	case "month":
		// The webcam with the longest archive, some are a few days old.
		cam := slices.MinFunc(cams, func(a, b ashcam.Webcam) int { return a.FirstImage.Compare(b.FirstImage) })
		animation, err := monthlapse(ctx, b.client, cam)
		if err != nil {
			return reply{}, err
		}
		return reply{
			files: []*discordgo.File{{Name: "month.gif", ContentType: "image/gif", Reader: animation}},
			embeds: []*discordgo.MessageEmbed{{
				Title:       cam.Name,
				URL:         cam.ExternalURL,
				Description: "The last 30 days, one image a day.",
				Color:       color,
				Image:       &discordgo.MessageEmbedImage{URL: "attachment://month.gif"},
			}},
		}, nil
	case "sun":
		w, _ := snap.sunWebcam(v)
		return reply{embeds: []*discordgo.MessageEmbed{sunEmbed(v, w)}}, nil
	case "history":
		notices, err := vonas(ctx)
		if err != nil {
			return reply{}, err
		}
		return reply{embeds: []*discordgo.MessageEmbed{historyEmbed(v, snap.infos[v.VNum], notices)}}, nil
	case "nearby":
		info := snap.infos[v.VNum]
		radius := 100.0
		if o, ok := option(data, "radius"); ok {
			radius = float64(o.IntValue())
		}
		near := ashcam.Near(snap.catalog, info.Latitude, info.Longitude, radius)
		if len(near) == 0 {
			return reply{content: fmt.Sprintf("USGS has no located webcam within %.0f km of %s.", radius, v.Name)}, nil
		}
		return reply{embeds: []*discordgo.MessageEmbed{nearbyEmbed(v, info, near, radius, color)}}, nil
	case "follow":
		minutes := int64(30)
		if o, ok := option(data, "every"); ok {
			minutes = o.IntValue()
		}
		return reply{content: b.setFollow(botCtx, s, i, &cams[0], minutes)}, nil
	}
	return reply{embeds: []*discordgo.MessageEmbed{volcanoEmbed(snap, v)}}, nil
}

// quiz shows a webcam image and four volcanoes to pick its own from.
func (b *bot) quiz(ctx context.Context, snap *snapshot) (reply, error) {
	watched := snap.withWebcams()
	if len(watched) < 4 {
		return reply{content: "Too few volcanoes have a recent image for a quiz right now."}, nil
	}
	// A night image is a black rectangle, nobody can tell those apart.
	candidates := slices.DeleteFunc(slices.Clone(watched), func(v volcano) bool {
		return atNight(snap.webcams[v.VNum][0])
	})
	if len(candidates) == 0 {
		candidates = watched
	}
	answer := candidates[rand.IntN(len(candidates))]

	rand.Shuffle(len(watched), func(i, j int) { watched[i], watched[j] = watched[j], watched[i] })
	choices := []volcano{answer}
	for _, v := range watched {
		if len(choices) < 4 && v.VNum != answer.VNum {
			choices = append(choices, v)
		}
	}
	rand.Shuffle(len(choices), func(i, j int) { choices[i], choices[j] = choices[j], choices[i] })

	// The image is attached, its URL would give the webcam away.
	picture, err := b.client.Download(ctx, snap.webcams[answer.VNum][0].NewestImage.URL)
	if err != nil {
		return reply{}, fmt.Errorf("unable to download quiz image, err: %w", err)
	}
	var buttons []discordgo.MessageComponent
	for _, v := range choices {
		buttons = append(buttons, discordgo.Button{
			Label:    v.Name,
			Style:    discordgo.SecondaryButton,
			CustomID: "quiz:" + answer.VNum + ":" + v.VNum,
		})
	}
	return reply{
		files: []*discordgo.File{{Name: "quiz.jpg", ContentType: "image/jpeg", Reader: bytes.NewReader(picture)}},
		embeds: []*discordgo.MessageEmbed{{
			Title: "Which volcano is this?",
			Color: 0x3498db,
			Image: &discordgo.MessageEmbedImage{URL: "attachment://quiz.jpg"},
		}},
		components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: buttons}},
	}, nil
}

// guess settles a quiz on its first click: the buttons carry the answer and
// the volcano they stand for.
func (b *bot) guess(s *discordgo.Session, i *discordgo.InteractionCreate, snap *snapshot) {
	_, ids, _ := strings.Cut(i.MessageComponentData().CustomID, ":")
	answer, picked, _ := strings.Cut(ids, ":")
	name := func(vnum string) string { return snap.infos[vnum].Name }
	user := i.User
	if i.Member != nil {
		user = i.Member.User
	}

	embed := &discordgo.MessageEmbed{
		Title:       "It was " + name(answer),
		URL:         snap.infos[answer].URL,
		Description: fmt.Sprintf("❌ <@%s> said %s.", user.ID, name(picked)),
		Color:       0xe74c3c,
		Image:       &discordgo.MessageEmbedImage{URL: "attachment://quiz.jpg"},
	}
	if picked == answer {
		embed.Description = fmt.Sprintf("✅ <@%s> got it right.", user.ID)
		embed.Color = 0x2ecc71
	}
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: &discordgo.InteractionResponseData{
			Embeds:     []*discordgo.MessageEmbed{embed},
			Components: []discordgo.MessageComponent{},
		},
	}); err != nil {
		b.logger.Error("unable to settle quiz", zap.Error(err))
	}
}

// setDigest points the daily summary of a server at a channel, or stops it
// when no channel is given, and returns what to tell the user.
func (b *bot) setDigest(ctx context.Context, s *discordgo.Session, guild string, data discordgo.ApplicationCommandInteractionData, snap *snapshot) string {
	if guild == "" {
		return "The digest only works in a server."
	}

	content := "The digest is no longer posted in this server."
	d, subscribed := digest{Hour: 8, Day: time.Now().UTC().Format(time.DateOnly)}, false
	if o, ok := option(data, "hour"); ok {
		d.Hour = int(o.IntValue())
	}
	if o, ok := option(data, "channel"); ok {
		d.Channel = o.ChannelValue(nil).ID
		notices, err := vonas(ctx)
		if err != nil {
			return "USGS is not answering right now, try again in a bit."
		}
		// Posting one right away proves the bot can write there.
		if _, err := s.ChannelMessageSendEmbed(d.Channel, digestEmbed(snap, notices)); err != nil {
			return "I can't post in <#" + d.Channel + ">, give me access to it first."
		}
		subscribed = true
		content = fmt.Sprintf("The digest will be posted in <#%s> every day at %02d:00 UTC.", d.Channel, d.Hour)
	}

	b.alertsMu.Lock()
	defer b.alertsMu.Unlock()
	if subscribed {
		b.digests[guild] = d
	} else {
		delete(b.digests, guild)
	}
	b.save(digestsFile, b.digests)
	return content
}

// postDigests posts the daily summary of each server at its hour.
func (b *bot) postDigests(ctx context.Context, s *discordgo.Session) {
	for now := range time.Tick(time.Minute) {
		today := now.UTC().Format(time.DateOnly)
		b.alertsMu.Lock()
		due := maps.Collect(maps.All(b.digests))
		b.alertsMu.Unlock()
		maps.DeleteFunc(due, func(_ string, d digest) bool { return d.Hour != now.UTC().Hour() || d.Day == today })
		if len(due) == 0 {
			continue
		}

		notices, err := vonas(ctx)
		if err != nil {
			b.logger.Error("unable to get notices for the digest", zap.Error(err))
			continue
		}
		embed := digestEmbed(b.current.Load(), notices)
		for guild, d := range due {
			if _, err := s.ChannelMessageSendEmbed(d.Channel, embed); err != nil {
				b.logger.Error("unable to post digest", zap.String("channel", d.Channel), zap.Error(err))
			}
			d.Day = today
			b.alertsMu.Lock()
			// It may have been moved or stopped while this one was posted.
			if b.digests[guild].Channel == d.Channel {
				b.digests[guild] = d
			}
			b.save(digestsFile, b.digests)
			b.alertsMu.Unlock()
		}
	}
}

// setup tells what /alerts, /digest and /follow have set up in a server.
func (b *bot) setup(guild string) string {
	var lines []string
	b.alertsMu.Lock()
	if channel, ok := b.alertChannels[guild]; ok {
		lines = append(lines, "Alert level changes are posted in <#"+channel+">.")
	}
	if d, ok := b.digests[guild]; ok {
		lines = append(lines, fmt.Sprintf("The digest is posted in <#%s> every day at %02d:00 UTC.", d.Channel, d.Hour))
	}
	b.alertsMu.Unlock()

	b.followsMu.Lock()
	for channel, f := range b.follows {
		if f.Guild == guild {
			lines = append(lines, fmt.Sprintf("**%s** is followed in <#%s>, %d minutes apart at least.", f.Name, channel, f.Minutes))
		}
	}
	b.followsMu.Unlock()

	return cmp.Or(strings.Join(lines, "\n"), "Nothing is set up in this server.")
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

	b.save(alertsFile, b.alertChannels)
	return content
}

// setFollow makes the channel of a command follow a webcam, or stop following
// when there is none, and returns what to tell the user.
func (b *bot) setFollow(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, w *ashcam.Webcam, minutes int64) string {
	if i.GuildID == "" {
		return "Following only works in a server."
	}
	channel := i.ChannelID

	b.followsMu.Lock()
	defer b.followsMu.Unlock()
	if stop, ok := b.stops[channel]; ok {
		stop()
		delete(b.stops, channel)
		delete(b.follows, channel)
	}
	content := "No webcam is followed in this channel anymore."
	if w != nil {
		// Posting right away proves the bot can write there.
		if _, err := s.ChannelMessageSendEmbed(channel, followEmbed(w.Name, w.NewestImage)); err != nil {
			content = "I can't post in this channel, give me access to it first."
		} else {
			f := follow{Guild: i.GuildID, Webcam: w.Code, Name: w.Name, Minutes: minutes}
			b.follows[channel] = f
			b.startFollow(ctx, s, channel, f)
			content = fmt.Sprintf("Following **%s** here: its new daytime images, %d minutes apart at least. `/follow` alone stops it.", w.Name, minutes)
		}
	}

	b.save(followsFile, b.follows)
	return content
}

// startFollow posts the new images of a webcam in a channel until its entry
// in b.stops is called. followsMu must be held.
func (b *bot) startFollow(ctx context.Context, s *discordgo.Session, channel string, f follow) {
	ctx, b.stops[channel] = context.WithCancel(ctx)
	go func() {
		var posted time.Time
		// A watch ends when its first check fails, it is then started again.
		for ctx.Err() == nil {
			for img, err := range b.client.Watch(ctx, f.Webcam, time.Minute) {
				if err != nil {
					b.logger.Warn("unable to check followed webcam", zap.String("webcam", f.Webcam), zap.Error(err))
					continue
				}
				// Night images are mostly black.
				if time.Since(posted) < time.Duration(f.Minutes)*time.Minute || img.TimeOfDay == ashcam.Night {
					continue
				}
				if _, err := s.ChannelMessageSendEmbed(channel, followEmbed(f.Name, img)); err != nil {
					b.logger.Error("unable to post followed image", zap.String("channel", channel), zap.Error(err))
					continue
				}
				posted = time.Now()
			}
			select {
			case <-ctx.Done():
			case <-time.After(time.Minute):
			}
		}
	}()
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
