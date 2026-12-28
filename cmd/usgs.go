package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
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
	VNum        string  `json:"vnum"`
	Name        string  `json:"volcano_name"`
	Region      string  `json:"region"`
	Boilerplate string  `json:"boilerplate"`
	URL         string  `json:"volcano_url"`
	ImageURL    string  `json:"volcano_image_url"`
	Threat      string  `json:"nvews_threat"`
	Elevation   float64 `json:"elevation_meters"`
	Latitude    float64 `json:"latitude"`
	Longitude   float64 `json:"longitude"`
}

// vona is a notice for aviation, which an observatory sends whenever the
// state of a volcano changes.
type vona struct {
	VNum       string `json:"vnum"`
	Name       string `json:"volcano_name"`
	AlertLevel string `json:"alert_level"`
	ColorCode  string `json:"color_code"`
	Synopsis   string `json:"synopsis_complete"`
	URL        string `json:"vona_url"`
	SentUnix   int64  `json:"sent_unixtime"`
}

// synopsis is what a notice says, without the observatory, volcano and level
// it starts with.
func (n vona) synopsis() string {
	_, text, _ := strings.Cut(n.Synopsis, " - ")
	if runes := []rune(text); len(runes) > 200 {
		text = string(runes[:200]) + "…"
	}
	return text
}

// bulletin is any notice an observatory sent, about one volcano or several.
type bulletin struct {
	Volcanoes   string `json:"volcanoes"`
	Type        string `json:"notice_type_title"`
	Observatory string `json:"obs_fullname"`
	URL         string `json:"notice_url"`
	SentUnix    int64  `json:"sent_unixtime"`
}

// byRank orders the volcanoes from the quietest to the most active.
func byRank(a, b volcano) int { return cmp.Compare(rank(a.ColorCode), rank(b.ColorCode)) }

// rank orders the color codes, the higher the more active.
func rank(colorCode string) int {
	return slices.Index([]string{"GREEN", "YELLOW", "ORANGE", "RED"}, colorCode)
}

type snapshot struct {
	volcanoes []volcano
	// infos holds the facts about every US volcano, keyed by volcano number.
	infos map[string]volcanoInfo
	// notices holds the notices of the last year, newest first.
	notices []vona
	catalog []ashcam.Webcam
	// webcams holds the webcams with an image from the last 24 hours, keyed by
	// volcano number, daytime and newest images first.
	webcams map[string][]ashcam.Webcam
	// names holds the name of every webcam, keyed by webcam code.
	names map[string]string
}

// usable reports whether a command has something to show for a volcano.
func (s *snapshot) usable(command string, v volcano) bool {
	switch command {
	case "webcam", "webcams", "timelapse", "follow", "month":
		return len(s.webcams[v.VNum]) > 0
	case "compare":
		return slices.ContainsFunc(s.webcams[v.VNum], hasClearImage)
	case "notice":
		return v.SentUnix != 0
	case "sun":
		_, ok := s.sunWebcam(v)
		return ok
	}
	return true
}

// sunWebcam returns a webcam of the volcano that knows its sunrise and sunset,
// which takes coordinates.
func (s *snapshot) sunWebcam(v volcano) (ashcam.Webcam, bool) {
	idx := slices.IndexFunc(s.catalog, func(w ashcam.Webcam) bool {
		return w.VNum == v.VNum && w.Sun.TimeOfDay() != ashcam.UnknownTimeOfDay
	})
	if idx < 0 {
		return ashcam.Webcam{}, false
	}
	return s.catalog[idx], true
}

// withWebcams returns the volcanoes that have a recent webcam image.
func (s *snapshot) withWebcams() []volcano {
	return slices.DeleteFunc(slices.Clone(s.volcanoes), func(v volcano) bool { return len(s.webcams[v.VNum]) == 0 })
}

// erupting returns the volcanoes at ORANGE or RED, the most active first, four at most.
func (s *snapshot) erupting() []volcano {
	erupting := slices.DeleteFunc(slices.Clone(s.volcanoes), func(v volcano) bool { return rank(v.ColorCode) < rank("ORANGE") })
	slices.SortStableFunc(erupting, func(a, b volcano) int { return byRank(b, a) })
	return erupting[:min(len(erupting), 4)]
}

func hasClearImage(w ashcam.Webcam) bool { return w.ClearImageURL != "" }

// retryTransport is there because about one USGS request in ten hangs for 20
// seconds and then fails with a 522.
type retryTransport struct{ http.RoundTripper }

func (t retryTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.RoundTripper.RoundTrip(req)
	if err == nil && res.StatusCode < 500 || req.Context().Err() != nil {
		return res, err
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

// load asks USGS for everything a snapshot holds. The facts about the
// volcanoes don't change, they are taken from the snapshot before when there is one.
func load(ctx context.Context, cams *ashcam.Client, old *snapshot) (*snapshot, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, time.Minute, errors.New("loading the volcanoes took more than a minute"))
	defer cancel()
	var (
		volcanoes                                   []volcano
		us                                          []volcanoInfo
		catalog                                     []ashcam.Webcam
		notices                                     []vona
		volcanoesErr, usErr, catalogErr, noticesErr error
		wg                                          sync.WaitGroup
	)
	wg.Go(func() { volcanoes, volcanoesErr = getJSON[[]volcano](ctx, hansURL+"/getMonitoredVolcanoes") })
	wg.Go(func() {
		notices, noticesErr = getJSON[[]vona](ctx, "https://volcanoes.usgs.gov/hans-public/api/notice/getVonasWithinLastYear")
	})
	wg.Go(func() {
		if catalog, catalogErr = cams.Webcams(ctx); catalogErr != nil {
			catalogErr = fmt.Errorf("unable to get webcams, err: %w", catalogErr)
		}
	})
	if old == nil {
		wg.Go(func() { us, usErr = getJSON[[]volcanoInfo](ctx, hansURL+"/getUSVolcanoes") })
	}
	wg.Wait()
	if err := cmp.Or(volcanoesErr, usErr, catalogErr, noticesErr); err != nil {
		return nil, err
	}

	// HANS also lists whole regions, which have no volcano number.
	volcanoes = slices.DeleteFunc(volcanoes, func(v volcano) bool { return v.VNum == "" })
	slices.SortFunc(volcanoes, func(a, b volcano) int { return cmp.Compare(a.Name, b.Name) })
	slices.SortFunc(notices, func(a, b vona) int { return cmp.Compare(b.SentUnix, a.SentUnix) })
	infos := make(map[string]volcanoInfo, len(us))
	for _, info := range us {
		// Discord refuses the links with a space, which 20 of them have.
		info.URL = strings.ReplaceAll(info.URL, " ", "%20")
		infos[info.VNum] = info
	}
	if old != nil {
		infos = old.infos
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

	return &snapshot{volcanoes: volcanoes, infos: infos, notices: notices, catalog: catalog, webcams: webcams, names: names}, nil
}
