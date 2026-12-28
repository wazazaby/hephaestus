package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/color/palette"
	"image/draw"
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
)

// timelapse builds a GIF out of the images a webcam took in the last 24 hours.
// kept lists the frames of the last day of a webcam, oldest first, and removes
// the older ones.
func kept(code string) []string {
	names, _ := filepath.Glob(filepath.Join(framesDir, code, "*.jpg"))
	slices.Sort(names)
	return slices.DeleteFunc(names, func(name string) bool {
		unix, _ := strconv.ParseInt(strings.TrimSuffix(filepath.Base(name), ".jpg"), 10, 64)
		if time.Since(time.Unix(unix, 0)) <= 24*time.Hour {
			return false
		}
		os.Remove(name)
		return true
	})
}

// timelapse animates the last 24 hours of a webcam: from the frames [bot.rate]
// kept when it has been running long enough, from USGS otherwise.
func timelapse(ctx context.Context, client *ashcam.Client, w ashcam.Webcam) (*bytes.Buffer, error) {
	if names := kept(w.Code); len(names) >= 12 {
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
	day := slices.DeleteFunc(slices.Clone(images), func(i ashcam.Image) bool { return i.TimeOfDay == ashcam.Night })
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

// monthlapses keeps the GIFs of [monthlapse] for a day, they take sixty
// requests to build.
var monthlapses sync.Map

type cachedGIF struct {
	at   time.Time
	data []byte
}

// monthlapse builds a GIF of the last 30 days of a webcam, one image a day
// taken around the middle of it. USGS keeps its images about that long.
func monthlapse(ctx context.Context, client *ashcam.Client, w ashcam.Webcam) (*bytes.Buffer, error) {
	if cached, ok := monthlapses.Load(w.Code); ok && time.Since(cached.(cachedGIF).at) < 24*time.Hour {
		return bytes.NewBuffer(cached.(cachedGIF).data), nil
	}

	midday := w.Sun.Sunrise.Add(w.Sun.Daylight() / 2)
	if w.Sun.Sunrise.IsZero() {
		midday = time.Now()
	}
	for midday.After(time.Now()) {
		midday = midday.Add(-24 * time.Hour)
	}

	const days = 30
	picked := make([]ashcam.Image, days)
	slots := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i := range days {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			at := midday.AddDate(0, 0, i+1-days)
			// An empty range still takes the API two seconds to answer.
			if at.Before(w.FirstImage) {
				return
			}
			images, err := client.Images(ctx, w.Code, ashcam.ImageQuery{Since: at.Add(-3 * time.Hour), Until: at.Add(time.Hour), Limit: 1})
			if err == nil && len(images) > 0 {
				picked[i] = images[0]
			}
		})
	}
	wg.Wait()
	picked = slices.DeleteFunc(picked, func(i ashcam.Image) bool { return i.URL == "" })
	if len(picked) < 2 {
		return nil, fmt.Errorf("unable to find a month of images of %s", w.Code)
	}

	animation, err := animate(fetch(ctx, client, picked), 30)
	if err != nil {
		return nil, err
	}
	monthlapses.Store(w.Code, cachedGIF{at: time.Now(), data: bytes.Clone(animation.Bytes())})
	return animation, nil
}

// detail is how much a pixel of a picture differs from the ones step pixels
// away, 0 for a black picture: 8 pixels apart, fog is around 5 and a clear view
// above 12.
func detail(picture image.Image, step int) float64 {
	gray := func(x, y int) int {
		red, green, blue, _ := picture.At(x, y).RGBA()
		return int((299*red + 587*green + 114*blue) / 1000 >> 8)
	}
	var brightness, differences, pixels int
	bounds := picture.Bounds()
	for y := bounds.Min.Y; y < bounds.Max.Y-step; y += step {
		for x := bounds.Min.X; x < bounds.Max.X-step; x += step {
			here, right, below := gray(x, y), gray(x+step, y), gray(x, y+step)
			brightness += here
			differences += max(here-right, right-here) + max(here-below, below-here)
			pixels++
		}
	}
	if brightness/pixels < minBrightness {
		return 0
	}
	// A bright picture always beats a black one.
	return float64(differences)/float64(pixels) + 1
}

// fetch downloads images, eight at a time. One that fails is left empty.
func fetch(ctx context.Context, client *ashcam.Client, images []ashcam.Image) [][]byte {
	pictures := make([][]byte, len(images))
	slots := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, img := range images {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			pictures[i], _ = client.Download(ctx, img.URL)
		})
	}
	wg.Wait()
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
			black[i] = detail(decoded, 8) == 0
			// Every image the JPEG decoder returns has the typed accessors, which
			// don't allocate a color per pixel.
			src := decoded.(image.RGBA64Image)

			bounds := src.Bounds()
			width := min(bounds.Dx(), maxWidth)
			height := bounds.Dy() * width / bounds.Dx()
			scaled := image.NewRGBA(image.Rect(0, 0, width, height))
			for y := range height {
				for x := range width {
					scaled.SetRGBA64(x, y, src.RGBA64At(bounds.Min.X+x*bounds.Dx()/width, bounds.Min.Y+y*bounds.Dy()/height))
				}
			}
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
		return nil, errors.New("unable to download any image")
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

// digits are 3x5 bitmaps, the map has no font to label its volcanoes with.
var digits = [10]string{
	"111101101101111", "010110010010111", "111001111100111", "111001111001111", "101101111001001",
	"111100111001111", "111100111101111", "111001001001001", "111101111101111", "111101111001111",
}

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

	// Download fetches any image, with the retries the USGS services need.
	data, err := client.Download(ctx, fmt.Sprintf(
		"https://basemap.nationalmap.gov/arcgis/rest/services/USGSTopo/MapServer/export?bbox=%f,%f,%f,%f&bboxSR=3857&imageSR=3857&size=%d,%d&format=png&f=image",
		west, south, east, north, width, height,
	))
	if err != nil {
		return nil, nil, fmt.Errorf("unable to get map, err: %w", err)
	}
	base, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, nil, fmt.Errorf("unable to decode map, err: %w", err)
	}
	canvas := image.NewRGBA(base.Bounds())
	draw.Draw(canvas, canvas.Rect, base, base.Bounds().Min, draw.Src)

	// The most active volcanoes are drawn last, on top of the others.
	volcanoes := slices.Clone(snap.volcanoes)
	slices.SortStableFunc(volcanoes, byRank)
	black, white := color.RGBA{A: 255}, color.RGBA{255, 255, 255, 255}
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

		legend = append(legend, fmt.Sprintf("**%d.** %s **%s**: %s", len(legend)+1, emoji, v.Name, v.status()))
		// The number goes in a white box right of the dot, 3 pixels a bit.
		label := strconv.Itoa(len(legend))
		left, top := cx+radius+5, cy-9
		draw.Draw(canvas, image.Rect(left-3, top-3, left+12*len(label)+1, top+18), image.NewUniform(white), image.Point{}, draw.Src)
		for n, digit := range label {
			for bit, set := range digits[digit-'0'] {
				if set == '1' {
					px, py := left+12*n+3*(bit%3), top+3*(bit/3)
					draw.Draw(canvas, image.Rect(px, py, px+3, py+3), image.NewUniform(black), image.Point{}, draw.Src)
				}
			}
		}
	}

	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, canvas, &jpeg.Options{Quality: 90}); err != nil {
		return nil, nil, fmt.Errorf("unable to encode map, err: %w", err)
	}
	return &buf, legend, nil
}
