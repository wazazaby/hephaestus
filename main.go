package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"image"
	"image/color/palette"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/vrischmann/envconfig"
	"github.com/wazazaby/ashcam-go"
	"go.uber.org/zap"
)

// HANS is the USGS notification service, it knows the alert level and the
// description of every monitored volcano. Ashcam only knows the webcams.
const hansURL = "https://volcanoes.usgs.gov/hans-public/api/volcano"

type volcano struct {
	Name        string `json:"volcano_name"`
	VNum        string `json:"vnum"`
	AlertLevel  string `json:"alert_level"`
	ColorCode   string `json:"color_code"`
	NoticeURL   string `json:"notice_url"`
	Observatory string `json:"obs_fullname"`
	SentUnix    int64  `json:"sent_unixtime"`
}

func (v volcano) status() string {
	// Some volcanoes never had a notice.
	if v.SentUnix == 0 {
		return v.AlertLevel + " / " + v.ColorCode
	}
	return fmt.Sprintf("[%s / %s](%s), <t:%d:R>", v.AlertLevel, v.ColorCode, v.NoticeURL, v.SentUnix)
}

type volcanoInfo struct {
	Region      string  `json:"region"`
	Boilerplate string  `json:"boilerplate"`
	URL         string  `json:"volcano_url"`
	ImageURL    string  `json:"volcano_image_url"`
	Threat      string  `json:"nvews_threat"`
	Elevation   float64 `json:"elevation_meters"`
}

type snapshot struct {
	volcanoes []volcano
	// webcams holds the webcams with an image from the last 24 hours, keyed by
	// volcano number, daytime and newest images first.
	webcams map[string][]ashcam.Webcam
	// names holds the name of every webcam, keyed by webcam code.
	names map[string]string
}

// usable reports whether a command has something to show for a volcano.
func (s *snapshot) usable(command string, v volcano) bool {
	switch command {
	case "webcam", "timelapse":
		return len(s.webcams[v.VNum]) > 0
	case "compare":
		return slices.ContainsFunc(s.webcams[v.VNum], hasClearImage)
	case "notice":
		return v.SentUnix != 0
	}
	return true
}

func hasClearImage(w ashcam.Webcam) bool { return w.ClearImageURL != "" }

// retryTransport is there because about one USGS request in ten hangs for 20
// seconds and then fails with a 522.
type retryTransport struct{ http.RoundTripper }

func (t retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.RoundTripper.RoundTrip(req)
	if err == nil && res.StatusCode < 500 {
		return res, nil
	}
	if err == nil {
		res.Body.Close()
	}
	return t.RoundTripper.RoundTrip(req)
}

var (
	httpClient = &http.Client{Transport: retryTransport{&http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: 4 * time.Second,
	}}}
	infos sync.Map
)

func getJSON[T any](ctx context.Context, url string) (T, error) {
	var v T
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return v, fmt.Errorf("unable to create request, err: %w", err)
	}
	res, err := httpClient.Do(req)
	if err != nil {
		return v, fmt.Errorf("unable to get %s, err: %w", url, err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return v, fmt.Errorf("unable to get %s, status: %d", url, res.StatusCode)
	}
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil {
		return v, fmt.Errorf("unable to decode %s, err: %w", url, err)
	}
	return v, nil
}

func load(ctx context.Context, cams *ashcam.Client) (*snapshot, error) {
	volcanoes, err := getJSON[[]volcano](ctx, hansURL+"/getMonitoredVolcanoes")
	if err != nil {
		return nil, err
	}
	// HANS also lists whole regions, which have no volcano number.
	volcanoes = slices.DeleteFunc(volcanoes, func(v volcano) bool { return v.VNum == "" })
	slices.SortFunc(volcanoes, func(a, b volcano) int { return cmp.Compare(a.Name, b.Name) })

	res, err := cams.GetWebcams(ctx)
	if err != nil {
		return nil, fmt.Errorf("unable to get webcams, err: %w", err)
	}
	webcams := make(map[string][]ashcam.Webcam)
	names := make(map[string]string, len(res.Webcams))
	for _, w := range res.Webcams {
		names[w.Code] = w.Name
		if w.VNum != 0 && time.Since(w.NewestImage.Date.Time) < 24*time.Hour {
			vnum := strconv.Itoa(w.VNum)
			webcams[vnum] = append(webcams[vnum], w)
		}
	}
	night := func(w ashcam.Webcam) int {
		if w.NewestImage.IsNightTime == ashcam.StateYes {
			return 1
		}
		return 0
	}
	for _, list := range webcams {
		slices.SortFunc(list, func(a, b ashcam.Webcam) int {
			return cmp.Or(cmp.Compare(night(a), night(b)), cmp.Compare(b.NewestImage.Timestamp, a.NewestImage.Timestamp))
		})
	}

	return &snapshot{volcanoes: volcanoes, webcams: webcams, names: names}, nil
}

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

func colorOf(code string) (int, string) {
	switch code {
	case "GREEN":
		return 0x2ecc71, "🟢"
	case "YELLOW":
		return 0xf1c40f, "🟡"
	case "ORANGE":
		return 0xe67e22, "🟠"
	case "RED":
		return 0xe74c3c, "🔴"
	}
	return 0x95a5a6, "⚪"
}

func volcanoEmbed(ctx context.Context, snap *snapshot, v volcano) (*discordgo.MessageEmbed, error) {
	// The facts never change, so each volcano is only asked for once.
	var info volcanoInfo
	if cached, ok := infos.Load(v.VNum); ok {
		info = cached.(volcanoInfo)
	} else {
		var err error
		info, err = getJSON[volcanoInfo](ctx, hansURL+"/getVolcano/"+v.VNum)
		if err != nil {
			return nil, err
		}
		infos.Store(v.VNum, info)
	}

	color, emoji := colorOf(v.ColorCode)
	embed := &discordgo.MessageEmbed{
		Title:       v.Name,
		URL:         info.URL,
		Description: info.Boilerplate,
		Color:       color,
		Fields: []*discordgo.MessageEmbedField{
			{Name: "Status", Value: emoji + " " + v.status()},
			{Name: "Elevation", Value: fmt.Sprintf("%.0f m", info.Elevation), Inline: true},
		},
		Footer: &discordgo.MessageEmbedFooter{Text: v.Observatory},
	}
	if info.Region != "" {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Region", Value: info.Region, Inline: true})
	}
	if info.Threat != "" {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Threat", Value: info.Threat, Inline: true})
	}

	if cams := snap.webcams[v.VNum]; len(cams) > 0 {
		embed.Image = &discordgo.MessageEmbedImage{URL: cams[0].NewestImage.URL}
		embed.Footer.Text += ", live from " + cams[0].Name
		embed.Timestamp = cams[0].NewestImage.Date.Format(time.RFC3339)
	} else if info.ImageURL != "" {
		embed.Image = &discordgo.MessageEmbedImage{URL: info.ImageURL}
	}

	return embed, nil
}

func statusEmbed(snap *snapshot) *discordgo.MessageEmbed {
	var lines []string
	for _, v := range snap.volcanoes {
		if v.ColorCode != "GREEN" {
			_, emoji := colorOf(v.ColorCode)
			lines = append(lines, fmt.Sprintf("%s **%s**: %s", emoji, v.Name, v.status()))
		}
	}
	lines = append(lines, fmt.Sprintf("\n🟢 %d other monitored volcanoes are quiet.", len(snap.volcanoes)-len(lines)))
	return &discordgo.MessageEmbed{
		Title:       "Elevated volcanoes",
		URL:         "https://volcanoes.usgs.gov/hans-public/",
		Description: strings.Join(lines, "\n"),
		Color:       0xe67e22,
	}
}

// alertEmbeds returns one embed per volcano whose alert level moved between
// two snapshots.
func alertEmbeds(old, snap *snapshot) []*discordgo.MessageEmbed {
	var embeds []*discordgo.MessageEmbed
	for _, v := range snap.volcanoes {
		idx := slices.IndexFunc(old.volcanoes, func(o volcano) bool { return o.VNum == v.VNum })
		if idx < 0 {
			continue
		}
		was := old.volcanoes[idx]
		if was.ColorCode == v.ColorCode && was.AlertLevel == v.AlertLevel {
			continue
		}
		color, emoji := colorOf(v.ColorCode)
		embed := &discordgo.MessageEmbed{
			Title:       fmt.Sprintf("%s %s is now %s / %s", emoji, v.Name, v.AlertLevel, v.ColorCode),
			URL:         v.NoticeURL,
			Description: fmt.Sprintf("It was %s / %s.", was.AlertLevel, was.ColorCode),
			Color:       color,
		}
		if cams := snap.webcams[v.VNum]; len(cams) > 0 {
			embed.Image = &discordgo.MessageEmbedImage{URL: cams[0].NewestImage.URL}
		}
		embeds = append(embeds, embed)
	}
	return embeds
}

var (
	htmlTag    = regexp.MustCompile(`<[^>]*>`)
	blankLines = regexp.MustCompile(`\n\s*\n`)
)

func noticeEmbed(ctx context.Context, v volcano) (*discordgo.MessageEmbed, error) {
	notice, err := getJSON[struct {
		Title    string `json:"noticeTitle"`
		Sections []struct {
			VNum     string `json:"vnum"`
			Synopsis string `json:"synopsis"`
			Summary  string `json:"summary"`
		} `json:"noticeSections"`
	}](ctx, hansURL+"/newestForVolcano/"+v.VNum)
	if err != nil {
		return nil, err
	}

	// A bulletin covers every volcano of its observatory, one section each.
	text := "This bulletin has no section about " + v.Name + ", follow the link for the full text."
	for _, section := range notice.Sections {
		if section.VNum == v.VNum {
			summary := strings.NewReplacer(
				"</p>", "\n\n", "<br>", "\n", "<br/>", "\n", "<li>", "- ", "</li>", "\n",
				"<strong>", "**", "</strong>", "**", "<b>", "**", "</b>", "**",
			).Replace(section.Summary)
			summary = html.UnescapeString(htmlTag.ReplaceAllString(summary, ""))
			summary = blankLines.ReplaceAllString(strings.ReplaceAll(summary, "\u00a0", " "), "\n\n")
			text = strings.TrimSpace("**" + html.UnescapeString(section.Synopsis) + "**\n\n" + strings.TrimSpace(summary))
		}
	}
	// Discord refuses a description over 4096 characters.
	if runes := []rune(text); len(runes) > 3500 {
		text = string(runes[:3500]) + "…"
	}

	color, _ := colorOf(v.ColorCode)
	return &discordgo.MessageEmbed{
		Title:       v.Name,
		URL:         v.NoticeURL,
		Description: text,
		Color:       color,
		Footer:      &discordgo.MessageEmbedFooter{Text: notice.Title},
		Timestamp:   time.Unix(v.SentUnix, 0).Format(time.RFC3339),
	}, nil
}

// timelapse builds a GIF out of the images a webcam took in the last 24 hours.
func timelapse(ctx context.Context, client *ashcam.Client, w ashcam.Webcam) (*bytes.Buffer, error) {
	now := time.Now()
	res, err := client.GetImages(ctx, w.Code, ashcam.TimeRange(now.Add(-24*time.Hour), now))
	if err != nil {
		return nil, fmt.Errorf("unable to get images, err: %w", err)
	}

	// Night images are mostly black, they are only used when there is nothing else.
	images := res.Images
	day := slices.DeleteFunc(slices.Clone(images), func(i ashcam.Image) bool { return i.IsNightTime == ashcam.StateYes })
	if len(day) >= 2 {
		images = day
	}
	slices.Reverse(images)
	const maxFrames, maxWidth = 20, 400
	if len(images) > maxFrames {
		sampled := make([]ashcam.Image, maxFrames)
		for i := range sampled {
			sampled[i] = images[i*(len(images)-1)/(maxFrames-1)]
		}
		images = sampled
	}

	frames := make([]*image.Paletted, len(images))
	var wg sync.WaitGroup
	for i, img := range images {
		wg.Go(func() {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, img.URL, nil)
			if err != nil {
				return
			}
			res, err := httpClient.Do(req)
			if err != nil {
				return
			}
			defer res.Body.Close()
			src, err := jpeg.Decode(res.Body)
			if err != nil {
				return
			}

			bounds := src.Bounds()
			width := min(bounds.Dx(), maxWidth)
			height := bounds.Dy() * width / bounds.Dx()
			scaled := image.NewRGBA(image.Rect(0, 0, width, height))
			for y := range height {
				for x := range width {
					scaled.Set(x, y, src.At(bounds.Min.X+x*bounds.Dx()/width, bounds.Min.Y+y*bounds.Dy()/height))
				}
			}
			frame := image.NewPaletted(scaled.Rect, palette.Plan9)
			draw.FloydSteinberg.Draw(frame, frame.Rect, scaled, image.Point{})
			frames[i] = frame
		})
	}
	wg.Wait()

	// A frame that failed to download is skipped, and so is one of another
	// size, which the GIF encoder refuses.
	var out gif.GIF
	for _, frame := range frames {
		if frame != nil && (len(out.Image) == 0 || frame.Rect == out.Image[0].Rect) {
			out.Image = append(out.Image, frame)
			out.Delay = append(out.Delay, 25)
		}
	}
	if len(out.Image) == 0 {
		return nil, fmt.Errorf("unable to download any image of %s", w.Code)
	}
	out.Delay[len(out.Delay)-1] = 200

	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &out); err != nil {
		return nil, fmt.Errorf("unable to encode timelapse, err: %w", err)
	}
	return &buf, nil
}

func main() {
	logger, _ := zap.NewProduction()
	defer logger.Sync()

	var conf struct {
		Token string
		// GuildID scopes the slash commands to one server, where they show up
		// instantly. Without it they are registered globally.
		GuildID string `envconfig:"optional"`
	}
	if err := envconfig.InitWithPrefix(&conf, "HEPHAESTUS"); err != nil {
		logger.Fatal("unable to parse config", zap.Error(err))
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	client := ashcam.NewClient(ashcam.WithHTTPClient(httpClient))

	var current atomic.Pointer[snapshot]
	snap, err := load(ctx, client)
	for err != nil {
		logger.Warn("unable to load volcanoes, retrying", zap.Error(err))
		select {
		case <-ctx.Done():
			return
		case <-time.After(10 * time.Second):
		}
		snap, err = load(ctx, client)
	}
	current.Store(snap)
	logger.Info("loaded volcanoes", zap.Int("volcanoes", len(snap.volcanoes)), zap.Int("with_webcams", len(snap.webcams)))

	// alertChannels maps a server to the channel its alerts are posted in.
	var alertsMu sync.Mutex
	alertChannels := map[string]string{}
	if saved, err := os.ReadFile(alertsFile); err == nil {
		if err := json.Unmarshal(saved, &alertChannels); err != nil {
			logger.Fatal("unable to parse alerts file", zap.Error(err))
		}
	}

	session, _ := discordgo.New("Bot " + conf.Token)
	// Slash commands are delivered whatever the intents.
	session.Identify.Intents = discordgo.IntentsNone

	session.AddHandler(func(s *discordgo.Session, i *discordgo.InteractionCreate) {
		snap := current.Load()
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
			logger.Error("unable to acknowledge interaction", zap.Error(err))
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
			res, err = client.GetInterestingImages(ctx, 30)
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
			alertsMu.Lock()
			if len(data.Options) == 0 {
				delete(alertChannels, i.GuildID)
				content = "Alert level changes are no longer posted in this server."
			} else {
				channel := data.Options[0].ChannelValue(nil).ID
				// Posting right away proves the bot can write there.
				if _, err := s.ChannelMessageSend(channel, "🌋 Volcano alert level changes will be posted here."); err != nil {
					content = "I can't post in <#" + channel + ">, give me access to it first."
				} else {
					alertChannels[i.GuildID] = channel
					content = "Alert level changes will be posted in <#" + channel + ">."
				}
			}
			saved, _ := json.Marshal(alertChannels)
			alertsMu.Unlock()
			if err := os.WriteFile(alertsFile, saved, 0o600); err != nil {
				logger.Error("unable to save alerts file", zap.Error(err))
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
			animation, err = timelapse(ctx, client, cams[0])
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
			logger.Error("unable to answer command", zap.String("command", data.Name), zap.String("volcano", v.Name), zap.Error(err))
			edit.Content = new("USGS is not answering right now, try again in a bit.")
		case content != "":
			edit.Content = &content
		default:
			edit.Embeds = &embeds
		}
		if _, err := s.InteractionResponseEdit(i.Interaction, &edit); err != nil {
			logger.Error("unable to respond to interaction", zap.String("command", data.Name), zap.Error(err))
		}
	})

	if err := session.Open(); err != nil {
		logger.Fatal("unable to open connection", zap.Error(err))
	}
	defer session.Close()

	if _, err := session.ApplicationCommandBulkOverwrite(session.State.User.ID, conf.GuildID, commands); err != nil {
		logger.Fatal("unable to register commands", zap.Error(err))
	}
	logger.Info("hephaestus is up and running", zap.String("user", session.State.User.Username))

	go func() {
		for range time.Tick(5 * time.Minute) {
			snap, err := load(ctx, client)
			if err != nil {
				logger.Error("unable to refresh volcanoes", zap.Error(err))
				continue
			}
			embeds := alertEmbeds(current.Swap(snap), snap)

			alertsMu.Lock()
			channels := slices.Collect(maps.Values(alertChannels))
			alertsMu.Unlock()
			for _, embed := range embeds {
				logger.Info("alert level changed", zap.String("alert", embed.Title))
				for _, channel := range channels {
					if _, err := session.ChannelMessageSendEmbed(channel, embed); err != nil {
						logger.Error("unable to post alert", zap.String("channel", channel), zap.Error(err))
					}
				}
			}
		}
	}()

	<-ctx.Done()
	logger.Info("received close signal, stopping")
}
