package main

import (
	"cmp"
	"context"
	"fmt"
	"html"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/wazazaby/ashcam-go"
)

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

func volcanoEmbed(snap *snapshot, v volcano) *discordgo.MessageEmbed {
	info := snap.infos[v.VNum]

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
		embed.Footer.Text += ", seen from " + cams[0].Name
		embed.Timestamp = cams[0].NewestImage.Time.Format(time.RFC3339)
	} else if info.ImageURL != "" {
		embed.Image = &discordgo.MessageEmbedImage{URL: info.ImageURL}
	}

	return embed
}

// elevated lists the volcanoes above the normal alert level, then counts the others.
func elevated(snap *snapshot) string {
	var lines []string
	for _, v := range snap.volcanoes {
		if v.ColorCode != "GREEN" {
			_, emoji := colorOf(v.ColorCode)
			lines = append(lines, fmt.Sprintf("%s **%s**: %s", emoji, v.Name, v.status()))
		}
	}
	lines = append(lines, fmt.Sprintf("\n🟢 %d other monitored volcanoes are quiet.", len(snap.volcanoes)-len(lines)))
	return strings.Join(lines, "\n")
}

func statusEmbed(snap *snapshot) *discordgo.MessageEmbed {
	return &discordgo.MessageEmbed{
		Title:       "Elevated volcanoes",
		URL:         "https://volcanoes.usgs.gov/hans-public/",
		Description: elevated(snap),
		Color:       0xe67e22,
	}
}

// digestEmbed sums the day up: who is elevated, what moved in the last 24
// hours, and a view of the most active volcano that has a webcam.
func digestEmbed(snap *snapshot, notices []vona) *discordgo.MessageEmbed {
	embed := &discordgo.MessageEmbed{
		Title:       "Volcano digest",
		URL:         "https://volcanoes.usgs.gov/hans-public/",
		Description: elevated(snap),
		Color:       0xe67e22,
		Timestamp:   time.Now().Format(time.RFC3339),
	}

	var recent []string
	for _, n := range notices {
		if time.Since(time.Unix(n.SentUnix, 0)) < 24*time.Hour {
			_, emoji := colorOf(n.ColorCode)
			recent = append(recent, fmt.Sprintf("%s **%s**: [%s / %s](%s), <t:%d:R>", emoji, n.Name, n.AlertLevel, n.ColorCode, n.URL, n.SentUnix))
		}
	}
	if len(recent) > 0 {
		embed.Description += "\n\n**Notices in the last 24 hours**\n" + strings.Join(recent[:min(len(recent), 10)], "\n")
	}

	if watched := snap.withWebcams(); len(watched) > 0 {
		top := slices.MaxFunc(watched, func(a, b volcano) int { return cmp.Compare(rank(a.ColorCode), rank(b.ColorCode)) })
		cam := snap.webcams[top.VNum][0]
		embed.Image = &discordgo.MessageEmbedImage{URL: cam.NewestImage.URL}
		embed.Footer = &discordgo.MessageEmbedFooter{Text: "Seen from " + cam.Name}
	}
	return embed
}

// eruptionEmbeds shows the volcanoes at ORANGE or RED, the most active first,
// each with what its latest notice says and a live view when it has one.
func eruptionEmbeds(snap *snapshot, notices []vona) []*discordgo.MessageEmbed {
	erupting := slices.DeleteFunc(slices.Clone(snap.volcanoes), func(v volcano) bool { return rank(v.ColorCode) < rank("ORANGE") })
	slices.SortStableFunc(erupting, func(a, b volcano) int { return cmp.Compare(rank(b.ColorCode), rank(a.ColorCode)) })

	var embeds []*discordgo.MessageEmbed
	for _, v := range erupting[:min(len(erupting), 4)] {
		color, emoji := colorOf(v.ColorCode)
		embed := &discordgo.MessageEmbed{
			Title:       fmt.Sprintf("%s %s, %s / %s", emoji, v.Name, v.AlertLevel, v.ColorCode),
			URL:         v.NoticeURL,
			Description: "Since <t:" + strconv.FormatInt(v.SentUnix, 10) + ":R>.",
			Color:       color,
		}
		if idx := slices.IndexFunc(notices, func(n vona) bool { return n.VNum == v.VNum }); idx >= 0 {
			embed.Description = notices[idx].synopsis()
			embed.Timestamp = time.Unix(notices[idx].SentUnix, 0).Format(time.RFC3339)
		}
		if cams := snap.webcams[v.VNum]; len(cams) > 0 {
			embed.Image = &discordgo.MessageEmbedImage{URL: cams[0].NewestImage.URL}
			embed.Footer = &discordgo.MessageEmbedFooter{Text: "Seen from " + cams[0].Name}
		}
		embeds = append(embeds, embed)
	}
	return embeds
}

// bulletinsEmbed lists what the observatories sent in the last days, newest first.
func bulletinsEmbed(bulletins []bulletin, days int64) *discordgo.MessageEmbed {
	embed := &discordgo.MessageEmbed{
		Title: fmt.Sprintf("Observatory bulletins, last %d days", days),
		URL:   "https://volcanoes.usgs.gov/hans-public/",
		Color: 0x3498db,
	}

	bulletins = slices.DeleteFunc(slices.Clone(bulletins), func(b bulletin) bool {
		return time.Since(time.Unix(b.SentUnix, 0)) > time.Duration(days)*24*time.Hour
	})
	slices.SortFunc(bulletins, func(a, b bulletin) int { return cmp.Compare(b.SentUnix, a.SentUnix) })
	const maxLines = 15
	var lines []string
	for _, b := range bulletins[:min(len(bulletins), maxLines)] {
		lines = append(lines, fmt.Sprintf("<t:%d:f> **[%s](%s)**, %s\n%s", b.SentUnix, b.Type, b.URL, b.Observatory, b.Volcanoes))
	}
	if more := len(bulletins) - maxLines; more > 0 {
		lines = append(lines, fmt.Sprintf("and %d more.", more))
	}
	embed.Description = cmp.Or(strings.Join(lines, "\n\n"), "No observatory sent anything.")
	return embed
}

// threatEmbed ranks the US volcanoes by the threat USGS assessed for them,
// which is about what they could do, not what they do today.
func threatEmbed(snap *snapshot) *discordgo.MessageEmbed {
	levels := []string{"Very High Threat", "High Threat", "Moderate Threat", "Low Threat", "Very Low Threat"}
	names := make(map[string][]string)
	for _, info := range snap.infos {
		name := info.Name
		if idx := slices.IndexFunc(snap.volcanoes, func(v volcano) bool { return v.VNum == info.VNum }); idx >= 0 && info.Threat == levels[0] {
			_, emoji := colorOf(snap.volcanoes[idx].ColorCode)
			name = emoji + " " + name
		}
		names[info.Threat] = append(names[info.Threat], name)
	}

	slices.SortFunc(names[levels[0]], func(a, b string) int {
		return cmp.Compare(strings.TrimLeft(a, "🟢🟡🟠🔴⚪ "), strings.TrimLeft(b, "🟢🟡🟠🔴⚪ "))
	})
	lines := []string{"**" + levels[0] + "**, with where they stand today", strings.Join(names[levels[0]], "\n"), ""}
	for _, level := range levels[1:] {
		lines = append(lines, fmt.Sprintf("**%s**: %d volcanoes", level, len(names[level])))
	}
	return &discordgo.MessageEmbed{
		Title:       "US volcanoes by threat",
		URL:         "https://www.usgs.gov/programs/VHP/national-volcanic-threat-assessment",
		Description: strings.Join(lines, "\n"),
		Color:       0xe74c3c,
		Footer:      &discordgo.MessageEmbedFooter{Text: "USGS national volcanic threat assessment"},
	}
}

func tallestEmbed(snap *snapshot) *discordgo.MessageEmbed {
	infos := slices.SortedFunc(maps.Values(snap.infos), func(a, b volcanoInfo) int {
		return cmp.Or(cmp.Compare(b.Elevation, a.Elevation), cmp.Compare(a.Name, b.Name))
	})
	var lines []string
	for i, info := range infos[:min(len(infos), 10)] {
		// Some of the URLs HANS gives have a space, which ends a link.
		lines = append(lines, fmt.Sprintf("**%d. [%s](%s)**, %.0f m, %s", i+1, info.Name, strings.ReplaceAll(info.URL, " ", "%20"), info.Elevation, info.Region))
	}
	return &discordgo.MessageEmbed{
		Title:       "The tallest US volcanoes",
		Description: strings.Join(lines, "\n"),
		Color:       0x3498db,
	}
}

// historyEmbed lists the notices for aviation about a volcano, newest first.
func historyEmbed(v volcano, info volcanoInfo, notices []vona) *discordgo.MessageEmbed {
	color, _ := colorOf(v.ColorCode)
	embed := &discordgo.MessageEmbed{
		Title: v.Name + " over the last year",
		URL:   info.URL,
		Color: color,
	}

	notices = slices.DeleteFunc(slices.Clone(notices), func(n vona) bool { return n.VNum != v.VNum })
	if len(notices) == 0 {
		embed.Description = "No notice in the last year, it is " + v.status() + "."
		return embed
	}
	const maxLines = 10
	var lines []string
	for _, n := range notices[:min(len(notices), maxLines)] {
		_, emoji := colorOf(n.ColorCode)
		lines = append(lines, fmt.Sprintf("%s <t:%d:D> **[%s / %s](%s)**\n%s", emoji, n.SentUnix, n.AlertLevel, n.ColorCode, n.URL, n.synopsis()))
	}
	embed.Description = strings.Join(lines, "\n\n")
	embed.Footer = &discordgo.MessageEmbedFooter{Text: fmt.Sprintf("%d notices for aviation in the last year, the %d newest shown", len(notices), len(lines))}
	return embed
}

// sunEmbed tells when the sun rises and sets at a volcano, from one of its webcams.
func sunEmbed(v volcano, w ashcam.Webcam) *discordgo.MessageEmbed {
	// The API gives the sunrise and sunset of the UTC date, the next ones are
	// a matter of days. It doesn't know the timezone of its webcams, Discord
	// shows the reader's.
	next := func(t time.Time) string {
		t = t.Add(time.Since(t).Truncate(24 * time.Hour))
		if t.Before(time.Now()) {
			t = t.Add(24 * time.Hour)
		}
		return fmt.Sprintf("<t:%d:t>, <t:%d:R>", t.Unix(), t.Unix())
	}
	// The sunset the API gives can be the one before the sunrise.
	daylight := w.Sun.Sunset.Sub(w.Sun.Sunrise) % (24 * time.Hour)
	if daylight < 0 {
		daylight += 24 * time.Hour
	}

	description := "🌙 It is night at " + v.Name + "."
	if w.Sun.TimeOfDay() == ashcam.Day {
		description = "☀️ It is day at " + v.Name + "."
	}
	color, _ := colorOf(v.ColorCode)
	return &discordgo.MessageEmbed{
		Title:       "The sun at " + v.Name,
		Description: description,
		Color:       color,
		Fields: []*discordgo.MessageEmbedField{
			{Name: "Next sunrise", Value: next(w.Sun.Sunrise)},
			{Name: "Next sunset", Value: next(w.Sun.Sunset)},
			{Name: "Daylight", Value: fmt.Sprintf("%d h %02d min", int(daylight.Hours()), int(daylight.Minutes())%60)},
		},
		Footer: &discordgo.MessageEmbedFooter{Text: "Civil twilight, seen from " + w.Name},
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

func webcamEmbeds(cams []ashcam.Webcam, color int) []*discordgo.MessageEmbed {
	var embeds []*discordgo.MessageEmbed
	for _, w := range cams[:min(len(cams), 4)] {
		embeds = append(embeds, &discordgo.MessageEmbed{
			Title:     w.Name,
			URL:       w.ExternalURL,
			Color:     color,
			Image:     &discordgo.MessageEmbedImage{URL: w.NewestImage.URL},
			Timestamp: w.NewestImage.Time.Format(time.RFC3339),
		})
	}
	return embeds
}

// nearbyEmbed lists the webcams around a volcano, nearest first, whatever the
// volcano they look at.
func nearbyEmbed(v volcano, info volcanoInfo, near []ashcam.Webcam, radius float64, color int) *discordgo.MessageEmbed {
	embed := &discordgo.MessageEmbed{
		Title: fmt.Sprintf("Webcams within %.0f km of %s", radius, v.Name),
		URL:   info.URL,
		Color: color,
	}

	const maxLines = 15
	var lines []string
	for _, w := range near[:min(len(near), maxLines)] {
		line := "**" + w.Name + "**"
		if link := cmp.Or(w.ExternalURL, w.CurrentImageURL); link != "" {
			// Square brackets in a name would end the link text early.
			line = fmt.Sprintf("**[%s](%s)**", strings.NewReplacer("[", "(", "]", ")").Replace(w.Name), link)
		}
		line += fmt.Sprintf(", %.0f km", w.DistanceTo(info.Latitude, info.Longitude))
		if w.LastImage.IsZero() {
			line += ", no image"
		} else {
			line += fmt.Sprintf(", last image <t:%d:R>", w.LastImage.Unix())
		}
		lines = append(lines, line)

		if embed.Image == nil && time.Since(w.NewestImage.Time) < 24*time.Hour {
			embed.Image = &discordgo.MessageEmbedImage{URL: w.NewestImage.URL}
			embed.Footer = &discordgo.MessageEmbedFooter{Text: "Seen from " + w.Name}
			embed.Timestamp = w.NewestImage.Time.Format(time.RFC3339)
		}
	}
	if more := len(near) - maxLines; more > 0 {
		lines = append(lines, fmt.Sprintf("\nand %d more.", more))
	}
	embed.Description = strings.Join(lines, "\n")
	return embed
}

func followEmbed(name string, img ashcam.Image) *discordgo.MessageEmbed {
	return &discordgo.MessageEmbed{
		Title:     name,
		Color:     0x3498db,
		Image:     &discordgo.MessageEmbedImage{URL: img.URL},
		Timestamp: img.Time.Format(time.RFC3339),
	}
}

func compareEmbeds(w ashcam.Webcam, color int) []*discordgo.MessageEmbed {
	return []*discordgo.MessageEmbed{
		{
			Title: w.Name + ", on a clear day",
			Color: color,
			Image: &discordgo.MessageEmbedImage{URL: w.ClearImageURL},
		},
		{
			Title:     w.Name + ", latest",
			Color:     color,
			Image:     &discordgo.MessageEmbedImage{URL: w.NewestImage.URL},
			Timestamp: w.NewestImage.Time.Format(time.RFC3339),
		},
	}
}

// activityEmbeds shows the newest images USGS flagged as volcanic activity in
// the last 30 days.
func activityEmbeds(ctx context.Context, client *ashcam.Client, snap *snapshot) ([]*discordgo.MessageEmbed, error) {
	images, err := client.InterestingImages(ctx, 30)
	if err != nil {
		return nil, fmt.Errorf("unable to get interesting images, err: %w", err)
	}
	slices.SortFunc(images, func(a, b ashcam.Image) int { return b.Time.Compare(a.Time) })

	var embeds []*discordgo.MessageEmbed
	for _, img := range images[:min(len(images), 4)] {
		embeds = append(embeds, &discordgo.MessageEmbed{
			Title:     cmp.Or(snap.names[img.WebcamCode], img.WebcamCode),
			Color:     0xe74c3c,
			Image:     &discordgo.MessageEmbedImage{URL: img.URL},
			Timestamp: img.Time.Format(time.RFC3339),
		})
	}
	return embeds, nil
}
