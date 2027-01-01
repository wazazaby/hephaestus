.PHONY: run test

# Reads the token from .env, see .env.example.
run:
	go build -o hephaestus ./cmd
	set -a && . ./.env && set +a && exec ./hephaestus

test:
	go test -race ./...
