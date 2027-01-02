package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/wazazaby/ashcam-go"
	"github.com/wazazaby/hans-go"
	"golang.org/x/sync/errgroup"
)

// status is the alert level of a volcano, linked to the notice that set it.
func status(v hans.Volcano) string {
	// Some volcanoes never had a notice.
	if v.Sent.IsZero() {
		return fmt.Sprintf("%s / %s", v.AlertLevel, v.ColorCode)
	}
	return fmt.Sprintf("[%s / %s](%s), <t:%d:R>", v.AlertLevel, v.ColorCode, v.NoticeURL, v.Sent.Unix())
}

// synopsis is what a notice says, without the observatory, volcano and level
// it starts with.
func synopsis(n hans.VONA) string {
	_, text, _ := strings.Cut(n.Synopsis, " - ")
	if runes := []rune(text); len(runes) > 200 {
		text = string(runes[:200]) + "…"
	}
	return text
}

// byRank orders the volcanoes from the quietest to the most active.
func byRank(a, b hans.Volcano) int { return cmp.Compare(a.ColorCode.Rank(), b.ColorCode.Rank()) }

type snapshot struct {
	volcanoes []hans.Volcano
	// infos holds the facts about every US volcano, keyed by volcano number.
	infos map[string]hans.Info
	// notices holds the notices of the last year, newest first.
	notices []hans.VONA
	catalog []ashcam.Webcam
	// webcams holds the webcams with an image from the last 24 hours, keyed by
	// volcano number, daytime and newest images first.
	webcams map[string][]ashcam.Webcam
}

// usable reports whether a command has something to show for a volcano.
func (s *snapshot) usable(command string, v hans.Volcano) bool {
	switch command {
	case "webcam", "webcams", "timelapse", "follow", "month":
		return len(s.webcams[v.VNum]) > 0
	case "compare":
		return slices.ContainsFunc(s.webcams[v.VNum], hasClearImage)
	case "notice":
		return !v.Sent.IsZero()
	case "sun":
		_, ok := s.sunWebcam(v)
		return ok
	}
	return true
}

// sunWebcam returns a webcam of the volcano that knows its sunrise and sunset,
// which takes coordinates.
func (s *snapshot) sunWebcam(v hans.Volcano) (ashcam.Webcam, bool) {
	return find(s.catalog, func(w ashcam.Webcam) bool {
		return w.VNum == v.VNum && w.Sun.TimeOfDay() != ashcam.UnknownTimeOfDay
	})
}

// find returns the first element f accepts.
func find[E any](s []E, f func(E) bool) (E, bool) {
	if idx := slices.IndexFunc(s, f); idx >= 0 {
		return s[idx], true
	}
	var zero E
	return zero, false
}

func filter[T any](seq iter.Seq[T], keep func(T) bool) iter.Seq[T] {
	return func(yield func(T) bool) {
		for v := range seq {
			if keep(v) && !yield(v) {
				return
			}
		}
	}
}

func apply[T, U any](seq iter.Seq[T], f func(T) U) iter.Seq[U] {
	return func(yield func(U) bool) {
		for v := range seq {
			if !yield(f(v)) {
				return
			}
		}
	}
}

// take stops at the nth value, without asking seq for one more.
func take[T any](seq iter.Seq[T], n int) iter.Seq[T] {
	return func(yield func(T) bool) {
		left := n
		for v := range seq {
			if left--; !yield(v) || left == 0 {
				return
			}
		}
	}
}

// withWebcams returns the volcanoes that have a recent webcam image.
func (s *snapshot) withWebcams() []hans.Volcano {
	return slices.Collect(filter(slices.Values(s.volcanoes), func(v hans.Volcano) bool { return len(s.webcams[v.VNum]) > 0 }))
}

// erupting returns the volcanoes at ORANGE or RED, the most active first, four at most.
func (s *snapshot) erupting() []hans.Volcano {
	active := filter(slices.Values(s.volcanoes), func(v hans.Volcano) bool { return v.ColorCode.Rank() >= hans.Orange.Rank() })
	erupting := slices.SortedStableFunc(active, func(a, b hans.Volcano) int { return byRank(b, a) })
	return erupting[:min(len(erupting), 4)]
}

func hasClearImage(w ashcam.Webcam) bool { return w.ClearImageURL != "" }

// A request USGS is going to fail hangs first: both clients try again, so
// they give up on the response headers early.
var httpClient = &http.Client{Transport: &http.Transport{
	Proxy:                 http.ProxyFromEnvironment,
	ResponseHeaderTimeout: 4 * time.Second,
}}

// load asks USGS for everything a snapshot holds. The facts about the
// volcanoes don't change, they are taken from the snapshot before when there is one.
func (b *bot) load(ctx context.Context, old *snapshot) (*snapshot, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, time.Minute, errors.New("loading the volcanoes took more than a minute"))
	defer cancel()
	var (
		volcanoes []hans.Volcano
		catalog   []ashcam.Webcam
		notices   []hans.VONA
		infos     map[string]hans.Info
	)
	g, ctx := errgroup.WithContext(ctx)
	g.Go(func() (err error) {
		if volcanoes, err = b.hans.MonitoredVolcanoes(ctx); err != nil {
			err = fmt.Errorf("unable to get monitored volcanoes, err: %w", err)
		}
		return err
	})
	g.Go(func() (err error) {
		if notices, err = b.hans.VONAs(ctx); err != nil {
			err = fmt.Errorf("unable to get notices, err: %w", err)
		}
		return err
	})
	g.Go(func() (err error) {
		if catalog, err = b.client.Webcams(ctx); err != nil {
			err = fmt.Errorf("unable to get webcams, err: %w", err)
		}
		return err
	})
	if old != nil {
		infos = old.infos
	} else {
		g.Go(func() error {
			us, err := b.hans.USVolcanoes(ctx)
			if err != nil {
				return fmt.Errorf("unable to get US volcanoes, err: %w", err)
			}
			infos = make(map[string]hans.Info, len(us))
			for _, info := range us {
				infos[info.VNum] = info
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	// HANS also lists whole regions, which have no volcano number.
	volcanoes = slices.DeleteFunc(volcanoes, func(v hans.Volcano) bool { return v.VNum == "" })
	slices.SortFunc(volcanoes, func(a, b hans.Volcano) int { return cmp.Compare(a.Name, b.Name) })
	slices.SortFunc(notices, func(a, b hans.VONA) int { return b.Sent.Compare(a.Sent.Time) })

	night := func(w ashcam.Webcam) int {
		if w.NewestImage.TimeOfDay == ashcam.Night {
			return 1
		}
		return 0
	}
	for i, w := range catalog {
		// Discord refuses a message with a link that isn't one, and USGS has some.
		if !strings.HasPrefix(w.ExternalURL, "http") {
			catalog[i].ExternalURL = ""
		}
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

	return &snapshot{volcanoes: volcanoes, infos: infos, notices: notices, catalog: catalog, webcams: webcams}, nil
}
