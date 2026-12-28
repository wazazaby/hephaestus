package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"maps"
	"math/rand/v2"
	"os"
	"path/filepath"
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
	{Name: "leaderboard", Description: "Who is best at the quiz in this server"},
	{Name: "eruptions", Description: "The volcanoes at ORANGE or RED right now, with a live view"},
	{Name: "webcams", Description: "Pick one webcam of a volcano from a menu", Options: nameOption},
	{Name: "threat", Description: "US volcanoes ranked by the threat USGS assessed for them"},
	{Name: "tallest", Description: "The tallest US volcanoes"},
	{
		Name:        "bulletins",
		Description: "What the observatories sent recently",
		Options: []*discordgo.ApplicationCommandOption{{
			Type:        discordgo.ApplicationCommandOptionInteger,
			Name:        "days",
			Description: "How many days back (7 by default)",
			MinValue:    new(1.0),
			MaxValue:    30,
		}},
	},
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

// These files keep what /alerts, /follow and /digest set up, and the quiz
// scores, across restarts.
const (
	alertsFile  = "alerts.json"
	followsFile = "follows.json"
	digestsFile = "digests.json"
	scoresFile  = "scores.json"
	sightsFile  = "sights.json"
	// framesDir holds the frames of the timelapses, as <webcam>/<unix time>.jpg.
	framesDir = "frames"
	// clear is the [detail] from which an image shows its volcano well.
	clear = 12
	// thumbClear is the same for a thumbnail, which is 150 pixels wide.
	thumbClear = 6
	// minBrightness is the mean brightness, out of 255, under which an image is black.
	minBrightness = 72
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

	// mu guards everything below, which the commands set up and the files keep.
	mu sync.Mutex
	// alertChannels maps a server to the channel its alerts are posted in,
	// digests to its daily summary.
	alertChannels map[string]string
	digests       map[string]digest
	// follows maps a channel to the webcam followed in it, stops to what ends it.
	follows map[string]follow
	stops   map[string]context.CancelCauseFunc
	// scores maps a server to the quiz score of its members.
	scores map[string]map[string]score
	// sights maps a webcam to what [bot.rate] saw of it.
	sights map[string]sight
}

// rated is an image and its [detail].
type rated struct {
	URL    string    `json:"url"`
	Taken  time.Time `json:"taken"`
	Detail float64   `json:"detail"`
}

// sight is what the bot saw of a webcam over the last 24 hours.
type sight struct {
	// Newest is the last image rated, Framed when the last frame was kept.
	Newest string    `json:"newest"`
	Framed time.Time `json:"framed"`
	// Best holds the image that shows the most, then the ones that take over as
	// it gets older than a day: each shows more than every image after it.
	Best []rated `json:"best"`
}

// add takes a new image in, and drops the ones it makes useless: the older
// than a day, and those that don't show more. Past clear, a busier view is not
// a better one.
func (s *sight) add(v rated) {
	s.Best = append(slices.DeleteFunc(slices.Clone(s.Best), func(o rated) bool {
		return time.Since(o.Taken) > 24*time.Hour || min(o.Detail, clear) <= min(v.Detail, clear)
	}), v)
}

// score is how a member does at the quiz.
type score struct {
	Right int `json:"right"`
	Total int `json:"total"`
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

// sorry is what the user gets when Discord refuses an answer, which would
// otherwise look like the bot never answered.
const sorry = "Something went wrong on my side, try again or with another volcano."

func (b *bot) save(file string, v any) {
	saved, _ := json.Marshal(v)
	// Written aside then renamed: a crash halfway would leave a file the bot can't start from.
	err := os.WriteFile(file+".tmp", saved, 0o600)
	if err == nil {
		err = os.Rename(file+".tmp", file)
	}
	if err != nil {
		b.logger.Error("unable to save file", zap.String("file", file), zap.Error(err))
	}
}

// handle answers a slash command, the autocomplete of its volcano name, or a
// click on a button or a menu.
func (b *bot) handle(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate) {
	snap := b.current.Load()
	// A command comes from a member in a server, from a user in a direct message.
	user := i.User
	if i.Member != nil {
		user = i.Member.User
	}
	who := []zap.Field{
		zap.String("user_id", user.ID), zap.String("user", user.Username),
		zap.String("guild_id", i.GuildID), zap.String("channel_id", i.ChannelID),
	}
	if i.Type == discordgo.InteractionMessageComponent {
		clicked := i.MessageComponentData()
		b.logger.Info("component clicked", append(who, zap.String("component", clicked.CustomID), zap.Strings("values", clicked.Values))...)
		b.click(ctx, s, i, snap, user, clicked)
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
		}, discordgo.WithContext(ctx))
		return
	}

	// USGS can be slower than the 3 seconds Discord gives us to answer.
	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseDeferredChannelMessageWithSource,
	}, discordgo.WithContext(ctx)); err != nil {
		b.logger.Error("unable to acknowledge interaction", zap.Error(err))
		return
	}

	start := time.Now()
	r, err := b.answer(ctx, s, i, snap)
	options := make(map[string]any, len(data.Options))
	for _, o := range data.Options {
		options[o.Name] = o.Value
	}
	used := append(who, zap.String("command", data.Name), zap.Any("options", options), zap.Duration("took", time.Since(start)))
	if err != nil {
		b.logger.Error("unable to answer command", append(used, zap.Error(err))...)
		r = reply{content: "USGS is not answering right now, try again in a bit."}
	} else {
		b.logger.Info("command answered", used...)
	}
	// The images of /activity are the ones USGS flagged, they stay as they are.
	if data.Name != "activity" {
		b.brighten(snap, r.embeds)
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
	if _, err := s.InteractionResponseEdit(i.Interaction, &edit, discordgo.WithContext(ctx)); err != nil {
		b.logger.Error("unable to respond to interaction", zap.String("command", data.Name), zap.Error(err))
		content := sorry
		s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{Content: &content}, discordgo.WithContext(ctx))
	}
}

func (b *bot) answer(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, snap *snapshot) (reply, error) {
	data := i.ApplicationCommandData()
	// A follow outlives the command that starts it, so it gets the bot's context.
	botCtx := ctx
	ctx, cancel := context.WithTimeoutCause(ctx, 2*time.Minute, errors.New("the command took more than 2 minutes"))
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
		return reply{content: b.subscribe(ctx, s, i.GuildID, data.Options)}, nil
	case data.Name == "follow" && !named:
		return reply{content: b.setFollow(botCtx, s, i, nil, 0)}, nil
	case data.Name == "digest":
		return reply{content: b.setDigest(ctx, s, i.GuildID, data, snap)}, nil
	case data.Name == "follows":
		return reply{content: b.setup(i.GuildID)}, nil
	case data.Name == "quiz":
		return b.quiz(ctx, snap)
	case data.Name == "leaderboard":
		return reply{content: b.leaderboard(i.GuildID)}, nil
	case data.Name == "threat":
		return reply{embeds: []*discordgo.MessageEmbed{threatEmbed(snap)}}, nil
	case data.Name == "tallest":
		return reply{embeds: []*discordgo.MessageEmbed{tallestEmbed(snap)}}, nil
	case data.Name == "eruptions":
		embeds := eruptionEmbeds(b.sharpen(snap, snap.erupting()...), snap.notices)
		if len(embeds) == 0 {
			return reply{content: "No volcano is at ORANGE or RED right now, `/status` lists the ones above normal."}, nil
		}
		return reply{embeds: embeds}, nil
	case data.Name == "bulletins":
		days := int64(7)
		if o, ok := option(data, "days"); ok {
			days = o.IntValue()
		}
		bulletins, err := getJSON[[]bulletin](ctx, "https://volcanoes.usgs.gov/hans-public/api/notice/getRecentNotices")
		if err != nil {
			return reply{}, err
		}
		return reply{embeds: []*discordgo.MessageEmbed{bulletinsEmbed(bulletins, days)}}, nil
	case data.Name == "map":
		region := "Alaska"
		if o, ok := option(data, "region"); ok {
			region = o.StringValue()
		} else {
			top := slices.MaxFunc(snap.volcanoes, byRank)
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
	if slices.Contains([]string{"volcano", "random", "webcam", "webcams", "compare", "timelapse", "follow"}, data.Name) {
		cams = b.clearest(cams)
	}

	switch data.Name {
	case "webcam":
		return reply{embeds: webcamEmbeds(cams, color)}, nil
	case "webcams":
		return reply{embeds: webcamEmbeds(cams[:1], color), components: webcamMenu(cams, cams[0].Code)}, nil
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
		return reply{embeds: []*discordgo.MessageEmbed{historyEmbed(v, snap.infos[v.VNum], snap.notices)}}, nil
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
		// The image posted right away is one that shows something.
		w := cams[0]
		w.NewestImage, _ = b.daylight(w)
		return reply{content: b.setFollow(botCtx, s, i, &w, minutes)}, nil
	}
	return reply{embeds: []*discordgo.MessageEmbed{volcanoEmbed(snap, v, cams)}}, nil
}

// quiz shows a webcam image and four volcanoes to pick its own from.
func (b *bot) quiz(ctx context.Context, snap *snapshot) (reply, error) {
	watched := snap.withWebcams()
	if len(watched) < 4 {
		return reply{content: "Too few volcanoes have a recent image for a quiz right now."}, nil
	}
	// Nobody can tell black or foggy images apart: the first clear one of four
	// volcanoes is shown, or the one that shows the most.
	rand.Shuffle(len(watched), func(i, j int) { watched[i], watched[j] = watched[j], watched[i] })
	answer, shown, best := watched[0], snap.webcams[watched[0].VNum][0].NewestImage, 0.0
	for _, v := range watched[:4] {
		if img, detail := b.daylight(b.clearest(snap.webcams[v.VNum])[0]); detail > best {
			answer, shown, best = v, img, detail
		}
		if best >= clear {
			break
		}
	}

	rand.Shuffle(len(watched), func(i, j int) { watched[i], watched[j] = watched[j], watched[i] })
	choices := []volcano{answer}
	for _, v := range watched {
		if len(choices) < 4 && v.VNum != answer.VNum {
			choices = append(choices, v)
		}
	}
	rand.Shuffle(len(choices), func(i, j int) { choices[i], choices[j] = choices[j], choices[i] })

	// The image is attached, its URL would give the webcam away.
	picture, err := b.client.Download(ctx, shown.URL)
	if err != nil {
		return reply{}, fmt.Errorf("unable to download quiz image, err: %w", err)
	}
	decoded, err := jpeg.Decode(bytes.NewReader(picture))
	if err != nil {
		return reply{}, fmt.Errorf("unable to decode quiz image, err: %w", err)
	}
	// The webcams print their name along the top or the bottom of their images.
	frame := decoded.Bounds()
	margin := frame.Dy() * 7 / 100
	frame.Min.Y, frame.Max.Y = frame.Min.Y+margin, frame.Max.Y-margin
	var cropped bytes.Buffer
	if err := jpeg.Encode(&cropped, decoded.(interface {
		SubImage(image.Rectangle) image.Image
	}).SubImage(frame), nil); err != nil {
		return reply{}, fmt.Errorf("unable to encode quiz image, err: %w", err)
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
		files: []*discordgo.File{{Name: "quiz.jpg", ContentType: "image/jpeg", Reader: &cropped}},
		embeds: []*discordgo.MessageEmbed{{
			Title: "Which volcano is this?",
			Color: 0x3498db,
			Image: &discordgo.MessageEmbedImage{URL: "attachment://quiz.jpg"},
		}},
		components: []discordgo.MessageComponent{discordgo.ActionsRow{Components: buttons}},
	}, nil
}

// look downloads an image and returns its [detail], measured step pixels apart.
func (b *bot) look(ctx context.Context, url string, step int) (float64, error) {
	data, err := b.client.Download(ctx, url)
	if err != nil {
		return 0, fmt.Errorf("unable to download image, err: %w", err)
	}
	picture, err := jpeg.Decode(bytes.NewReader(data))
	if err != nil {
		return 0, fmt.Errorf("unable to decode image, err: %w", err)
	}
	return detail(picture, step), nil
}

// rate looks at the webcams that have a new image, so that no command has to.
// The thumbnail of the image tells how much it shows, and its medium version
// is kept as a frame of [timelapse] twenty times a day.
func (b *bot) rate(ctx context.Context, snap *snapshot) {
	ctx, cancel := context.WithTimeoutCause(ctx, 4*time.Minute, errors.New("rating the new images took more than 4 minutes"))
	defer cancel()
	slots := make(chan struct{}, 8)
	start, images := time.Now(), 0
	var wg sync.WaitGroup
	for _, cams := range snap.webcams {
		for _, w := range cams {
			b.mu.Lock()
			seen := b.sights[w.Code]
			b.mu.Unlock()
			if seen.Newest == w.NewestImage.URL {
				continue
			}
			images++
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				shows, err := b.look(ctx, w.CurrentThumbImageURL, 1)
				if err != nil {
					b.logger.Warn("unable to rate image", zap.String("webcam", w.Code), zap.Error(err))
					return
				}
				shows = shows * clear / thumbClear
				// A webcam seen for the first time in a day may have shown more before.
				known := slices.ContainsFunc(seen.Best, func(v rated) bool { return time.Since(v.Taken) <= 24*time.Hour })
				if !known && shows < clear {
					past, err := b.past(ctx, w)
					if err != nil {
						b.logger.Warn("unable to rate the last day", zap.String("webcam", w.Code), zap.Error(err))
						return
					}
					for _, v := range past {
						seen.add(v)
					}
				}
				seen.add(rated{URL: w.NewestImage.URL, Taken: w.NewestImage.Time, Detail: shows})
				seen.Newest = w.NewestImage.URL

				every := 24 * time.Hour / 20
				if daylight := w.Sun.Daylight(); daylight > 0 {
					every = daylight / 20
				}
				if shows > 0 && w.NewestImage.Time.Sub(seen.Framed) >= every {
					dir := filepath.Join(framesDir, w.Code)
					os.MkdirAll(dir, 0o755)
					frame, err := b.client.Download(ctx, w.CurrentMediumImageURL)
					if err == nil {
						err = os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.jpg", w.NewestImage.Time.Unix())), frame, 0o600)
					}
					if err != nil {
						b.logger.Warn("unable to keep frame", zap.String("webcam", w.Code), zap.Error(err))
					} else {
						seen.Framed = w.NewestImage.Time
						kept(w.Code)
					}
				}
				b.mu.Lock()
				b.sights[w.Code] = seen
				b.mu.Unlock()
			})
		}
	}
	wg.Wait()
	b.mu.Lock()
	b.save(sightsFile, b.sights)
	b.mu.Unlock()
	b.logger.Info("rated the new images", zap.Int("images", images), zap.Duration("took", time.Since(start)))
}

// past rates one image every two hours of the last day of a webcam, oldest
// first and up to a clear one.
func (b *bot) past(ctx context.Context, w ashcam.Webcam) ([]rated, error) {
	images, err := b.client.Images(ctx, w.Code, ashcam.ImageQuery{Since: time.Now().Add(-24 * time.Hour)})
	if err != nil {
		return nil, fmt.Errorf("unable to get images, err: %w", err)
	}
	var seen []rated
	last := w.NewestImage.Time
	for _, img := range images {
		if last.Sub(img.Time) < 2*time.Hour {
			continue
		}
		last = img.Time
		shows, err := b.look(ctx, img.URL, 8)
		if err != nil {
			continue
		}
		seen = append(seen, rated{URL: img.URL, Taken: img.Time, Detail: shows})
		if shows >= clear {
			break
		}
	}
	slices.Reverse(seen)
	return seen, nil
}

// daylight returns the image of the last 24 hours of a webcam that shows the
// most, as [bot.rate] saw it, and its [detail]: 0 when none shows anything.
// Night images are black and fog hides the rest.
func (b *bot) daylight(w ashcam.Webcam) (ashcam.Image, float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, v := range b.sights[w.Code].Best {
		if time.Since(v.Taken) <= 24*time.Hour {
			return ashcam.Image{URL: v.URL, Time: v.Taken}, v.Detail
		}
	}
	return w.NewestImage, 0
}

// clearest puts first the webcams that show something, then the foggy ones,
// then the black ones.
func (b *bot) clearest(cams []ashcam.Webcam) []ashcam.Webcam {
	shows := make(map[string]float64, len(cams))
	for _, w := range cams {
		_, shows[w.Code] = b.daylight(w)
	}
	sorted := slices.Clone(cams)
	slices.SortStableFunc(sorted, func(x, y ashcam.Webcam) int {
		return cmp.Compare(min(shows[y.Code], clear), min(shows[x.Code], clear))
	})
	return sorted
}

// sharpen returns the snapshot with the clearest webcam of these volcanoes first.
func (b *bot) sharpen(snap *snapshot, volcanoes ...volcano) *snapshot {
	sharp := *snap
	sharp.webcams = maps.Clone(snap.webcams)
	for _, v := range volcanoes {
		if cams := snap.webcams[v.VNum]; len(cams) > 1 {
			sharp.webcams[v.VNum] = b.clearest(cams)
		}
	}
	return &sharp
}

// brighten swaps the black or foggy images of the embeds for clearer ones.
func (b *bot) brighten(snap *snapshot, embeds []*discordgo.MessageEmbed) {
	for _, embed := range embeds {
		if embed.Image == nil {
			continue
		}
		idx := slices.IndexFunc(snap.catalog, func(w ashcam.Webcam) bool { return w.NewestImage.URL == embed.Image.URL })
		if idx < 0 {
			continue
		}
		if img, detail := b.daylight(snap.catalog[idx]); detail > 0 && img.URL != embed.Image.URL {
			embed.Image.URL = img.URL
			embed.Timestamp = img.Time.Format(time.RFC3339)
		}
	}
}

// click answers a quiz button or the webcam menu of /webcams.
func (b *bot) click(ctx context.Context, s *discordgo.Session, i *discordgo.InteractionCreate, snap *snapshot, user *discordgo.User, data discordgo.MessageComponentInteractionData) {
	update := &discordgo.InteractionResponseData{Components: []discordgo.MessageComponent{}}

	if kind, ids, _ := strings.Cut(data.CustomID, ":"); kind == "webcam" {
		idx := slices.IndexFunc(snap.catalog, func(w ashcam.Webcam) bool { return w.Code == data.Values[0] })
		if idx < 0 {
			return
		}
		w := snap.catalog[idx]
		// Looking for a clear image can take longer than Discord waits for an answer.
		if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{Type: discordgo.InteractionResponseDeferredMessageUpdate}, discordgo.WithContext(ctx)); err != nil {
			b.logger.Error("unable to acknowledge click", zap.String("component", data.CustomID), zap.Error(err))
			return
		}
		embeds, menu := webcamEmbeds([]ashcam.Webcam{w}, 0x3498db), webcamMenu(snap.webcams[w.VNum], w.Code)
		b.brighten(snap, embeds)
		if _, err := s.InteractionResponseEdit(i.Interaction, &discordgo.WebhookEdit{Embeds: &embeds, Components: &menu}, discordgo.WithContext(ctx)); err != nil {
			b.logger.Error("unable to answer click", zap.String("component", data.CustomID), zap.Error(err))
			s.FollowupMessageCreate(i.Interaction, false, &discordgo.WebhookParams{Content: sorry, Flags: discordgo.MessageFlagsEphemeral}, discordgo.WithContext(ctx))
		}
		return
	} else {
		// A quiz is settled on its first click: its buttons carry the answer
		// and the volcano they stand for.
		answer, picked, _ := strings.Cut(ids, ":")
		embed := &discordgo.MessageEmbed{
			Title:       "It was " + snap.infos[answer].Name,
			URL:         snap.infos[answer].URL,
			Description: fmt.Sprintf("❌ <@%s> said %s.", user.ID, snap.infos[picked].Name),
			Color:       0xe74c3c,
			Image:       &discordgo.MessageEmbedImage{URL: "attachment://quiz.jpg"},
		}
		if picked == answer {
			embed.Description = fmt.Sprintf("✅ <@%s> got it right.", user.ID)
			embed.Color = 0x2ecc71
		}
		update.Embeds = []*discordgo.MessageEmbed{embed}

		if i.GuildID != "" {
			b.mu.Lock()
			if b.scores[i.GuildID] == nil {
				b.scores[i.GuildID] = map[string]score{}
			}
			sc := b.scores[i.GuildID][user.ID]
			sc.Total++
			if picked == answer {
				sc.Right++
			}
			b.scores[i.GuildID][user.ID] = sc
			b.save(scoresFile, b.scores)
			b.mu.Unlock()
		}
	}

	if err := s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
		Type: discordgo.InteractionResponseUpdateMessage,
		Data: update,
	}, discordgo.WithContext(ctx)); err != nil {
		b.logger.Error("unable to answer click", zap.String("component", data.CustomID), zap.Error(err))
		s.InteractionRespond(i.Interaction, &discordgo.InteractionResponse{
			Type: discordgo.InteractionResponseChannelMessageWithSource,
			Data: &discordgo.InteractionResponseData{Content: sorry, Flags: discordgo.MessageFlagsEphemeral},
		}, discordgo.WithContext(ctx))
	}
}

// webcamMenu lists the webcams of a volcano to pick one from.
func webcamMenu(cams []ashcam.Webcam, selected string) []discordgo.MessageComponent {
	var options []discordgo.SelectMenuOption
	for _, w := range cams[:min(len(cams), 25)] {
		options = append(options, discordgo.SelectMenuOption{Label: w.Name, Value: w.Code, Default: w.Code == selected})
	}
	return []discordgo.MessageComponent{discordgo.ActionsRow{Components: []discordgo.MessageComponent{
		discordgo.SelectMenu{CustomID: "webcam", Placeholder: "Pick a webcam", Options: options},
	}}}
}

// leaderboard ranks the members of a server by their quiz score.
func (b *bot) leaderboard(guild string) string {
	b.mu.Lock()
	scores := maps.Clone(b.scores[guild])
	b.mu.Unlock()
	if len(scores) == 0 {
		return "Nobody played the quiz in this server yet, `/quiz` starts one."
	}

	users := slices.SortedFunc(maps.Keys(scores), func(x, y string) int {
		return cmp.Or(cmp.Compare(scores[y].Right, scores[x].Right), cmp.Compare(scores[x].Total, scores[y].Total), cmp.Compare(x, y))
	})
	lines := []string{"**Quiz leaderboard**"}
	for i, user := range users[:min(len(users), 10)] {
		medal := fmt.Sprintf("%d.", i+1)
		if i < 3 {
			medal = []string{"🥇", "🥈", "🥉"}[i]
		}
		lines = append(lines, fmt.Sprintf("%s <@%s>: %d right out of %d", medal, user, scores[user].Right, scores[user].Total))
	}
	return strings.Join(lines, "\n")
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
		// Posting one right away proves the bot can write there.
		if _, err := s.ChannelMessageSendEmbed(d.Channel, b.digest(snap), discordgo.WithContext(ctx)); err != nil {
			return "I can't post in <#" + d.Channel + ">, give me access to it first."
		}
		subscribed = true
		content = fmt.Sprintf("The digest will be posted in <#%s> every day at %02d:00 UTC.", d.Channel, d.Hour)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if subscribed {
		b.digests[guild] = d
	} else {
		delete(b.digests, guild)
	}
	b.save(digestsFile, b.digests)
	return content
}

// digest sums the day up, with the clearest view of the most active volcano.
func (b *bot) digest(snap *snapshot) *discordgo.MessageEmbed {
	if watched := snap.withWebcams(); len(watched) > 0 {
		snap = b.sharpen(snap, slices.MaxFunc(watched, byRank))
	}
	embed := digestEmbed(snap, snap.notices)
	b.brighten(snap, []*discordgo.MessageEmbed{embed})
	return embed
}

// postDigests posts the daily summary of each server at its hour.
func (b *bot) postDigests(ctx context.Context, s *discordgo.Session) {
	tick := time.Tick(time.Minute)
	for {
		var now time.Time
		select {
		case <-ctx.Done():
			return
		case now = <-tick:
		}
		today := now.UTC().Format(time.DateOnly)
		b.mu.Lock()
		due := maps.Clone(b.digests)
		b.mu.Unlock()
		maps.DeleteFunc(due, func(_ string, d digest) bool { return d.Hour != now.UTC().Hour() || d.Day == today })
		if len(due) == 0 {
			continue
		}

		embed := b.digest(b.current.Load())
		for guild, d := range due {
			if _, err := s.ChannelMessageSendEmbed(d.Channel, embed, discordgo.WithContext(ctx)); err != nil {
				b.logger.Error("unable to post digest", zap.String("channel", d.Channel), zap.Error(err))
			}
			d.Day = today
			b.mu.Lock()
			// It may have been moved or stopped while this one was posted.
			if b.digests[guild].Channel == d.Channel {
				b.digests[guild] = d
			}
			b.save(digestsFile, b.digests)
			b.mu.Unlock()
		}
	}
}

// setup tells what /alerts, /digest and /follow have set up in a server.
func (b *bot) setup(guild string) string {
	var lines []string
	b.mu.Lock()
	if channel, ok := b.alertChannels[guild]; ok {
		lines = append(lines, "Alert level changes are posted in <#"+channel+">.")
	}
	if d, ok := b.digests[guild]; ok {
		lines = append(lines, fmt.Sprintf("The digest is posted in <#%s> every day at %02d:00 UTC.", d.Channel, d.Hour))
	}
	for channel, f := range b.follows {
		if f.Guild == guild {
			lines = append(lines, fmt.Sprintf("**%s** is followed in <#%s>, %d minutes apart at least.", f.Name, channel, f.Minutes))
		}
	}
	b.mu.Unlock()

	return cmp.Or(strings.Join(lines, "\n"), "Nothing is set up in this server.")
}

// subscribe points the alerts of a server at a channel, or stops them when no
// channel is given, and returns what to tell the user.
func (b *bot) subscribe(ctx context.Context, s *discordgo.Session, guild string, options []*discordgo.ApplicationCommandInteractionDataOption) string {
	if guild == "" {
		return "Alerts only work in a server."
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	content := "Alert level changes are no longer posted in this server."
	if len(options) == 0 {
		delete(b.alertChannels, guild)
	} else {
		channel := options[0].ChannelValue(nil).ID
		// Posting right away proves the bot can write there.
		if _, err := s.ChannelMessageSend(channel, "🌋 Volcano alert level changes will be posted here.", discordgo.WithContext(ctx)); err != nil {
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

	b.mu.Lock()
	defer b.mu.Unlock()
	if stop, ok := b.stops[channel]; ok {
		stop(errors.New("the follow was stopped or replaced"))
		delete(b.stops, channel)
		delete(b.follows, channel)
	}
	content := "No webcam is followed in this channel anymore."
	if w != nil {
		// Posting right away proves the bot can write there.
		if _, err := s.ChannelMessageSendEmbed(channel, followEmbed(w.Name, w.NewestImage), discordgo.WithContext(ctx)); err != nil {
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

// startFollow posts the new images of a webcam in a channel, as the snapshots
// bring them, until its entry in b.stops is called. b.mu must be held.
func (b *bot) startFollow(ctx context.Context, s *discordgo.Session, channel string, f follow) {
	ctx, b.stops[channel] = context.WithCancelCause(ctx)
	newest := func() ashcam.Image {
		snap := b.current.Load()
		idx := slices.IndexFunc(snap.catalog, func(w ashcam.Webcam) bool { return w.Code == f.Webcam })
		if idx < 0 {
			return ashcam.Image{}
		}
		return snap.catalog[idx].NewestImage
	}
	go func() {
		var posted time.Time
		seen := newest().ID
		for {
			select {
			case <-ctx.Done():
				b.logger.Info("stopped following", zap.String("channel", channel), zap.String("webcam", f.Webcam), zap.NamedError("cause", context.Cause(ctx)))
				return
			case <-time.After(time.Minute):
			}
			img := newest()
			if img.ID == seen || time.Since(posted) < time.Duration(f.Minutes)*time.Minute {
				continue
			}
			seen = img.ID
			// Night images are black.
			lookCtx, cancel := context.WithTimeoutCause(ctx, time.Minute, errors.New("looking at a followed image took more than a minute"))
			shows, _ := b.look(lookCtx, img.URL, 8)
			cancel()
			if shows == 0 {
				continue
			}
			if _, err := s.ChannelMessageSendEmbed(channel, followEmbed(f.Name, img), discordgo.WithContext(ctx)); err != nil {
				b.logger.Error("unable to post followed image", zap.String("channel", channel), zap.Error(err))
				continue
			}
			posted = time.Now()
		}
	}()
}

// watch reloads the volcanoes every 5 minutes, rates their new images and
// posts the alert level changes in the channels subscribed with /alerts.
func (b *bot) watch(ctx context.Context, session *discordgo.Session) {
	b.rate(ctx, b.current.Load())
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Minute):
		}
		snap, err := load(ctx, b.client, b.current.Load())
		if err != nil {
			b.logger.Error("unable to refresh volcanoes", zap.Error(err))
			continue
		}
		old := b.current.Swap(snap)
		moved := slices.DeleteFunc(slices.Clone(snap.volcanoes), func(v volcano) bool { return slices.Contains(old.volcanoes, v) })
		b.rate(ctx, snap)
		embeds := alertEmbeds(old, b.sharpen(snap, moved...))
		b.brighten(snap, embeds)

		b.mu.Lock()
		channels := slices.Collect(maps.Values(b.alertChannels))
		b.mu.Unlock()
		for _, embed := range embeds {
			b.logger.Info("alert level changed", zap.String("alert", embed.Title))
			for _, channel := range channels {
				if _, err := session.ChannelMessageSendEmbed(channel, embed, discordgo.WithContext(ctx)); err != nil {
					b.logger.Error("unable to post alert", zap.String("channel", channel), zap.Error(err))
				}
			}
		}
	}
}
