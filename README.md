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
- `/nearby name` the webcams around a volcano, nearest first, `radius` sets how far in km
- `/follow name` posts the new daytime webcam images of a volcano in the channel, `every` sets the
  minutes between two of them, `/follow` alone stops it (needs Manage Server)
- `/alerts channel` posts alert level changes in a channel, `/alerts` alone stops them (needs Manage Server)

The channels set up with `/alerts` and `/follow` are saved in `alerts.json` and `follows.json`, next
to where the bot runs.

## Running

Create an application on the [Discord developer portal](https://discord.com/developers/applications),
add a bot to it, and invite it to your server with the `bot` and `applications.commands` scopes:

    https://discord.com/oauth2/authorize?client_id=<application id>&scope=bot+applications.commands

Then:

    HEPHAESTUS_TOKEN=<bot token> HEPHAESTUS_GUILD_ID=<server id> go run ./cmd

`HEPHAESTUS_GUILD_ID` is optional. With it the commands show up instantly in that server, without it
they are registered globally.
