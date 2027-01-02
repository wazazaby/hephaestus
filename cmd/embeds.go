package main

import (
	"cmp"
	"context"
	"fmt"
	"html"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/wazazaby/ashcam-go"
	"github.com/wazazaby/hans-go"
	xhtml "golang.org/x/net/html"
)

func colorOf(code hans.ColorCode) (int, string) {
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

func volcanoEmbed(snap *snapshot, v hans.Volcano, cams []ashcam.Webcam) *discordgo.MessageEmbed {
	info := snap.infos[v.VNum]

	color, emoji := colorOf(v.ColorCode)
	embed := &discordgo.MessageEmbed{
		Title:       v.Name,
		URL:         info.URL,
		Description: info.Description,
		Color:       color,
		Fields: []*discordgo.MessageEmbedField{
			{Name: "Status", Value: emoji + " " + status(v)},
			{Name: "Elevation", Value: fmt.Sprintf("%.0f m", info.ElevationMeters), Inline: true},
		},
		Footer: &discordgo.MessageEmbedFooter{Text: v.Observatory},
	}
	if info.Region != "" {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Region", Value: info.Region, Inline: true})
	}
	if info.Threat != "" {
		embed.Fields = append(embed.Fields, &discordgo.MessageEmbedField{Name: "Threat", Value: info.Threat, Inline: true})
	}

	if len(cams) > 0 {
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
			lines = append(lines, fmt.Sprintf("%s **%s**: %s", emoji, v.Name, status(v)))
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
func digestEmbed(snap *snapshot) *discordgo.MessageEmbed {
	embed := statusEmbed(snap)
	embed.Title, embed.Timestamp = "Volcano digest", time.Now().Format(time.RFC3339)

	today := filter(slices.Values(snap.notices), func(n hans.VONA) bool { return time.Since(n.Sent.Time) < 24*time.Hour })
	recent := slices.Collect(take(apply(today, func(n hans.VONA) string {
		_, emoji := colorOf(n.ColorCode)
		return fmt.Sprintf("%s **%s**: [%s / %s](%s), <t:%d:R>", emoji, n.Name, n.AlertLevel, n.ColorCode, n.URL, n.Sent.Unix())
	}), 10))
	if len(recent) > 0 {
		embed.Description += "\n\n**Notices in the last 24 hours**\n" + strings.Join(recent, "\n")
	}

	if watched := snap.withWebcams(); len(watched) > 0 {
		top := slices.MaxFunc(watched, byRank)
		cam := snap.webcams[top.VNum][0]
		embed.Image = &discordgo.MessageEmbedImage{URL: cam.NewestImage.URL}
		embed.Footer = &discordgo.MessageEmbedFooter{Text: "Seen from " + cam.Name}
	}
	return embed
}

// eruptionEmbeds shows the volcanoes at ORANGE or RED, the most active first,
// each with what its latest notice says and a live view when it has one.
func eruptionEmbeds(snap *snapshot) []*discordgo.MessageEmbed {
	var embeds []*discordgo.MessageEmbed
	for _, v := range snap.erupting() {
		color, emoji := colorOf(v.ColorCode)
		embed := &discordgo.MessageEmbed{
			Title:       fmt.Sprintf("%s %s, %s / %s", emoji, v.Name, v.AlertLevel, v.ColorCode),
			URL:         v.NoticeURL,
			Description: fmt.Sprintf("Since <t:%d:R>.", v.Sent.Unix()),
			Color:       color,
		}
		if n, ok := find(snap.notices, func(n hans.VONA) bool { return n.VNum == v.VNum }); ok {
			embed.Description = synopsis(n)
			embed.Timestamp = n.Sent.Time.Format(time.RFC3339)
		}
		if cams := snap.webcams[v.VNum]; len(cams) > 0 {
			embed.Image = &discordgo.MessageEmbedImage{URL: cams[0].NewestImage.URL}
			embed.Footer = &discordgo.MessageEmbedFooter{Text: "Seen from " + cams[0].Name}
		}
		embeds = append(embeds, embed)
	}
	return embeds
}

// bulletinsEmbed lists what the observatories sent in the last days, newest
// first, with a menu to read one.
func bulletinsEmbed(bulletins []hans.Notice, days int64) (*discordgo.MessageEmbed, []discordgo.MessageComponent) {
	embed := &discordgo.MessageEmbed{
		Title: fmt.Sprintf("Observatory bulletins, last %d days", days),
		URL:   "https://volcanoes.usgs.gov/hans-public/",
		Color: 0x3498db,
	}

	bulletins = slices.SortedFunc(filter(slices.Values(bulletins), func(b hans.Notice) bool {
		return time.Since(b.Sent.Time) <= time.Duration(days)*24*time.Hour
	}), func(a, b hans.Notice) int { return b.Sent.Compare(a.Sent.Time) })
	const maxLines = 15
	var lines []string
	var options []discordgo.SelectMenuOption
	for _, b := range bulletins[:min(len(bulletins), maxLines)] {
		lines = append(lines, fmt.Sprintf("<t:%d:f> **[%s](%s)**, %s\n%s", b.Sent.Unix(), b.Type, b.URL, b.Observatory, b.Volcanoes))
		// Discord refuses a description over 100 characters.
		about := []rune(b.Volcanoes)
		options = append(options, discordgo.SelectMenuOption{
			Label:       b.Sent.UTC().Format("Jan 2") + ", " + b.Type + ", " + b.Observatory,
			Description: string(about[:min(len(about), 100)]),
			Value:       b.ID,
		})
	}
	if more := len(bulletins) - maxLines; more > 0 {
		lines = append(lines, fmt.Sprintf("and %d more.", more))
	}
	embed.Description = cmp.Or(strings.Join(lines, "\n\n"), "No observatory sent anything.")
	return embed, noticeMenu("", options)
}

// threatEmbed ranks the US volcanoes by the threat USGS assessed for them,
// which is about what they could do, not what they do today.
func threatEmbed(snap *snapshot) *discordgo.MessageEmbed {
	levels := []string{"Very High Threat", "High Threat", "Moderate Threat", "Low Threat", "Very Low Threat"}
	names := make(map[string][]string)
	for _, info := range slices.SortedFunc(maps.Values(snap.infos), func(a, b hans.Info) int { return cmp.Compare(a.Name, b.Name) }) {
		name := info.Name
		if v, ok := find(snap.volcanoes, func(v hans.Volcano) bool { return v.VNum == info.VNum }); ok && info.Threat == levels[0] {
			_, emoji := colorOf(v.ColorCode)
			name = emoji + " " + name
		}
		names[info.Threat] = append(names[info.Threat], name)
	}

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
	infos := slices.SortedFunc(maps.Values(snap.infos), func(a, b hans.Info) int {
		return cmp.Or(cmp.Compare(b.ElevationMeters, a.ElevationMeters), cmp.Compare(a.Name, b.Name))
	})
	var lines []string
	for i, info := range infos[:min(len(infos), 10)] {
		lines = append(lines, fmt.Sprintf("**%d. [%s](%s)**, %.0f m, %s", i+1, info.Name, info.URL, info.ElevationMeters, info.Region))
	}
	return &discordgo.MessageEmbed{
		Title:       "The tallest US volcanoes",
		Description: strings.Join(lines, "\n"),
		Color:       0x3498db,
	}
}

// historyEmbed lists the notices for aviation about a volcano, newest first,
// with a menu to read one.
func historyEmbed(snap *snapshot, v hans.Volcano) (*discordgo.MessageEmbed, []discordgo.MessageComponent) {
	color, _ := colorOf(v.ColorCode)
	embed := &discordgo.MessageEmbed{
		Title: v.Name + " over the last year",
		URL:   snap.infos[v.VNum].URL,
		Color: color,
	}

	notices := slices.Collect(filter(slices.Values(snap.notices), func(n hans.VONA) bool { return n.VNum == v.VNum }))
	if len(notices) == 0 {
		embed.Description = "No notice in the last year, it is " + status(v) + "."
		return embed, nil
	}
	const maxLines = 10
	var lines []string
	var options []discordgo.SelectMenuOption
	for _, n := range notices[:min(len(notices), maxLines)] {
		_, emoji := colorOf(n.ColorCode)
		lines = append(lines, fmt.Sprintf("%s <t:%d:D> **[%s / %s](%s)**\n%s", emoji, n.Sent.Unix(), n.AlertLevel, n.ColorCode, n.URL, synopsis(n)))
		options = append(options, discordgo.SelectMenuOption{
			Label: fmt.Sprintf("%s, %s / %s", n.Sent.UTC().Format("Jan 2, 2006"), n.AlertLevel, n.ColorCode),
			Value: n.ID,
		})
	}
	embed.Description = strings.Join(lines, "\n\n")
	embed.Footer = &discordgo.MessageEmbedFooter{Text: fmt.Sprintf("%d notices for aviation in the last year, the %d newest shown", len(notices), len(lines))}
	return embed, noticeMenu(v.VNum, options)
}

// sunEmbed tells when the sun rises and sets at a volcano, from one of its webcams.
func sunEmbed(v hans.Volcano, w ashcam.Webcam) *discordgo.MessageEmbed {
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
	daylight := w.Sun.Daylight()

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
		was, ok := find(old.volcanoes, func(o hans.Volcano) bool { return o.VNum == v.VNum })
		if !ok || was.ColorCode == v.ColorCode && was.AlertLevel == v.AlertLevel {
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

var blankLines = regexp.MustCompile(`\n\s*\n`)

// noticeEmbed shows what a notice says about a volcano, or all it says when
// the volcano is not one.
func noticeEmbed(notice hans.FullNotice, v hans.Volcano) *discordgo.MessageEmbed {
	// A bulletin covers every volcano of its observatory, one section each.
	var texts []string
	code := notice.HighestColorCode
	for _, section := range notice.Sections {
		if v.VNum != "" && section.VNum != v.VNum {
			continue
		}
		// Discord shows Markdown, the summary is HTML.
		var markdown strings.Builder
		tokens := xhtml.NewTokenizer(strings.NewReader(section.Summary))
		for kind := tokens.Next(); kind != xhtml.ErrorToken; kind = tokens.Next() {
			name, _ := tokens.TagName()
			switch tag, closing := string(name), kind == xhtml.EndTagToken; {
			case kind == xhtml.TextToken:
				markdown.Write(tokens.Text())
			case tag == "b" || tag == "strong":
				markdown.WriteString("**")
			case tag == "br" || tag == "li" && closing:
				markdown.WriteString("\n")
			case tag == "p" && closing:
				markdown.WriteString("\n\n")
			case tag == "li":
				markdown.WriteString("- ")
			}
		}
		summary := blankLines.ReplaceAllString(strings.ReplaceAll(markdown.String(), "\u00a0", " "), "\n\n")
		texts = append(texts, strings.TrimSpace("**"+html.UnescapeString(section.Synopsis)+"**\n\n"+strings.TrimSpace(summary)))
		if v.VNum != "" {
			code = section.ColorCode
		}
	}
	text := cmp.Or(strings.Join(texts, "\n\n"), "This bulletin has no section about "+cmp.Or(v.Name, "a volcano")+", follow the link for the full text.")
	// Discord refuses a description over 4096 characters.
	if runes := []rune(text); len(runes) > 3500 {
		text = string(runes[:3500]) + "…"
	}

	color, _ := colorOf(code)
	return &discordgo.MessageEmbed{
		Title: cmp.Or(v.Name, notice.Title),
		// The newest notice of a volcano comes with a link that is not its public page.
		URL:         "https://volcanoes.usgs.gov/hans-public/notice/" + notice.ID,
		Description: text,
		Color:       color,
		Footer:      &discordgo.MessageEmbedFooter{Text: notice.Title},
		Timestamp:   notice.Sent.Format(time.RFC3339),
	}
}

func webcamEmbeds(cams []ashcam.Webcam, color int) []*discordgo.MessageEmbed {
	return slices.Collect(apply(take(slices.Values(cams), 4), func(w ashcam.Webcam) *discordgo.MessageEmbed {
		embed := imageEmbed(w.Name, color, w.NewestImage)
		embed.URL = w.ExternalURL
		return embed
	}))
}

// nearbyEmbed lists the webcams around a volcano, nearest first, whatever the
// volcano they look at.
func nearbyEmbed(v hans.Volcano, info hans.Info, near []ashcam.Webcam, radius float64) *discordgo.MessageEmbed {
	color, _ := colorOf(v.ColorCode)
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

// imageEmbed shows an image under a title, with when it was taken.
func imageEmbed(title string, color int, img ashcam.Image) *discordgo.MessageEmbed {
	return &discordgo.MessageEmbed{
		Title:     title,
		Color:     color,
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
		imageEmbed(w.Name+", latest", color, w.NewestImage),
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

	return slices.Collect(apply(take(slices.Values(images), 4), func(img ashcam.Image) *discordgo.MessageEmbed {
		w, _ := find(snap.catalog, func(w ashcam.Webcam) bool { return w.Code == img.WebcamCode })
		return imageEmbed(cmp.Or(w.Name, img.WebcamCode), 0xe74c3c, img)
	})), nil
}
