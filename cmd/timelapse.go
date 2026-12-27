package main

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"image"
	"image/color/palette"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"slices"
	"sync"
	"time"

	"github.com/wazazaby/ashcam-go"
)

// timelapse builds a GIF out of the images a webcam took in the last 24 hours.
func timelapse(ctx context.Context, client *ashcam.Client, w ashcam.Webcam) (*bytes.Buffer, error) {
	images, err := client.Images(ctx, w.Code, ashcam.ImageQuery{Since: time.Now().Add(-24 * time.Hour), OldestFirst: true})
	if err != nil {
		return nil, fmt.Errorf("unable to get images, err: %w", err)
	}

	// Night images are mostly black, they are only used when there is nothing else.
	// The API doesn't flag every image, the sun tells for the others.
	day := slices.DeleteFunc(slices.Clone(images), func(i ashcam.Image) bool {
		return cmp.Or(i.TimeOfDay, i.Sun.TimeOfDay()) == ashcam.Night
	})
	if len(day) >= 2 {
		images = day
	}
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
			data, err := client.Download(ctx, img.URL)
			if err != nil {
				return
			}
			decoded, err := jpeg.Decode(bytes.NewReader(data))
			if err != nil {
				return
			}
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
