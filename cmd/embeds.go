package main

import (
	"cmp"
	"context"
	"fmt"
	"html"
	"regexp"
	"slices"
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

func volcanoEmbed(ctx context.Context, snap *snapshot, v volcano) (*discordgo.MessageEmbed, error) {
	info, err := facts(ctx, v)
	if err != nil {
		return nil, err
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
		embed.Timestamp = cams[0].NewestImage.Time.Format(time.RFC3339)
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
			embed.Footer = &discordgo.MessageEmbedFooter{Text: "Live from " + w.Name}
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
			Title:     w.Name + ", now",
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
