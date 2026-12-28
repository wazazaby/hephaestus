# hephaestus

A Discord bot about volcanoes. Webcam images come from the USGS Ashcam API through
[ashcam-go](https://github.com/wazazaby/ashcam-go), alert levels and facts from USGS HANS.

- `/volcano name` facts, alert level and the latest webcam view
- `/webcam name` the latest images of up to four webcams
- `/timelapse name` the last 24 hours of a webcam as a GIF
- `/compare name` a webcam view next to its clear day reference
- `/notice name` the latest observatory bulletin
- `/status` volcanoes above the normal alert level
- `/activity` images USGS flagged as volcanic activity in the last 30 days
- `/random` a random volcano
- `/month name` the last 30 days of a webcam as a GIF, one image a day
- `/sun name` the next sunrise and sunset at a volcano, and whether it is day there
- `/history name` what a volcano did over the last year, from its notices for aviation
- `/map` the monitored volcanoes of a region on a map, colored by alert level
- `/quiz` guess the volcano from a webcam image, `/leaderboard` ranks the server at it
- `/webcams name` one webcam of a volcano, picked from a menu
- `/eruptions` the volcanoes at ORANGE or RED, with what their latest notice says and a live view
- `/bulletins` what the observatories sent in the last `days`
- `/threat` US volcanoes by the threat USGS assessed for them
- `/tallest` the ten tallest US volcanoes
- `/nearby name` the webcams around a volcano, nearest first, `radius` sets how far in km
- `/follow name` posts the new daytime webcam images of a volcano in the channel, `every` sets the
  minutes between two of them, `/follow` alone stops it (needs Manage Server)
- `/alerts channel` posts alert level changes in a channel, `/alerts` alone stops them (needs Manage Server)
- `/digest channel` posts a summary every day at `hour` UTC, `/digest` alone stops it (needs Manage Server)
- `/follows` what `/alerts`, `/digest` and `/follow` have set up in the server (needs Manage Server)

What `/alerts`, `/digest` and `/follow` set up is saved in `alerts.json`, `digests.json` and
`follows.json`, the quiz scores in `scores.json` and the clear image found for each webcam in
`daylit.json`, next to where the bot runs.

## Running

Create an application on the [Discord developer portal](https://discord.com/developers/applications),
add a bot to it, and invite it to your server with the `bot` and `applications.commands` scopes:

    https://discord.com/oauth2/authorize?client_id=<application id>&scope=bot+applications.commands

Then:

    HEPHAESTUS_TOKEN=<bot token> HEPHAESTUS_GUILD_ID=<server id> go run ./cmd

`HEPHAESTUS_GUILD_ID` is optional. With it the commands show up instantly in that server, without it
they are registered globally.
