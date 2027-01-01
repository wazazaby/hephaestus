# hephaestus

A Discord bot about US volcanoes. Webcam images come from the USGS Ashcam API through [ashcam-go](https://github.com/wazazaby/ashcam-go), alert levels, notices and facts from USGS HANS through [hans-go](https://github.com/wazazaby/hans-go).

## Commands

`name` is a monitored volcano, picked from the suggestions.

| Command | Answer |
| --- | --- |
| `/volcano name` | facts, alert level and a webcam view |
| `/random` | the same for a random volcano with a webcam |
| `/status` | the volcanoes above the normal alert level |
| `/eruptions` | the volcanoes at ORANGE or RED, with their latest notice and a webcam view |
| `/notice name` | the latest observatory bulletin about a volcano |
| `/history name` | its notices for aviation over the last year, the 10 newest, with a menu to read one in full |
| `/bulletins [days]` | what the observatories sent in the last days, 7 by default, 30 at most, with a menu to read one in full |
| `/activity` | images USGS flagged as volcanic activity in the last 30 days |
| `/webcam name` | the images of up to four webcams |
| `/webcams name` | one webcam, picked from a menu |
| `/compare name` | a webcam view next to its clear day reference |
| `/nearby name [radius]` | the webcams within a radius, nearest first, 100 km by default |
| `/timelapse name` | the last 24 hours of a webcam as a GIF, 20 frames at most |
| `/month name` | the last 30 days as a GIF, one image a day |
| `/sun name` | next sunrise and sunset, day length, and whether it is day there |
| `/map [region]` | the monitored volcanoes of Alaska, The West or Hawaii, colored by alert level |
| `/threat` | US volcanoes by the threat USGS assessed for them |
| `/tallest` | the ten tallest US volcanoes |
| `/quiz` | guess the volcano from a webcam image |
| `/leaderboard` | the ten best of the server at the quiz |

These need the Manage Server permission:

| Command | Effect |
| --- | --- |
| `/alerts [channel]` | posts alert level changes in a channel, stops without one |
| `/digest [channel] [hour]` | posts a summary every day at an hour UTC, 8 by default, stops without a channel |
| `/follow [name] [every]` | posts the new images of a webcam in the channel, 30 minutes apart by default, stops without a name |
| `/follows` | what the three above have set up in the server |

## Images

A night image is black and a foggy one shows nothing, so the bot measures the brightness and detail of an image and shows the clearest one a webcam took in the last 24 hours. When a volcano has several webcams, the one with the clearest image is used.

No command waits for that: every 5 minutes the bot downloads the thumbnail of each new image, 1 to 3 KB, and rates it, with a second try for the ones USGS fails. It also keeps the 800 pixel version of about 20 images a day per webcam, which `/timelapse` uses once it has 6 of them, and asks USGS for the images until then. `/quiz` shows one of these too. One frame a day is kept for 30 days: `/month` uses those for the webcam with the longest archive, and asks USGS for the days it lacks once a day at most. `/activity` shows its images as they are. `/follow` skips black images.

## Running

Create an application on the [Discord developer portal](https://discord.com/developers/applications), add a bot to it, and invite it with the `bot` and `applications.commands` scopes:

    https://discord.com/oauth2/authorize?client_id=<application id>&scope=bot+applications.commands

Then, with Go 1.27+:

    HEPHAESTUS_TOKEN=<bot token> HEPHAESTUS_GUILD_ID=<server id> go run ./cmd

Or copy `.env.example` to `.env`, fill it in and run `make run`.

`HEPHAESTUS_GUILD_ID` is optional: with it the commands show up at once in that server, without it they are registered globally.

Or with Docker:

    docker run -e HEPHAESTUS_TOKEN=<bot token> -v hephaestus:/data ghcr.io/wazazaby/hephaestus

CI publishes that image on each push to `dev`. `docker build -t hephaestus .` builds it locally.

## State

The bot writes its files where it runs, `/data` in the image:

| File | Holds |
| --- | --- |
| `alerts.json`, `digests.json`, `follows.json` | what `/alerts`, `/digest` and `/follow` set up |
| `scores.json` | the quiz scores |
| `sights.json` | the clearest images seen of each webcam in the last 24 hours |
| `frames/` | the timelapse frames of the last 24 hours, about 80 MB |
| `days/` | one frame a day per webcam for 30 days, for `/month`, about 150 MB |

## Logs

JSON on stderr. Each command logs `command answered` or `unable to answer command` with `command`, `options`, `user`, `user_id`, `guild_id`, `channel_id` and `took`. Each button or menu click logs `component clicked`.
