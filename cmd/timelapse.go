package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/color/palette"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/wazazaby/ashcam-go"
	"github.com/wazazaby/ashcam-go/clarity"
	"golang.org/x/image/draw"
	"golang.org/x/image/font"
	"golang.org/x/image/font/inconsolata"
	"golang.org/x/image/math/fixed"
	"golang.org/x/sync/errgroup"
)

// taken tells when the image of a frame was taken, which its file is named after.
func taken(name string) time.Time {
	unix, _ := strconv.ParseInt(strings.TrimSuffix(filepath.Base(name), ".jpg"), 10, 64)
	return time.Unix(unix, 0)
}

// kept lists the frames of a webcam in a folder, oldest first, and removes the
// ones older than age.
func kept(dir, code string, age time.Duration) []string {
	names, _ := filepath.Glob(filepath.Join(dir, code, "*.jpg"))
	slices.Sort(names)
	return slices.DeleteFunc(names, func(name string) bool {
		if time.Since(taken(name)) <= age {
			return false
		}
		os.Remove(name)
		return true
	})
}

// month is how long [daysDir] keeps a frame.
const month = 30 * 24 * time.Hour

// keepDay keeps a frame as the one of its day, for [monthlapse], unless the
// one it has shows as much: the first clear frame of a day stays.
func keepDay(code string, at time.Time, frame []byte, shows float64) error {
	day := func(t time.Time) int64 { return t.Unix() / (24 * 60 * 60) }
	for _, name := range kept(daysDir, code, month) {
		if day(taken(name)) != day(at) {
			continue
		}
		data, _ := os.ReadFile(name)
		if old, err := jpeg.Decode(bytes.NewReader(data)); err == nil && clarity.Detail(old) >= min(shows, clarity.Clear) {
			return nil
		}
		os.Remove(name)
	}
	dir := filepath.Join(daysDir, code)
	os.MkdirAll(dir, 0o755)
	return os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.jpg", at.Unix())), frame, 0o600)
}

// clearest returns the kept frame of a webcam that shows the most, the newest
// of the clear ones when there are, and its [clarity.Detail].
func clearest(code string) (image.Image, float64) {
	var best image.Image
	var shows float64
	for _, name := range slices.Backward(kept(framesDir, code, 24*time.Hour)) {
		data, _ := os.ReadFile(name)
		picture, err := jpeg.Decode(bytes.NewReader(data))
		if err != nil {
			continue
		}
		if detail := clarity.Detail(picture); detail > shows {
			best, shows = picture, detail
		}
		if shows >= clarity.Clear {
			break
		}
	}
	return best, shows
}

// timelapse animates the last 24 hours of a webcam: from the frames [bot.rate]
// kept when it has six of them, from USGS otherwise.
func timelapse(ctx context.Context, client *ashcam.Client, w ashcam.Webcam) (*bytes.Buffer, error) {
	if names := kept(framesDir, w.Code, 24*time.Hour); len(names) >= 6 {
		pictures := make([][]byte, len(names))
		for i, name := range names {
			pictures[i], _ = os.ReadFile(name)
		}
		return animate(pictures, 25)
	}

	images, err := client.Images(ctx, w.Code, ashcam.ImageQuery{Since: time.Now().Add(-24 * time.Hour), OldestFirst: true})
	if err != nil {
		return nil, fmt.Errorf("unable to get images, err: %w", err)
	}

	// Night images are mostly black, they are only used when there is nothing else.
	day := slices.Collect(filter(slices.Values(images), func(i ashcam.Image) bool { return i.TimeOfDay != ashcam.Night }))
	if len(day) >= 2 {
		images = day
	}
	const maxFrames = 20
	if len(images) > maxFrames {
		sampled := make([]ashcam.Image, maxFrames)
		for i := range sampled {
			sampled[i] = images[i*(len(images)-1)/(maxFrames-1)]
		}
		images = sampled
	}

	return animate(fetch(ctx, client, images), 25)
}

// backfilled tells when [monthlapse] last asked USGS for the days of a webcam.
var backfilled sync.Map

// monthlapse builds a GIF of the last 30 days of a webcam, one image a day.
// They are the frames [bot.rate] keeps, and for the days it was not there one
// image taken around the middle of the day, which USGS is asked for once a day
// at most: it keeps its images about that long, and takes sixty requests.
func monthlapse(ctx context.Context, client *ashcam.Client, w ashcam.Webcam) (*bytes.Buffer, error) {
	const days = 30
	names := kept(daysDir, w.Code, month)
	if at, ok := backfilled.Load(w.Code); len(names) < days-5 && (!ok || time.Since(at.(time.Time)) >= 24*time.Hour) {
		midday := w.Sun.Sunrise.Add(w.Sun.Daylight() / 2)
		if w.Sun.Sunrise.IsZero() {
			midday = time.Now()
		}
		for midday.After(time.Now()) {
			midday = midday.Add(-24 * time.Hour)
		}
		have := map[int64]bool{}
		for _, name := range names {
			have[taken(name).Unix()/(24*60*60)] = true
		}
		picked := make([]ashcam.Image, days)
		var g errgroup.Group
		g.SetLimit(8)
		for i := range days {
			at := midday.AddDate(0, 0, i+1-days)
			// An empty range still takes the API two seconds to answer.
			if at.Before(w.FirstImage) || have[at.Unix()/(24*60*60)] {
				continue
			}
			g.Go(func() error {
				images, err := client.Images(ctx, w.Code, ashcam.ImageQuery{Since: at.Add(-3 * time.Hour), Until: at.Add(time.Hour), Limit: 1})
				if err == nil && len(images) > 0 {
					picked[i] = images[0]
				}
				return nil
			})
		}
		g.Wait()
		picked = slices.DeleteFunc(picked, func(i ashcam.Image) bool { return i.URL == "" })
		for i, picture := range fetch(ctx, client, picked) {
			if len(picture) > 0 {
				keepDay(w.Code, picked[i].Time, picture, 0)
			}
		}
		backfilled.Store(w.Code, time.Now())
		names = kept(daysDir, w.Code, month)
	}
	if len(names) < 2 {
		return nil, fmt.Errorf("unable to find a month of images of %s", w.Code)
	}

	pictures := make([][]byte, len(names))
	for i, name := range names {
		pictures[i], _ = os.ReadFile(name)
	}
	return animate(pictures, 30)
}

// fetch downloads images, eight at a time. One that fails is left empty.
func fetch(ctx context.Context, client *ashcam.Client, images []ashcam.Image) [][]byte {
	pictures := make([][]byte, len(images))
	var g errgroup.Group
	g.SetLimit(8)
	for i, img := range images {
		g.Go(func() error {
			pictures[i], _ = client.Download(ctx, img.URL)
			return nil
		})
	}
	g.Wait()
	return pictures
}

// animate turns JPEG pictures into a GIF, delay hundredths of a second apart.
func animate(pictures [][]byte, delay int) (*bytes.Buffer, error) {
	const maxWidth = 400
	frames, black := make([]*image.Paletted, len(pictures)), make([]bool, len(pictures))
	var wg sync.WaitGroup
	for i, data := range pictures {
		wg.Go(func() {
			decoded, err := jpeg.Decode(bytes.NewReader(data))
			if err != nil {
				return
			}
			black[i] = clarity.Detail(decoded) == 0
			bounds := decoded.Bounds()
			width := min(bounds.Dx(), maxWidth)
			scaled := image.NewRGBA(image.Rect(0, 0, width, bounds.Dy()*width/bounds.Dx()))
			draw.ApproxBiLinear.Scale(scaled, scaled.Rect, decoded, bounds, draw.Src, nil)
			frame := image.NewPaletted(scaled.Rect, palette.Plan9)
			draw.FloydSteinberg.Draw(frame, frame.Rect, scaled, image.Point{})
			frames[i] = frame
		})
	}
	wg.Wait()

	// Black frames, the night ones USGS did not flag, are only kept when there
	// is nothing else.
	lit := 0
	for i, frame := range frames {
		if frame != nil && !black[i] {
			lit++
		}
	}
	// A picture that could not be read is skipped, and so is one of another
	// size, which the GIF encoder refuses.
	var out gif.GIF
	for i, frame := range frames {
		if black[i] && lit >= 2 {
			continue
		}
		if frame != nil && (len(out.Image) == 0 || frame.Rect == out.Image[0].Rect) {
			out.Image = append(out.Image, frame)
			out.Delay = append(out.Delay, delay)
		}
	}
	if len(out.Image) == 0 {
		return nil, errors.New("unable to read any image")
	}
	out.Delay[len(out.Delay)-1] = 200

	var buf bytes.Buffer
	if err := gif.EncodeAll(&buf, &out); err != nil {
		return nil, fmt.Errorf("unable to encode timelapse, err: %w", err)
	}
	return &buf, nil
}

// regions are the areas /map can draw, as west, south, east and north bounds.
// The map service can't draw across the antimeridian, which leaves out the
// westernmost Aleutians, and Samoa and the Marianas have a volcano or three.
var regions = map[string][4]float64{
	"Alaska":   {-180, 50, -130, 63.5},
	"The West": {-126, 32, -108, 50},
	"Hawaii":   {-158.5, 18.3, -154.3, 21.5},
}

// basemaps keeps the map of each region, which never changes.
var basemaps sync.Map

// volcanoMap draws the monitored volcanoes of a region on a USGS map, colored
// by alert level. Those above normal get a number, and a line in the legend
// it returns.
func volcanoMap(ctx context.Context, client *ashcam.Client, snap *snapshot, region string) (*bytes.Buffer, []string, error) {
	// Web Mercator, which the map service draws in.
	project := func(long, lat float64) (float64, float64) {
		const half = 20037508.34
		return long * half / 180, math.Log(math.Tan((90+lat)*math.Pi/360)) * half / math.Pi
	}
	bounds := regions[region]
	west, south := project(bounds[0], bounds[1])
	east, north := project(bounds[2], bounds[3])
	scale := 1000 / max(east-west, north-south)
	width, height := int((east-west)*scale), int((north-south)*scale)

	cached, ok := basemaps.Load(region)
	if !ok {
		// Download fetches any image, with the retries the USGS services need.
		data, err := client.Download(ctx, fmt.Sprintf(
			"https://basemap.nationalmap.gov/arcgis/rest/services/USGSTopo/MapServer/export?bbox=%f,%f,%f,%f&bboxSR=3857&imageSR=3857&size=%d,%d&format=png&f=image",
			west, south, east, north, width, height,
		))
		if err != nil {
			return nil, nil, fmt.Errorf("unable to get map, err: %w", err)
		}
		if cached, err = png.Decode(bytes.NewReader(data)); err != nil {
			return nil, nil, fmt.Errorf("unable to decode map, err: %w", err)
		}
		basemaps.Store(region, cached)
	}
	base := cached.(image.Image)
	canvas := image.NewRGBA(base.Bounds())
	draw.Draw(canvas, canvas.Rect, base, base.Bounds().Min, draw.Src)

	// The most active volcanoes are drawn last, on top of the others.
	volcanoes := slices.Clone(snap.volcanoes)
	slices.SortStableFunc(volcanoes, byRank)
	black := color.RGBA{A: 255}
	var legend []string
	for _, v := range volcanoes {
		info := snap.infos[v.VNum]
		x, y := project(info.Longitude, info.Latitude)
		cx, cy := int((x-west)*scale), int((north-y)*scale)
		if !image.Pt(cx, cy).In(canvas.Rect) {
			continue
		}

		rgb, emoji := colorOf(v.ColorCode)
		fill := color.RGBA{uint8(rgb >> 16), uint8(rgb >> 8), uint8(rgb), 255}
		radius := 5
		if v.ColorCode != "GREEN" {
			radius = 8
		}
		for dy := -radius - 2; dy <= radius+2; dy++ {
			for dx := -radius - 2; dx <= radius+2; dx++ {
				switch d := dx*dx + dy*dy; {
				case d <= radius*radius:
					canvas.SetRGBA(cx+dx, cy+dy, fill)
				case d <= (radius+2)*(radius+2):
					canvas.SetRGBA(cx+dx, cy+dy, black)
				}
			}
		}
		if v.ColorCode == "GREEN" {
			continue
		}

		legend = append(legend, fmt.Sprintf("**%d.** %s **%s**: %s", len(legend)+1, emoji, v.Name, status(v)))
		// The number goes in a white box right of the dot.
		label := strconv.Itoa(len(legend))
		left, top := cx+radius+5, cy-9
		draw.Draw(canvas, image.Rect(left-3, top-3, left+8*len(label)+3, top+19), image.White, image.Point{}, draw.Src)
		(&font.Drawer{Dst: canvas, Src: image.Black, Face: inconsolata.Bold8x16, Dot: fixed.P(left, top+13)}).DrawString(label)
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, canvas, &jpeg.Options{Quality: 90}); err != nil {
		return nil, nil, fmt.Errorf("unable to encode map, err: %w", err)
	}
	return &buf, legend, nil
}
