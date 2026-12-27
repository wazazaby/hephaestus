package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color/palette"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/wazazaby/ashcam-go"
)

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
