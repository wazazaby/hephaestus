package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/vrischmann/envconfig"
	"github.com/wazazaby/ashcam-go"
	"go.uber.org/zap"
)

func main() {
	logger, _ := zap.NewProduction()
	defer logger.Sync()

	var conf struct {
		Token string
		// GuildID scopes the slash commands to one server, where they show up
		// instantly. Without it they are registered globally.
		GuildID string `envconfig:"optional"`
	}
	if err := envconfig.InitWithPrefix(&conf, "HEPHAESTUS"); err != nil {
		logger.Fatal("unable to parse config", zap.Error(err))
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	b := &bot{
		logger: logger,
		// ashcam-go retries by itself, so it gets the transport without the retry.
		client:        ashcam.NewClient(ashcam.WithHTTPClient(&http.Client{Transport: usgsTransport})),
		alertChannels: map[string]string{},
		digests:       map[string]digest{},
		scores:        map[string]map[string]score{},
		daylit:        map[string]daylit{},
		follows:       map[string]follow{},
		stops:         map[string]context.CancelCauseFunc{},
	}

	snap, err := load(ctx, b.client, nil)
	for err != nil {
		logger.Warn("unable to load volcanoes, retrying", zap.Error(err))
		select {
		case <-ctx.Done():
			logger.Info("stopping before the volcanoes loaded", zap.NamedError("cause", context.Cause(ctx)))
			return
		case <-time.After(10 * time.Second):
		}
		snap, err = load(ctx, b.client, nil)
	}
	b.current.Store(snap)
	logger.Info("loaded volcanoes", zap.Int("volcanoes", len(snap.volcanoes)), zap.Int("with_webcams", len(snap.webcams)))

	for file, into := range map[string]any{alertsFile: &b.alertChannels, followsFile: &b.follows, digestsFile: &b.digests, scoresFile: &b.scores, daylitFile: &b.daylit} {
		if saved, err := os.ReadFile(file); err == nil {
			if err := json.Unmarshal(saved, into); err != nil {
				logger.Fatal("unable to parse saved file", zap.String("file", file), zap.Error(err))
			}
		}
	}

	session, _ := discordgo.New("Bot " + conf.Token)
	// Slash commands are delivered whatever the intents.
	session.Identify.Intents = discordgo.IntentsNone
	session.AddHandler(func(s *discordgo.Session, i *discordgo.InteractionCreate) {
		b.handle(ctx, s, i)
	})

	if err := session.Open(); err != nil {
		logger.Fatal("unable to open connection", zap.Error(err))
	}
	defer session.Close()

	if _, err := session.ApplicationCommandBulkOverwrite(session.State.User.ID, conf.GuildID, commands, discordgo.WithContext(ctx)); err != nil {
		logger.Fatal("unable to register commands", zap.Error(err))
	}
	logger.Info("hephaestus is up and running", zap.String("user", session.State.User.Username))

	go b.watch(ctx, session)
	go b.postDigests(ctx, session)
	b.mu.Lock()
	for channel, f := range b.follows {
		b.startFollow(ctx, session, channel, f)
	}
	b.mu.Unlock()

	<-ctx.Done()
	logger.Info("stopping", zap.NamedError("cause", context.Cause(ctx)))
}
