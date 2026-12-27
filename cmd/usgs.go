package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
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
	Latitude    float64 `json:"latitude"`
	Longitude   float64 `json:"longitude"`
}

// facts never change, so each volcano is only asked for once.
func facts(ctx context.Context, v volcano) (volcanoInfo, error) {
	if cached, ok := infos.Load(v.VNum); ok {
		return cached.(volcanoInfo), nil
	}
	info, err := getJSON[volcanoInfo](ctx, hansURL+"/getVolcano/"+v.VNum)
	if err != nil {
		return info, err
	}
	infos.Store(v.VNum, info)
	return info, nil
}

type snapshot struct {
	volcanoes []volcano
	catalog   []ashcam.Webcam
	// webcams holds the webcams with an image from the last 24 hours, keyed by
	// volcano number, daytime and newest images first.
	webcams map[string][]ashcam.Webcam
	// names holds the name of every webcam, keyed by webcam code.
	names map[string]string
}

// usable reports whether a command has something to show for a volcano.
func (s *snapshot) usable(command string, v volcano) bool {
	switch command {
	case "webcam", "timelapse", "follow":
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
	usgsTransport = &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: 4 * time.Second,
	}
	httpClient = &http.Client{Transport: retryTransport{usgsTransport}}
	infos      sync.Map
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

	catalog, err := cams.Webcams(ctx)
	if err != nil {
		return nil, fmt.Errorf("unable to get webcams, err: %w", err)
	}
	names := make(map[string]string, len(catalog))
	for _, w := range catalog {
		names[w.Code] = w.Name
	}
	night := func(w ashcam.Webcam) int {
		if w.NewestImage.TimeOfDay == ashcam.Night {
			return 1
		}
		return 0
	}
	webcams := make(map[string][]ashcam.Webcam)
	for _, v := range ashcam.Volcanoes(catalog) {
		fresh := slices.DeleteFunc(v.Webcams, func(w ashcam.Webcam) bool { return time.Since(w.NewestImage.Time) >= 24*time.Hour })
		if len(fresh) == 0 {
			continue
		}
		slices.SortFunc(fresh, func(a, b ashcam.Webcam) int {
			return cmp.Or(cmp.Compare(night(a), night(b)), b.NewestImage.Time.Compare(a.NewestImage.Time))
		})
		webcams[v.VNum] = fresh
	}

	return &snapshot{volcanoes: volcanoes, catalog: catalog, webcams: webcams, names: names}, nil
}
