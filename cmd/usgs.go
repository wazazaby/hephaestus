package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/wazazaby/ashcam-go"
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
