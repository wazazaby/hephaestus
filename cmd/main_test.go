package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/wazazaby/ashcam-go"
	"github.com/wazazaby/ashcam-go/clarity"
	"github.com/wazazaby/hans-go"
	"go.uber.org/zap"
)

const hour, day = 3600, 24 * 3600

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// usgs stands in for HANS, Ashcam and the map service: it answers from bodies
// keyed by a part of the URL.
func usgs(t *testing.T, unix int64) *ashcam.Client {
	marshal := func(v any) string {
		b, _ := json.Marshal(v)
		return string(b)
	}
	var picture, basemap bytes.Buffer
	jpeg.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 800, 600)), nil)
	png.Encode(&basemap, image.NewRGBA(image.Rect(0, 0, 1000, 1000)))

	webcam := func(code, vnum string, age, first int64, night, more string) string {
		return fmt.Sprintf(`{"webcamCode":%[1]q,"webcamName":"Cam [%[1]s]","vnum":%[2]q,"firstImageTimestamp":%[3]d,"lastImageTimestamp":%[4]d,
			"currentThumbImageUrl":"http://ashcam/thumb-%[1]s.jpg","currentMediumImageUrl":"http://ashcam/medium-%[1]s.jpg",
			"newestImage":{"imageUrl":"http://ashcam/%[1]s.jpg","imageTimestamp":%[4]d,"isNighttimeInd":%[5]q}%[6]s}`, code, vnum, unix-first, unix-age, night, more)
	}
	// Five of the 35 images of the last day are taken at night, and can't be downloaded.
	var images []string
	for i := range 35 {
		name, night := "day", "N"
		if i%7 == 0 {
			name, night = "night", "Y"
		}
		images = append(images, fmt.Sprintf(`{"imageUrl":"http://ashcam/%s.jpg","imageTimestamp":%d,"isNighttimeInd":%q}`, name, unix-int64(35-i)*600, night))
	}

	// gray is an image of that brightness, with one pixel in two that much brighter.
	gray := func(y, stripes uint8) string {
		var encoded bytes.Buffer
		filled := image.NewRGBA(image.Rect(0, 0, 160, 120))
		draw.Draw(filled, filled.Bounds(), image.NewUniform(color.Gray{y}), image.Point{}, draw.Src)
		for x := 0; x < 160; x += 2 {
			draw.Draw(filled, image.Rect(x, 0, x+1, 120), image.NewUniform(color.Gray{y + stripes}), image.Point{}, draw.Src)
		}
		jpeg.Encode(&encoded, filled, &jpeg.Options{Quality: 100})
		return encoded.String()
	}

	lit, foggy, bright, dim := gray(clarity.MinBrightness+3, 40), gray(clarity.MinBrightness+3, 3), gray(clarity.MinBrightness+3, 0), gray(clarity.MinBrightness-50, 60)
	// Newest first: too close to the newest image, dim, bright, foggy, bright, clear, and never looked at.
	var past []string
	for i, name := range []string{"clear", "dim", "bright", "foggy", "bright", "clear", "clear"} {
		past = append(past, fmt.Sprintf(`{"imageUrl":"http://ashcam/%s.jpg","imageTimestamp":%d}`, name, unix-int64(1+3*i)*hour))
	}

	bodies := map[string]string{
		// The newest image of c1 is clear, the one of c2 and of c3 black.
		"/c1.jpg": lit, "/thumb-c1.jpg": lit, "/medium-c1.jpg": lit, "/thumb-c2.jpg": dim, "/thumb-c3.jpg": dim,
		"/clear.jpg": lit, "/thumb-clear.jpg": lit, "/foggy.jpg": foggy, "/thumb-foggy.jpg": foggy,
		"/bright.jpg": bright, "/thumb-bright.jpg": bright, "/dim.jpg": dim, "/thumb-dim.jpg": dim,
		"/imageApi/webcam/c2/": `{"images":[` + strings.Join(past, ",") + `]}`,
		"/day.jpg":             picture.String(),
		"/MapServer/export":    basemap.String(),
		"/getMonitoredVolcanoes": marshal([]hans.Volcano{
			{Name: "Zulu", VNum: "1", AlertLevel: "NORMAL", ColorCode: "GREEN"},
			{Name: "Bravo", VNum: "2", AlertLevel: "ADVISORY", ColorCode: "YELLOW", NoticeURL: "http://n/2", Sent: hans.Time{Time: time.Unix(unix-2*hour, 0)}},
			{Name: "Charlie", VNum: "3", AlertLevel: "WATCH", ColorCode: "ORANGE", NoticeURL: "http://n/3", Observatory: "AVO", Sent: hans.Time{Time: time.Unix(unix-3*day, 0)}},
			{Name: "Delta", VNum: "4", AlertLevel: "WARNING", ColorCode: "RED", NoticeURL: "http://n/4", Sent: hans.Time{Time: time.Unix(unix-hour, 0)}},
			{Name: "Alpha", VNum: "5", AlertLevel: "NORMAL", ColorCode: "GREEN"},
			{Name: "A whole region"},
		}),
		// On the map of Hawaii, Delta is in the north west corner and Zulu in the middle of the north edge.
		"/getUSVolcanoes": marshal([]hans.Info{
			{VNum: "1", Name: "Zulu", ElevationMeters: 100, Threat: "Low Threat", Latitude: 21.5, Longitude: -156.4, ImageURL: "http://v/zulu.jpg"},
			{VNum: "2", Name: "Bravo", ElevationMeters: 4000, Threat: "High Threat", Latitude: 19.4, Longitude: -155.3},
			{VNum: "3", Name: "Charlie", ElevationMeters: 3000, Threat: "Very High Threat", Region: "Alaska", URL: "http://v/3", Description: "Charlie is a volcano.", Latitude: 61, Longitude: -153},
			{VNum: "4", Name: "Delta", ElevationMeters: 5000, Threat: "Very High Threat", URL: "http://v/delta 4", Latitude: 21.5, Longitude: -158.5},
			{VNum: "5", Name: "Alpha", ElevationMeters: 4000, Threat: "Low Threat", Latitude: 60, Longitude: -150},
			{VNum: "9", Name: "Unmonitored", ElevationMeters: 6000, Threat: "Very High Threat"},
		}),
		"/getVonasWithinLastYear": marshal([]hans.VONA{
			{VNum: "3", Name: "Charlie", AlertLevel: "ADVISORY", ColorCode: "YELLOW", Synopsis: "AVO Charlie YELLOW/ADVISORY - " + strings.Repeat("é", 250), URL: "http://vona/3a", ID: "3a", Sent: hans.Time{Time: time.Unix(unix-9*day, 0)}},
			{VNum: "3", Name: "Charlie", AlertLevel: "WATCH", ColorCode: "ORANGE", Synopsis: "AVO Charlie ORANGE/WATCH - Lava flows.", URL: "http://vona/3b", ID: "3b", Sent: hans.Time{Time: time.Unix(unix-3*day, 0)}},
			{VNum: "2", Name: "Bravo", AlertLevel: "ADVISORY", ColorCode: "YELLOW", Synopsis: "HVO Bravo YELLOW/ADVISORY - Unrest.", URL: "http://vona/2", Sent: hans.Time{Time: time.Unix(unix-2*hour, 0)}},
		}),
		"/getRecentNotices": marshal([]hans.Notice{
			{ID: "old", Volcanoes: "Charlie" + strings.Repeat("é", 100), Type: "Weekly Update", Observatory: "AVO", URL: "http://b/old", Sent: hans.Time{Time: time.Unix(unix-3*day, 0)}},
			{ID: "new", Volcanoes: "Bravo", Type: "Daily Update", Observatory: "HVO", URL: "http://b/new", Sent: hans.Time{Time: time.Unix(unix-hour, 0)}},
		}),
		"/newestForVolcano/3": `{"noticeTitle":"AVO Weekly","noticeId":"weekly","noticeHighestColorCode":"RED","sent_unixtime":86400,"noticeSections":[{"vnum":"9","synopsis":"Not it","summary":"other"},
			{"vnum":"3","colorCode":"YELLOW","synopsis":"Lava &amp; ash","summary":"<p>Line one<br>two</p><ul><li><b>bold</b>&nbsp;item</li></ul>"}]}`,
		"/getNotice/old": `{"notice_title":"AVO Weekly","notice_identifier":"old","highest_color_code":"ORANGE","sent_unixtime":86400,"notice_sections":[
			{"vnum":"9","colorCode":"GREEN","synopsis":"Other","summary":"<p>Quiet.</p>"},{"vnum":"3","colorCode":"YELLOW","synopsis":"Charlie","summary":"<p>Lava.</p>"}]}`,
		"/getNotice/empty": `{"notice_title":"HVO Statement","notice_identifier":"empty","notice_sections":[]}`,
		// Charlie has three fresh webcams, Bravo a stale one that knows its sun.
		"/webcamApi/webcams": `{"webcams":[` + strings.Join([]string{
			webcam("c1", "3", hour, 9*day+12*hour, "N", ""),
			webcam("c2", "3", 600, 2*day, "Y", `,"externalUrl":"test"`),
			webcam("c3", "3", 1800, 2*day, "N", `,"clearImageUrl":"http://ashcam/clear.jpg","latitude":61,"longitude":-152`),
			webcam("b1", "2", 2*day, 9*day, "N", fmt.Sprintf(`,"currentImageUrl":"http://ashcam/now.jpg","latitude":19.5,"longitude":-155.3,
				"suninfo":{"time_in_unixtime":%d,"civil_twilight_sunrise_unixtime":%d,"civil_twilight_sunset_unixtime":%d}`, unix, unix-3*hour, unix+7*hour)),
		}, ",") + `]}`,
		"/imageApi/webcam/c3/":  `{"images":[` + strings.Join(images, ",") + `]}`,
		"/imageApi/webcam/quiz": `{"images":[]}`,
		// One image an hour before the end of what is asked for, which is the
		// middle of the day /month asks for: each day has its own.
		"/imageApi/webcam/c1/": `{"images":[{"imageUrl":"http://ashcam/day.jpg","imageTimestamp":MIDDAY,"isNighttimeInd":"N"}]}`,
		"/imageApi/interesting/30": fmt.Sprintf(`{"images":[{"webcamCode":"c1","imageUrl":"http://ashcam/older.jpg","imageTimestamp":%d},
			{"webcamCode":"gone","imageUrl":"http://ashcam/newer.jpg","imageTimestamp":%d}]}`, unix-2*day, unix-day),
	}

	transport := httpClient.Transport
	t.Cleanup(func() { httpClient.Transport = transport })
	httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if err := context.Cause(r.Context()); err != nil {
			return nil, err
		}
		res := &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody, Header: http.Header{}, Request: r}
		for part, body := range bodies {
			if strings.Contains(r.URL.Path, part) {
				if parts := strings.Split(r.URL.Path, "/"); len(parts) > 5 {
					until, _ := strconv.ParseInt(parts[5], 10, 64)
					body = strings.ReplaceAll(body, "MIDDAY", fmt.Sprint(until-hour))
				}
				res.StatusCode, res.Body = http.StatusOK, io.NopCloser(strings.NewReader(body))
			}
		}
		return res, nil
	})
	return ashcam.NewClient(ashcam.WithBaseURL("http://ashcam"), ashcam.WithHTTPClient(httpClient))
}

// flat is everything a reply shows, in reading order.
func flat(r reply) string {
	parts := []string{r.content}
	for _, e := range r.embeds {
		parts = append(parts, e.Title, e.URL, e.Description)
		for _, f := range e.Fields {
			parts = append(parts, f.Name+": "+f.Value)
		}
		if e.Footer != nil {
			parts = append(parts, e.Footer.Text)
		}
		if e.Image != nil {
			parts = append(parts, e.Image.URL)
		}
	}
	for _, f := range r.files {
		shown := f.Name
		if animation, err := gif.DecodeAll(f.Reader); err == nil {
			shown = fmt.Sprintf("%s, %d frames of %s", f.Name, len(animation.Image), animation.Image[0].Rect.Size())
		}
		parts = append(parts, shown)
	}
	components, _ := json.Marshal(r.components)
	return strings.Join(append(parts, string(components)), "\n")
}

// check wants each text in the reply, after the one before it, and none of
// those that start with a "!".
func check(t *testing.T, name string, r reply, want ...string) {
	got, from := flat(r), 0
	for _, text := range want {
		if absent, ok := strings.CutPrefix(text, "!"); ok {
			if strings.Contains(got, absent) {
				t.Errorf("%s: unexpected %q in\n%s", name, absent, got)
			}
			continue
		}
		idx := strings.Index(got[from:], text)
		if idx < 0 {
			t.Errorf("%s: no %q, or not in that order, in\n%s", name, text, got)
			return
		}
		from += idx + len(text)
	}
}

// HANS is asked through the transport [usgs] sets.
var notices = hans.NewClient(hans.WithBaseURL("http://usgs"), hans.WithHTTPClient(httpClient))

// The commands run on the fake clock: the pauses of the clients between two
// tries, when USGS is down, take no time.
func TestCommands(t *testing.T) { synctest.Test(t, testCommands) }

func testCommands(t *testing.T) {
	// The bot saves its files where it runs, and remembers what it asked USGS.
	t.Chdir(t.TempDir())
	backfilled.Clear()
	basemaps.Clear()
	ctx, unix := t.Context(), time.Now().Unix()
	b := &bot{
		logger:        zap.NewNop(),
		client:        usgs(t, unix),
		hans:          notices,
		alertChannels: map[string]string{"server": "alerts", "other": "nope"},
		digests:       map[string]digest{"server": {Channel: "digest", Hour: 8}},
		follows:       map[string]follow{"here": {Guild: "server", Name: "Cam [c3]", Minutes: 30}, "there": {Guild: "other"}},
		sights:        map[string]sight{},
		scores:        map[string]map[string]score{"server": {"ann": {2, 5}, "bob": {4, 4}, "cy": {2, 3}, "dan": {0, 1}}, "other": {"dee": {9, 9}}},
	}
	snap, err := b.load(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Discord refuses a link that isn't one, and the whole message with it.
	if w, _ := find(snap.catalog, func(w ashcam.Webcam) bool { return w.Code == "c2" }); w.ExternalURL != "" {
		t.Errorf("got %q as the link of c2, want none", w.ExternalURL)
	}
	// Discord refuses a link with a space.
	if got := snap.infos["4"].URL; got != "http://v/delta%204" {
		t.Errorf("got %q as the link of Delta", got)
	}
	at := func(format string, ago int64) string { return fmt.Sprintf(format, unix-ago) }
	typed := func(kind discordgo.InteractionType, command, name string) *discordgo.InteractionCreate {
		return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
			Type: kind, ID: "id", AppID: "app", GuildID: "server", ChannelID: "here", Member: &discordgo.Member{User: &discordgo.User{ID: "ann"}},
			Data: discordgo.ApplicationCommandInteractionData{Name: command, Options: []*discordgo.ApplicationCommandInteractionDataOption{
				{Name: "name", Type: discordgo.ApplicationCommandOptionString, Value: name},
			}},
		}}
	}
	clicked := func(component string, values ...string) *discordgo.InteractionCreate {
		i := typed(discordgo.InteractionMessageComponent, "", "")
		i.Data = discordgo.MessageComponentInteractionData{CustomID: component, Values: values}
		return i
	}
	// The webcams of the snapshot the commands read are sorted by what they show.
	b.rate(ctx, snap)
	sorted := b.sorted(snap)

	// A command is written as it is typed: its name, then the volcano or the
	// options it takes.
	tests := map[string][]string{
		"status": {
			"Elevated volcanoes", at("🟡 **Bravo**: [ADVISORY / YELLOW](http://n/2), <t:%d:R>\n🟠 **Charlie**", 2*hour),
			"🔴 **Delta**", "🟢 2 other monitored volcanoes are quiet.", "!Alpha", "!region",
		},
		"volcano 3": {
			"Charlie\nhttp://v/3\nCharlie is a volcano.", "Status: 🟠 [WATCH / ORANGE](http://n/3)", "Elevation: 3000 m",
			"Region: Alaska", "Threat: Very High Threat", "AVO, seen from Cam [c1]", "http://ashcam/c1.jpg",
		},
		"volcano zulu": {"Zulu", "Status: 🟢 NORMAL / GREEN", "Elevation: 100 m", "Threat: Low Threat", "http://v/zulu.jpg", "!Region", "!seen from"},
		"volcano nope": {"I don't know that volcano"},
		"random":       {"Charlie"},
		// The webcams with a clear image come first, the black one last.
		"webcam CHARLIE": {"Cam [c1]", "http://ashcam/c1.jpg", "Cam [c2]", "Cam [c3]", "!Cam [b1]"},
		"webcam 2":       {"I have nothing to show for Bravo here"},
		"webcams 3":      {"Cam [c1]", "!Cam [c3]\n", "Pick a webcam", `"value":"c1"`, `"default":true`, `"value":"c2"`, `"default":false`, `"value":"c3"`},
		"compare 3":      {"Cam [c3], on a clear day", "http://ashcam/clear.jpg", "Cam [c3], latest", "http://ashcam/c3.jpg"},
		"compare 2":      {"I have nothing to show for Bravo here"},
		"timelapse 3":    {"Cam [c1]", "The last 24 hours.", "attachment://timelapse.gif", "timelapse.gif, 1 frames of (400,300)"},
		// c1 has ten days of images. /month asks USGS for the days it has no
		// frame of, which leaves out the day of its image of an hour ago: that
		// frame is of another size here, and is skipped.
		"month 3":     {"Cam [c1]", "The last 30 days, one image a day.", "month.gif, 9 frames of (400,300)"},
		"notice 3":    {"Charlie\nhttps://volcanoes.usgs.gov/hans-public/notice/weekly\n**Lava & ash**\n\nLine one\ntwo\n\n- **bold** item\nAVO Weekly", "!Not it"},
		"notice 5":    {"I have nothing to show for Alpha here"},
		"history 5":   {"Alpha over the last year", "No notice in the last year, it is NORMAL / GREEN.", "\nnull"},
		"activity":    {"gone", "http://ashcam/newer.jpg", "Cam [c1]", "http://ashcam/older.jpg"},
		"quiz":        {"Too few volcanoes have a recent image"},
		"leaderboard": {"**Quiz leaderboard**\n🥇 <@bob>: 4 right out of 4\n🥈 <@cy>: 2 right out of 3\n🥉 <@ann>: 2 right out of 5\n4. <@dan>: 0 right out of 1", "!dee"},
		"tallest":     {"**1. [Unmonitored]()**, 6000 m", "**2. [Delta](http://v/delta%204)**, 5000 m", "**3. [Alpha]", "**4. [Bravo]", "**6. [Zulu]"},
		"bulletins": {"Observatory bulletins, last 7 days", at("<t:%d:f> **[Daily Update](http://b/new)**, HVO\nBravo\n\n", hour), "**[Weekly Update](http://b/old)**, AVO\nCharlie" + strings.Repeat("é", 100),
			`"custom_id":"notice:","placeholder":"Read one in full"`, `"label":"` + time.Unix(unix-hour, 0).UTC().Format("Jan 2") + `, Daily Update, HVO","value":"new","description":"Bravo"`,
			`, Weekly Update, AVO","value":"old","description":"Charlie` + strings.Repeat("é", 93) + `","default"`},
		"bulletins days=1":    {"last 1 days", "Daily Update", "!Weekly Update"},
		"map":                 {"Monitored volcanoes, Hawaii", "**1.** 🟡 **Bravo**: [ADVISORY / YELLOW]", "**2.** 🔴 **Delta**", "!Charlie", "map.jpg"},
		"map region=Alaska":   {"Monitored volcanoes, Alaska", "**1.** 🟠 **Charlie**", "!Delta"},
		"nearby 5":            {"USGS has no located webcam within 100 km of Alpha."},
		"nearby 5 radius=200": {"Webcams within 200 km of Alpha", "**Cam [c3]**, 1", " km, last image <t:", "Seen from Cam [c3]", "!Cam [c1]"},
		"nearby 2":            {"Webcams within 100 km of Bravo", at("**[Cam (b1)](http://ashcam/now.jpg)**, 11 km, last image <t:%d:R>", 2*day), "!Seen from"},
		"follows": {
			"Alert level changes are posted in <#alerts>.\nThe digest is posted in <#digest> every day at 08:00 UTC.\n",
			"**Cam [c3]** is followed in <#here>, 30 minutes apart at least.", "!there", "!nope",
		},
		"threat": {
			"**Very High Threat**, with where they stand today\n🟠 Charlie\n🔴 Delta\nUnmonitored\n\n**High Threat**: 1 volcanoes\n",
			"**Low Threat**: 2 volcanoes\n**Very Low Threat**: 0 volcanoes",
		},
		"eruptions": {
			"🔴 Delta, WARNING / RED\nhttp://n/4\n" + at("Since <t:%d:R>.", hour), "🟠 Charlie, WATCH / ORANGE\nhttp://n/3\nLava flows.\nSeen from Cam [c1]", "!Bravo",
		},
		"history 3": {
			"Charlie over the last year", at("🟠 <t:%d:D> **[WATCH / ORANGE](http://vona/3b)**\nLava flows.\n\n🟡", 3*day),
			"\n" + strings.Repeat("é", 200) + "…\n", "2 notices for aviation in the last year, the 2 newest shown", "!Unrest", `"custom_id":"notice:3"`,
			`"label":"` + time.Unix(unix-3*day, 0).UTC().Format("Jan 2, 2006") + `, WATCH / ORANGE","value":"3b"`, `, ADVISORY / YELLOW","value":"3a"`,
		},
		"sun 2": {
			"The sun at Bravo", "☀️ It is day at Bravo.", at("Next sunrise: <t:%d:t>", -21*hour), at("Next sunset: <t:%d:t>", -7*hour),
			"Daylight: 10 h 00 min", "Civil twilight, seen from Cam [b1]",
		},
		"sun 3": {"I have nothing to show for Charlie here"},
	}
	for typed, want := range tests {
		fields := strings.Fields(typed)
		data := discordgo.ApplicationCommandInteractionData{Name: fields[0]}
		for _, field := range fields[1:] {
			option := &discordgo.ApplicationCommandInteractionDataOption{Name: "name", Type: discordgo.ApplicationCommandOptionString, Value: field}
			if name, value, ok := strings.Cut(field, "="); ok {
				option.Name, option.Value = name, value
				if n, err := strconv.ParseFloat(value, 64); err == nil {
					option.Type, option.Value = discordgo.ApplicationCommandOptionInteger, n
				}
			}
			data.Options = append(data.Options, option)
		}
		r, err := b.answer(ctx, nil, &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{Type: discordgo.InteractionApplicationCommand, GuildID: "server", Data: data}}, sorted)
		if err != nil {
			t.Errorf("%s: %v", typed, err)
		}
		check(t, typed, r, want...)
	}

	// The quiz shows the clear image among four volcanoes, or the one that shows
	// the most, without the edges the webcams print their name on.
	for answer, pictures := range map[string][]string{"4": {"dim", "foggy", "bright", "c1"}, "2": {"dim", "foggy", "bright", "dim"}} {
		quizzed := &snapshot{volcanoes: snap.volcanoes[:4], webcams: map[string][]ashcam.Webcam{}}
		for i, picture := range pictures {
			code := fmt.Sprint("quiz", answer, i)
			quizzed.webcams[snap.volcanoes[i].VNum] = []ashcam.Webcam{{
				Code: code, CurrentThumbImageURL: "http://ashcam/thumb-" + picture + ".jpg",
				NewestImage: ashcam.Image{URL: "http://ashcam/" + picture + ".jpg", Time: time.Now()},
			}}
		}
		b.rate(ctx, quizzed)
		r, err := b.quiz(ctx, quizzed)
		if err != nil {
			t.Fatal(err)
		}
		if shown, err := jpeg.Decode(r.files[0].Reader); err != nil || shown.Bounds() != image.Rect(0, 0, 160, 104) {
			t.Fatalf("got a quiz image that is not 160 by 104, error %v, want 8 of its 120 lines cut at the top and the bottom", err)
		}
		check(t, "quiz", r, "Which volcano is this?", "attachment://quiz.jpg", "quiz.jpg", `"custom_id":"quiz:`+answer+":")
		for _, v := range quizzed.volcanoes {
			check(t, "quiz", r, `"label":"`+v.Name+`"`, `"custom_id":"quiz:`+answer+":"+v.VNum+`"`)
		}
	}

	// A kept frame spares the quiz a download: the newest clear one of the
	// webcam is shown, or the one that shows the most, even with USGS down.
	framed := &snapshot{volcanoes: snap.volcanoes[:4], webcams: map[string][]ashcam.Webcam{}}
	for i, v := range framed.volcanoes {
		framed.webcams[v.VNum] = []ashcam.Webcam{{Code: fmt.Sprint("framed", i)}}
	}
	kinds := map[string][]byte{"broken": []byte("not a JPEG")}
	for _, kind := range []string{"clear", "foggy"} {
		kinds[kind], _ = b.client.Download(ctx, "http://ashcam/"+kind+".jpg")
	}
	offline := ashcam.NewClient(ashcam.WithHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("usgs is down")
	})}))
	for want, frames := range map[float64][]string{clarity.Clear: {"clear", "foggy", "broken"}, 3: {"foggy", "broken"}, 0: {"broken"}} {
		os.RemoveAll(filepath.Join(framesDir, "framed2"))
		for i, kind := range frames {
			dir := filepath.Join(framesDir, "framed2")
			os.MkdirAll(dir, 0o755)
			os.WriteFile(filepath.Join(dir, at("%d.jpg", int64(len(frames)-i)*hour)), kinds[kind], 0o600)
		}
		if picture, shows := clearest("framed2"); shows > 0 != (picture != nil) || want == clarity.Clear != (shows >= clarity.Clear) || want == 3 != (shows > 1 && shows < clarity.Clear) {
			t.Errorf("got %v for the frames %v, want around %v", shows, frames, want)
		}
		usgsClient := b.client
		b.client = offline
		r, err := b.quiz(ctx, framed)
		b.client = usgsClient
		if want == 0 {
			if err == nil {
				t.Error("got a quiz without a frame nor USGS")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if shown, err := jpeg.Decode(r.files[0].Reader); err != nil || shown.Bounds() != image.Rect(0, 0, 160, 104) {
			t.Errorf("got a quiz image that is not 160 by 104, error %v", err)
		}
		check(t, "quiz from a frame", r, "attachment://quiz.jpg", `"custom_id":"quiz:`+framed.volcanoes[2].VNum+":")
	}
	os.RemoveAll(filepath.Join(framesDir, "framed2"))

	// The 35 images of the last day of c3 are sampled down.
	if animation, err := timelapse(ctx, b.client, snap.webcams["3"][0]); err != nil {
		t.Error(err)
	} else {
		check(t, "timelapse of c3", reply{files: []*discordgo.File{{Name: "timelapse.gif", Reader: animation}}}, "timelapse.gif, 20 frames of (400,300)")
	}

	check(t, "digest", reply{embeds: []*discordgo.MessageEmbed{b.digest(sorted)}},
		"Volcano digest", "🔴 **Delta**", "**Notices in the last 24 hours**\n🟡 **Bravo**: [ADVISORY / YELLOW](http://vona/2)", "Seen from Cam [c1]", "http://ashcam/c1.jpg", "!vona/3")

	// Charlie changed color, Delta level only, Bravo nothing, and the others are new.
	old := &snapshot{volcanoes: []hans.Volcano{
		{VNum: "3", AlertLevel: "ADVISORY", ColorCode: "YELLOW"}, {VNum: "2", AlertLevel: "ADVISORY", ColorCode: "YELLOW"}, {VNum: "4", AlertLevel: "WATCH", ColorCode: "RED"},
	}}
	check(t, "alerts", reply{embeds: alertEmbeds(old, snap)},
		"🟠 Charlie is now WATCH / ORANGE\nhttp://n/3\nIt was ADVISORY / YELLOW.\nhttp://ashcam/c3.jpg", "🔴 Delta is now WARNING / RED\nhttp://n/4\nIt was WATCH / RED.", "!Bravo", "!Alpha")

	// The newest image of c1 is clear, c2 was last clear 16 hours ago, and c3
	// has nothing better than its newest image.
	embeds := webcamEmbeds(snap.webcams["3"], 0)
	b.brighten(snap, append(embeds, &discordgo.MessageEmbed{}))
	for _, e := range embeds {
		want := map[string]string{"Cam [c1]": at("http://ashcam/c1.jpg %d", hour), "Cam [c2]": at("http://ashcam/clear.jpg %d", 16*hour), "Cam [c3]": at("http://ashcam/c3.jpg %d", 1800)}[e.Title]
		taken, _ := time.Parse(time.RFC3339, e.Timestamp)
		if got := fmt.Sprint(e.Image.URL, " ", taken.Unix()); got != want {
			t.Errorf("%s: got image %s, want %s", e.Title, got, want)
		}
	}
	// Of the last day of c2, one image every two hours was rated: the ones that
	// take over from the clear one as it gets too old are kept.
	urls := func(code string) (kept []string) {
		for _, v := range b.sights[code].Best {
			kept = append(kept, strings.TrimPrefix(v.URL, "http://ashcam/"))
		}
		return kept
	}
	if got := urls("c2"); !slices.Equal(got, []string{"clear.jpg", "foggy.jpg", "bright.jpg", "c2.jpg"}) {
		t.Errorf("got %v kept of c2", got)
	}
	if shows := b.sights["c2"].Best; shows[0].Detail < clarity.Clear || shows[1].Detail <= 1 || shows[1].Detail >= clarity.Clear || shows[2].Detail != 1 || shows[3].Detail != 0 {
		t.Errorf("got %+v as what the images of c2 show", shows)
	}
	if shows := b.sights["c1"].Best; len(shows) != 1 || shows[0].Detail != clarity.Clear {
		t.Errorf("got %+v as what c1 shows, want clarity.Clear and no more", shows)
	}
	c1, c2 := snap.webcams["3"][1], snap.webcams["3"][2]
	if img, shows := b.daylight(snap.webcams["3"][0]); img.URL != "http://ashcam/c3.jpg" || shows != 0 {
		t.Errorf("got %s %v for a webcam without a bright image", img.URL, shows)
	}
	if img, shows := b.daylight(ashcam.Webcam{Code: "new", NewestImage: ashcam.Image{URL: "newest"}}); img.URL != "newest" || shows != 0 {
		t.Errorf("got %s %v for a webcam never rated", img.URL, shows)
	}

	// The medium version of a lit image is kept as a frame, and what was seen is
	// saved for the next run.
	frame := filepath.Join(framesDir, "c1", at("%d.jpg", hour))
	if names, _ := filepath.Glob(filepath.Join(framesDir, "*", "*")); !slices.Equal(names, []string{frame}) {
		t.Errorf("got the frames %v, want %s", names, frame)
	}
	var saved map[string]sight
	if data, _ := os.ReadFile(sightsFile); json.Unmarshal(data, &saved) != nil || len(saved) != len(b.sights) || saved["c2"].Best[0].URL != "http://ashcam/clear.jpg" ||
		saved["c2"].Newest != "http://ashcam/c2.jpg" || !saved["c1"].Framed.Equal(c1.NewestImage.Time) {
		t.Errorf("got %+v saved, want what the bot holds", saved)
	}

	// A webcam is only looked at again for a new image, which is then all that
	// is downloaded: USGS is down for the rest.
	usgsUp := httpClient.Transport
	var asking sync.Mutex
	var asked []string
	httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		asking.Lock()
		asked = append(asked, r.URL.Path)
		asking.Unlock()
		if !strings.Contains(r.URL.Path, "thumb-") {
			return nil, errors.New("usgs is down")
		}
		return usgsUp.RoundTrip(r)
	})
	b.rate(ctx, snap)
	if len(asked) != 0 {
		t.Errorf("asked USGS for %v without a new image", asked)
	}
	next := *snap
	next.webcams = map[string][]ashcam.Webcam{"3": slices.Clone(snap.webcams["3"])}
	for i, name := range []string{"foggy", "clear"} {
		// c1 was framed an hour ago, and its frames are 72 minutes apart.
		w := &next.webcams["3"][i+1]
		w.NewestImage = ashcam.Image{URL: "http://ashcam/" + name + "-new.jpg", Time: time.Now().Add(time.Duration(i) * 13 * time.Minute)}
		w.CurrentThumbImageURL = "http://ashcam/thumb-" + name + ".jpg"
	}
	b.rate(ctx, &next)
	slices.Sort(asked)
	if asked = slices.Compact(asked); !slices.Equal(asked, []string{"/medium-c2.jpg", "/thumb-clear.jpg", "/thumb-foggy.jpg"}) {
		t.Errorf("asked USGS for %v, want the thumbnails of the new images and a frame of c2", asked)
	}
	httpClient.Transport = usgsUp
	// An image USGS fails once is rated on the second try, one it fails twice
	// is left for the next time. The client asks three times by itself.
	for fails, rated := range map[int]bool{3: true, 6: false} {
		left := fails
		httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if left--; left >= 0 {
				return nil, errors.New("usgs hangs")
			}
			return usgsUp.RoundTrip(r)
		})
		code := fmt.Sprint("hangs", fails)
		b.rate(ctx, &snapshot{webcams: map[string][]ashcam.Webcam{"9": {{Code: code, CurrentThumbImageURL: "http://ashcam/thumb-clear.jpg", NewestImage: ashcam.Image{URL: "now", Time: time.Now()}}}}})
		if _, ok := b.sights[code]; ok != rated {
			t.Errorf("got a webcam rated %v after %d requests failed, want %v", ok, fails, rated)
		}
	}
	httpClient.Transport = usgsUp
	// A webcam whose last day can't be listed is left for the next time.
	b.rate(ctx, &snapshot{webcams: map[string][]ashcam.Webcam{"9": {{Code: "unlisted", CurrentThumbImageURL: "http://ashcam/thumb-foggy.jpg", NewestImage: ashcam.Image{URL: "now", Time: time.Now()}}}}})
	if seen, ok := b.sights["unlisted"]; ok {
		t.Errorf("got %+v kept of a webcam whose last day could not be listed", seen)
	}
	// Fog does not replace a clear image, a clear image replaces everything.
	if got := urls("c1"); !slices.Equal(got, []string{"c1.jpg", "foggy-new.jpg"}) {
		t.Errorf("got %v kept of c1", got)
	}
	if got := urls("c2"); !slices.Equal(got, []string{"clear-new.jpg"}) {
		t.Errorf("got %v kept of c2", got)
	}
	if b.sights["c1"].Framed != c1.NewestImage.Time || !b.sights["c2"].Framed.IsZero() {
		t.Errorf("got %+v, want no new frame: one too soon, one that failed", b.sights)
	}
	// Where the sun is known, the frames are spread over the daylight: 30
	// minutes apart for 10 hours of it.
	sunny := ashcam.Webcam{
		Code: "sunny", CurrentThumbImageURL: "http://ashcam/thumb-clear.jpg", CurrentMediumImageURL: "http://ashcam/medium-c1.jpg",
		NewestImage: ashcam.Image{URL: "now", Time: time.Now()}, Sun: ashcam.Sun{Sunrise: time.Now().Add(-3 * time.Hour), Sunset: time.Now().Add(7 * time.Hour)},
	}
	for ago, framed := range map[time.Duration]bool{29 * time.Minute: false, 31 * time.Minute: true} {
		b.sights["sunny"] = sight{Framed: time.Now().Add(-ago)}
		b.rate(ctx, &snapshot{webcams: map[string][]ashcam.Webcam{"9": {sunny}}})
		if got := b.sights["sunny"].Framed.Equal(sunny.NewestImage.Time); got != framed {
			t.Errorf("got a frame kept %v, %v after the last one", got, ago)
		}
	}
	// The best image of the last day gives way as it gets older than a day.
	seen := sight{Best: []rated{{URL: "old", Taken: time.Now().Add(-25 * time.Hour), Detail: 30}, {URL: "recent", Taken: time.Now().Add(-time.Hour), Detail: 4}}}
	b.sights["c2"] = seen
	if img, shows := b.daylight(c2); img.URL != "recent" || shows != 4 {
		t.Errorf("got %s %v, want the best image of the last day", img.URL, shows)
	}
	seen.add(rated{URL: "black", Taken: time.Now()})
	if len(seen.Best) != 2 || seen.Best[0].URL != "recent" || seen.Best[1].URL != "black" {
		t.Errorf("got %+v, want the image older than a day dropped", seen.Best)
	}
	seen.add(rated{URL: "busy", Taken: time.Now(), Detail: 40})
	seen.add(rated{URL: "busier", Taken: time.Now(), Detail: 90})
	seen.add(rated{URL: "plain", Taken: time.Now(), Detail: clarity.Clear})
	if len(seen.Best) != 1 || seen.Best[0].URL != "plain" {
		t.Errorf("got %+v, want the newest of the clear images", seen.Best)
	}

	// With twelve frames of the last day, a timelapse asks USGS for nothing. The
	// frames older than a day are removed, and the one c1 had is of another size.
	var jpg bytes.Buffer
	jpeg.Encode(&jpg, image.NewRGBA(image.Rect(0, 0, 80, 60)), nil)
	for i := range 14 {
		os.WriteFile(filepath.Join(framesDir, "c1", at("%d.jpg", int64(i)*2*hour+60)), jpg.Bytes(), 0o600)
	}
	down := ashcam.NewClient(ashcam.WithHTTPClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("usgs is down")
	})}))
	if animation, err := timelapse(ctx, down, c1); err != nil {
		t.Error(err)
	} else {
		check(t, "timelapse from the frames", reply{files: []*discordgo.File{{Name: "timelapse.gif", Reader: animation}}}, "timelapse.gif, 12 frames of (80,60)")
	}
	if names, _ := filepath.Glob(filepath.Join(framesDir, "c1", "*")); len(names) != 13 {
		t.Errorf("got %d frames left, want the 13 of the last day", len(names))
	}

	// One frame a day is kept for a month: the first clear one of the day
	// stays, anything less gives way to what shows more.
	lit, _ := b.client.Download(ctx, "http://ashcam/clear.jpg")
	foggy, _ := b.client.Download(ctx, "http://ashcam/foggy.jpg")
	days := func(code string) (sizes []int) {
		names, _ := filepath.Glob(filepath.Join(daysDir, code, "*"))
		for _, name := range names {
			data, _ := os.ReadFile(name)
			sizes = append(sizes, len(data))
		}
		return sizes
	}
	if names, _ := filepath.Glob(filepath.Join(daysDir, "c1", "*")); len(names) == 0 {
		t.Error("got no frame of the day for c1, which was rated")
	}
	noon := time.Unix(unix/day*day+12*hour, 0)
	for step, test := range []struct {
		at    time.Time
		frame []byte
		shows float64
		want  []int
	}{
		{noon, []byte("broken"), 0, []int{6}},
		{noon.Add(time.Minute), foggy, 3, []int{len(foggy)}},
		{noon.Add(2 * time.Minute), foggy[:len(foggy)-1], 3, []int{len(foggy)}},
		{noon.Add(3 * time.Minute), lit, 40, []int{len(lit)}},
		{noon.Add(4 * time.Minute), lit[:len(lit)-1], 50, []int{len(lit)}},
		{noon.Add(-12 * time.Hour), foggy, 3, []int{len(lit)}},
		{noon.Add(-12*time.Hour - time.Second), foggy, 3, []int{len(foggy), len(lit)}},
		{noon.Add(12*time.Hour - time.Second), foggy, 3, []int{len(foggy), len(lit)}},
		{noon.Add(-29 * 24 * time.Hour), lit, 40, []int{len(lit), len(foggy), len(lit)}},
		// One older than a month is removed the next time.
		{noon.Add(-31 * 24 * time.Hour), lit[:len(lit)-1], 40, []int{len(lit) - 1, len(lit), len(foggy), len(lit)}},
		{noon.Add(24 * time.Hour), foggy, 3, []int{len(lit), len(foggy), len(lit), len(foggy)}},
	} {
		if err := keepDay("daily", test.at, test.frame, test.shows); err != nil || !slices.Equal(days("daily"), test.want) {
			t.Errorf("step %d: got frames of %v bytes, error %v, want %v", step, days("daily"), err, test.want)
		}
	}
	// /month is built from them once most of the month is there, and USGS is
	// asked for the missing days once a day at most.
	for i := range 23 {
		keepDay("monthly", noon.Add(-time.Duration(i)*24*time.Hour), jpg.Bytes(), 0)
	}
	monthly := ashcam.Webcam{Code: "monthly", FirstImage: time.Now().Add(-40 * 24 * time.Hour)}
	if _, err := monthlapse(ctx, down, monthly); err != nil {
		t.Errorf("got %v for a month with frames and USGS down", err)
	}
	if at, ok := backfilled.Load("monthly"); !ok || time.Since(at.(time.Time)) > time.Minute {
		t.Error("got no trace of USGS asked for the missing days")
	}
	if animation, err := monthlapse(ctx, nil, monthly); err != nil {
		t.Errorf("got %v for a month that was just asked for", err)
	} else {
		check(t, "month from the frames", reply{files: []*discordgo.File{{Name: "month.gif", Reader: animation}}}, "month.gif, 23 frames of (80,60)")
	}
	backfilled.Store("monthly", time.Now().Add(-25*time.Hour))
	if _, err := monthlapse(ctx, down, monthly); err != nil {
		t.Errorf("got %v a day later with USGS down", err)
	}
	if at, _ := backfilled.Load("monthly"); time.Since(at.(time.Time)) > time.Minute {
		t.Error("got USGS not asked again a day later")
	}
	for i := range 2 {
		keepDay("monthly", noon.Add(-time.Duration(23+i)*24*time.Hour), jpg.Bytes(), 0)
	}
	backfilled.Delete("monthly")
	if _, err := monthlapse(ctx, nil, monthly); err != nil {
		t.Errorf("got %v for 25 days of frames", err)
	}
	// Only the days without a frame are asked for: five of the ten here.
	for i := range 5 {
		keepDay("partial", noon.Add(-time.Duration(i)*24*time.Hour), jpg.Bytes(), 0)
	}
	usgsUp, listed := httpClient.Transport, atomic.Int32{}
	httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		listed.Add(1)
		return usgsUp.RoundTrip(r)
	})
	monthlapse(ctx, b.client, ashcam.Webcam{Code: "partial", FirstImage: time.Now().Add(-9*24*time.Hour - time.Hour)})
	httpClient.Transport = usgsUp
	if got := listed.Load(); got != 5 {
		t.Errorf("asked USGS %d times for a webcam with 5 of its 10 days kept, want 5", got)
	}
	if _, err := monthlapse(ctx, down, ashcam.Webcam{Code: "empty"}); err == nil {
		t.Error("got a month of a webcam without an image")
	}

	// What ended a context comes back in the error.
	ended, end := context.WithCancelCause(ctx)
	end(errors.New("ended for the test"))
	if _, err := b.load(ended, nil); !strings.Contains(fmt.Sprint(err), "ended for the test") {
		t.Errorf("got %v from a load with an ended context, want its cause", err)
	}
	if _, err := b.answer(ended, nil, typed(discordgo.InteractionApplicationCommand, "notice", "3"), snap); !strings.Contains(fmt.Sprint(err), "ended for the test") {
		t.Errorf("got %v from a command with an ended context, want its cause", err)
	}

	// The facts about the volcanoes are only asked for once.
	delete(snap.infos, "9")
	if again, err := b.load(ctx, snap); err != nil || len(again.infos) != 5 || len(again.notices) != 3 || again.notices[0].URL != "http://vona/2" {
		t.Errorf("got %v on a reload, want the infos of the snapshot before and the notices newest first", err)
	}

	// Black frames are left out of a GIF that has two others, which are here of another size.
	for want, urls := range map[int][]string{2: {"day", "bright", "clear"}, 1: {"day", "bright"}} {
		var images []ashcam.Image
		for _, name := range urls {
			images = append(images, ashcam.Image{URL: "http://ashcam/" + name + ".jpg"})
		}
		animation, err := animate(fetch(ctx, b.client, images), 10)
		if err != nil {
			t.Fatal(err)
		}
		if decoded, _ := gif.DecodeAll(animation); len(decoded.Image) != want {
			t.Errorf("got %d frames out of %v, want %d", len(decoded.Image), urls, want)
		}
	}

	// What Discord sends goes through handle: a command is acknowledged, then answered.
	d := &discord{}
	s := d.session()
	b.current.Store(sorted)
	// Discord sends the type of an answer as a number: 4 is a message, 5 an
	// acknowledged command, 6 an acknowledged click, 7 an updated message, 8 suggestions.
	b.handle(ctx, s, typed(discordgo.InteractionApplicationCommandAutocomplete, "volcano", "L"))
	d.wants(t, "suggestions", `id: |"type":8|"name":"Zulu","value":"1"|"name":"Charlie","value":"3"|"name":"Delta"|"name":"Alpha"|!Bravo`)
	b.handle(ctx, s, typed(discordgo.InteractionApplicationCommandAutocomplete, "webcam", "L"))
	d.wants(t, "suggestions of what a command can show", `id: |"name":"Charlie","value":"3"|!Zulu|!Delta`)
	b.handle(ctx, s, typed(discordgo.InteractionApplicationCommand, "volcano", "3"))
	d.wants(t, "a command", `app: |"title":"Charlie"|http://ashcam/c1.jpg`, `id: {"type":5}`)
	// The volcanoes come from the latest snapshot.
	b.handle(ctx, s, typed(discordgo.InteractionApplicationCommand, "status", ""))
	d.wants(t, "a command without a volcano", `app: |Elevated volcanoes`, `id: {"type":5}`)

	usgsClient := b.client
	b.client = down
	b.handle(ctx, s, typed(discordgo.InteractionApplicationCommand, "activity", ""))
	d.wants(t, "a command USGS fails", `app: |USGS is not answering right now`, `id: {"type":5}`)
	b.client = usgsClient

	b.handle(ctx, s, clicked("webcam", "c2"))
	d.wants(t, "a webcam picked", `app: |"title":"Cam [c2]"|"value":"c2","description":"","default":true`, `id: {"type":6}`)
	b.handle(ctx, s, clicked("webcam", "gone"))
	d.wants(t, "a webcam that is gone picked")

	b.handle(ctx, s, clicked("notice:3", "old"))
	d.wants(t, "a notice picked for a volcano", `app: |"title":"Charlie"|https://volcanoes.usgs.gov/hans-public/notice/old|**Charlie**\n\nLava.|"color":15844367|1970-01-02|AVO Weekly|!Quiet`, `id: {"type":5}`)
	b.handle(ctx, s, clicked("notice:", "old"))
	d.wants(t, "a bulletin picked", `app: |"title":"AVO Weekly"|**Other**\n\nQuiet.\n\n**Charlie**\n\nLava.|"color":15105570`, `id: {"type":5}`)
	b.handle(ctx, s, clicked("notice:", "empty"))
	d.wants(t, "a bulletin without a section", `app: |"title":"HVO Statement"|no section about a volcano, follow the link`, `id: {"type":5}`)
	b.handle(ctx, s, clicked("notice:3", "gone"))
	d.wants(t, "a notice USGS does not have", `app: |USGS is not answering right now|!embeds":[{`, `id: {"type":5}`)

	b.handle(ctx, s, clicked("quiz:3:3"))
	d.wants(t, "a right quiz answer", `id: |"type":7|It was Charlie|http://v/3|got it right|attachment://quiz.jpg|"components":[]`)
	if got := b.scores["server"]["ann"]; got != (score{3, 6}) {
		t.Errorf("got %+v as the score of ann, want one right more than 2 out of 5", got)
	}
	b.handle(ctx, s, clicked("quiz:3:2"))
	d.wants(t, "a wrong quiz answer", `id: |"type":7|It was Charlie|said Bravo.`)
	if got := b.scores["server"]["ann"]; got != (score{3, 7}) {
		t.Errorf("got %+v as the score of ann, want one wrong more", got)
	}
	var scores map[string]map[string]score
	if data, _ := os.ReadFile(scoresFile); json.Unmarshal(data, &scores) != nil || scores["server"]["ann"] != (score{3, 7}) {
		t.Errorf("got %v saved, want the new score of ann", scores)
	}
	if left, _ := filepath.Glob("*.tmp"); len(left) != 0 {
		t.Errorf("got %v left behind by the saves", left)
	}
	// In a direct message there is a user and no server to keep a score for.
	direct := clicked("quiz:3:3")
	direct.GuildID, direct.Member, direct.User = "", nil, &discordgo.User{ID: "zed"}
	b.handle(ctx, s, direct)
	d.wants(t, "a quiz answer in a direct message", `id: |got it right`)
	if len(b.scores) != 2 || len(b.scores["server"]) != 4 {
		t.Errorf("got scores %v, want none kept for a direct message", b.scores)
	}

	// An answer Discord refuses is told to the user, here for a link with a space.
	spaced := *snap
	spaced.infos = maps.Clone(snap.infos)
	charlie := spaced.infos["3"]
	charlie.URL = "http://v/3 spaced"
	spaced.infos["3"] = charlie
	b.current.Store(&spaced)
	b.handle(ctx, s, typed(discordgo.InteractionApplicationCommand, "volcano", "3"))
	d.wants(t, "a command with an answer Discord refuses", `app: {"content":"Something went wrong on my side`, `id: {"type":5}`)
	b.handle(ctx, s, clicked("quiz:3:3"))
	d.wants(t, "a quiz answer Discord refuses", `id: |"type":4|Something went wrong on my side|"flags":64`)
	b.current.Store(snap)

	drawn, _, err := volcanoMap(ctx, b.client, snap, "Hawaii")
	if err != nil {
		t.Fatal(err)
	}
	// The map of a region is only asked for once.
	if _, _, err := volcanoMap(ctx, down, snap, "Hawaii"); err != nil {
		t.Errorf("got %v for a map already drawn with USGS down", err)
	}
	if _, _, err := volcanoMap(ctx, down, snap, "The West"); err == nil {
		t.Error("got a map never drawn with USGS down")
	}
	decoded, _ := jpeg.Decode(drawn)
	// The dot of Delta, the box of its number, the dot of Zulu, and nothing.
	for at, want := range map[image.Point][3]int{{1, 1}: {231, 76, 60}, {22, 7}: {255, 255, 255}, {500, 1}: {46, 204, 113}, {300, 300}: {}} {
		r, g, b, _ := decoded.At(at.X, at.Y).RGBA()
		for i, got := range [3]int{int(r >> 8), int(g >> 8), int(b >> 8)} {
			if got < want[i]-60 || got > want[i]+60 {
				t.Errorf("got color %d %d %d at %s on the map, want %v", r>>8, g>>8, b>>8, at, want)
			}
		}
	}
}

// discord stands in for Discord: it keeps what is posted in each channel, or
// answered to an interaction or its application, as "channel: message". Like
// the real one it refuses a link with a space, and it refuses the channel "nope".
var spacedLink = regexp.MustCompile(`"url":"[^"]* `)

type discord struct {
	mu     sync.Mutex
	posted []string
}

func (d *discord) session() *discordgo.Session {
	s, _ := discordgo.New("Bot token")
	s.Client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		// The path is /api/v9/channels/<channel>/messages.
		channel := strings.Split(r.URL.Path, "/")[4]
		res := &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: r}
		if channel == "nope" || spacedLink.Match(body) {
			res.StatusCode = http.StatusBadRequest
			return res, nil
		}
		d.mu.Lock()
		d.posted = append(d.posted, channel+": "+string(body))
		d.mu.Unlock()
		return res, nil
	})}
	return s
}

// wants checks what was posted since the last call: one message per text,
// holding each of its parts, and none of those that start with a "!".
func (d *discord) wants(t *testing.T, when string, texts ...string) {
	t.Helper()
	d.mu.Lock()
	posted := d.posted
	d.posted = nil
	d.mu.Unlock()
	if len(posted) != len(texts) {
		t.Errorf("%s: got %d messages, want %d: %v", when, len(posted), len(texts), posted)
		return
	}
	slices.Sort(posted)
	for i, text := range texts {
		for _, part := range strings.Split(text, "|") {
			if absent, ok := strings.CutPrefix(part, "!"); ok == strings.Contains(posted[i], absent) {
				t.Errorf("%s: got %s, want %q", when, posted[i], part)
			}
		}
	}
}

// The loops run on a fake clock, which starts on 2000-01-01 at midnight UTC.
func TestLoops(t *testing.T) {
	// start gives a bot that loaded the volcanoes, and a Discord to post in.
	start := func(t *testing.T) (*bot, *discord, *snapshot) {
		t.Chdir(t.TempDir())
		b := &bot{
			logger: zap.NewNop(), client: usgs(t, time.Now().Unix()), hans: notices,
			alertChannels: map[string]string{}, digests: map[string]digest{}, follows: map[string]follow{},
			stops: map[string]context.CancelCauseFunc{}, sights: map[string]sight{},
		}
		snap, err := b.load(t.Context(), nil)
		if err != nil {
			t.Fatal(err)
		}
		b.rate(t.Context(), snap)
		b.current.Store(b.sorted(snap))
		return b, &discord{}, snap
	}
	loops := map[string]func(*testing.T){
		"follow": func(t *testing.T) {
			b, d, snap := start(t)
			s := d.session()
			here := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{GuildID: "server", ChannelID: "here"}}
			c1 := slices.IndexFunc(snap.catalog, func(w ashcam.Webcam) bool { return w.Code == "c1" })
			// publish gives c1 a new image that shows that much, as a reload of the
			// volcanoes does, then rates it.
			publish := func(id int, name string, shows float64) {
				next := *snap
				next.catalog = slices.Clone(snap.catalog)
				next.catalog[c1].NewestImage = ashcam.Image{ID: id, URL: "http://ashcam/" + name + ".jpg"}
				b.current.Store(&next)
				time.Sleep(80 * time.Second)
				d.wants(t, "with an image not rated yet")
				b.mu.Lock()
				b.sights["c1"] = sight{Newest: next.catalog[c1].NewestImage.URL, Best: []rated{{Detail: shows}}}
				b.mu.Unlock()
			}

			if got := b.setFollow(t.Context(), s, &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{}}, &snap.catalog[c1], 30); got != "Following only works in a server." {
				t.Errorf("got %q for a follow outside a server", got)
			}
			nope := &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{GuildID: "server", ChannelID: "nope"}}
			if got := b.setFollow(t.Context(), s, nope, &snap.catalog[c1], 30); !strings.Contains(got, "I can't post in this channel") || len(b.follows)+len(b.stops) != 0 {
				t.Errorf("got %q and %v for a follow where the bot can't post", got, b.follows)
			}
			if got := b.setFollow(t.Context(), s, here, &snap.catalog[c1], 30); !strings.Contains(got, "Following **Cam [c1]** here") || !strings.Contains(got, "30 minutes apart") {
				t.Errorf("got %q for a follow", got)
			}
			d.wants(t, "following", "here: |Cam [c1]|http://ashcam/c1.jpg")
			if b.follows["here"] != (follow{Guild: "server", Webcam: "c1", Name: "Cam [c1]", Minutes: 30}) {
				t.Errorf("got %+v as what is followed", b.follows)
			}
			var saved map[string]follow
			if data, _ := os.ReadFile(followsFile); json.Unmarshal(data, &saved) != nil || saved["here"] != b.follows["here"] {
				t.Errorf("got %v saved, want the follow", saved)
			}

			time.Sleep(90 * time.Second)
			d.wants(t, "without a new image")
			publish(2, "clear", clarity.Clear)
			time.Sleep(time.Minute)
			d.wants(t, "with a new image", "here: |Cam [c1]|http://ashcam/clear.jpg")
			publish(3, "foggy", 3)
			time.Sleep(10 * time.Minute)
			d.wants(t, "with a new image too soon")
			time.Sleep(25 * time.Minute)
			d.wants(t, "30 minutes after the last one", "here: |http://ashcam/foggy.jpg")
			publish(4, "dim", 0)
			time.Sleep(40 * time.Minute)
			d.wants(t, "with a black image")

			// Following another webcam here replaces this one.
			if got := b.setFollow(t.Context(), s, here, &snap.catalog[c1+1], 5); !strings.Contains(got, "Following **Cam [c2]** here") || len(b.stops) != 1 || b.follows["here"].Webcam != "c2" {
				t.Errorf("got %q and %+v for another follow", got, b.follows)
			}
			d.wants(t, "following another", "here: |Cam [c2]")
			publish(5, "clear", clarity.Clear)
			time.Sleep(40 * time.Minute)
			d.wants(t, "with a new image of the webcam followed before")

			if got := b.setFollow(t.Context(), s, here, nil, 0); got != "No webcam is followed in this channel anymore." || len(b.follows)+len(b.stops) != 0 {
				t.Errorf("got %q and %v for a follow stopped", got, b.follows)
			}
			if data, _ := os.ReadFile(followsFile); string(data) != "{}" {
				t.Errorf("got %s saved, want no follow", data)
			}
		},
		"digest": func(t *testing.T) {
			b, d, _ := start(t)
			b.digests = map[string]digest{
				"server": {Channel: "digest", Hour: 1}, "refused": {Channel: "nope", Hour: 1},
				"later": {Channel: "later", Hour: 3}, "done": {Channel: "done", Hour: 1, Day: "2000-01-01"},
			}
			go b.postDigests(t.Context(), d.session())

			time.Sleep(59*time.Minute + 30*time.Second)
			d.wants(t, "before the hour")
			time.Sleep(time.Minute)
			d.wants(t, "at the hour", "digest: |Volcano digest|Seen from Cam [c1]")
			b.mu.Lock()
			if b.digests["server"].Day != "2000-01-01" || b.digests["refused"].Day != "2000-01-01" || b.digests["later"].Day != "" {
				t.Errorf("got %+v, want the day of the digests posted", b.digests)
			}
			var saved map[string]digest
			if data, _ := os.ReadFile(digestsFile); json.Unmarshal(data, &saved) != nil || !maps.Equal(saved, b.digests) {
				t.Errorf("got %v saved, want %v", saved, b.digests)
			}
			b.mu.Unlock()
			time.Sleep(time.Hour)
			d.wants(t, "later in the hour, and in the next")
			time.Sleep(time.Hour)
			d.wants(t, "at another hour", "later: |Volcano digest")
			time.Sleep(22 * time.Hour)
			d.wants(t, "the next day", "digest: |Volcano digest", "done: |Volcano digest")
		},
		"alerts": func(t *testing.T) {
			b, d, snap := start(t)
			b.alertChannels = map[string]string{"server": "alerts", "other": "nope"}
			var down atomic.Bool
			up := httpClient.Transport
			httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if down.Load() {
					return nil, errors.New("usgs is down")
				}
				return up.RoundTrip(r)
			})
			// Charlie changed color, Delta level only, Bravo nothing, and the others are new.
			b.current.Store(&snapshot{infos: snap.infos, volcanoes: []hans.Volcano{
				{VNum: "3", AlertLevel: "ADVISORY", ColorCode: "YELLOW"}, snap.volcanoes[1], {VNum: "4", AlertLevel: "WATCH", ColorCode: "RED"},
			}})
			go b.watch(t.Context(), d.session())

			time.Sleep(4 * time.Minute)
			d.wants(t, "before a reload")
			if len(b.current.Load().volcanoes) != 3 {
				t.Error("reloaded before 5 minutes")
			}
			time.Sleep(2 * time.Minute)
			// The clearest webcam of Charlie is c1.
			d.wants(t, "after a reload",
				`alerts: |Charlie is now WATCH / ORANGE|http://n/3|It was ADVISORY / YELLOW.|http://ashcam/c1.jpg`, `alerts: |Delta is now WARNING / RED|It was WATCH / RED.`)
			if len(b.current.Load().volcanoes) != 5 {
				t.Error("the reload was not kept")
			}
			time.Sleep(10 * time.Minute)
			d.wants(t, "after reloads without a change")

			// A reload that fails keeps what the bot knows.
			down.Store(true)
			b.current.Store(&snapshot{})
			time.Sleep(5 * time.Minute)
			d.wants(t, "after a reload that failed")
			if len(b.current.Load().volcanoes) != 0 {
				t.Error("a failed reload replaced the volcanoes")
			}
		},
	}
	for name, loop := range loops {
		t.Run(name, func(t *testing.T) { synctest.Test(t, loop) })
	}
}

func TestPipelines(t *testing.T) {
	asked := 0
	numbers := func(yield func(int) bool) {
		for n := 1; ; n++ {
			if asked++; !yield(n) {
				return
			}
		}
	}
	even := filter(numbers, func(n int) bool { return n%2 == 0 })
	got := slices.Collect(take(apply(even, strconv.Itoa), 3))
	if want := []string{"2", "4", "6"}; !slices.Equal(got, want) || asked != 6 {
		t.Errorf("got %v after asking for %d numbers, want %v after 6", got, asked, want)
	}
	if got := slices.Collect(take(slices.Values([]int{1, 2}), 3)); !slices.Equal(got, []int{1, 2}) {
		t.Errorf("got %v, want the two values there are", got)
	}
}
