# Lab Equipment API

This repository contains a Go + SQLite API for managing laboratory equipment,
students, borrow applications, maintenance plans, and related audit records.
The image keeps the full Go toolchain in the container so an evaluation agent
can edit, build, and test the service in place.

## Build the image

```bash
chmod +x build_benzhi_docker.sh
./build_benzhi_docker.sh lab-equipment-api linux/amd64
./build_benzhi_docker.sh lab-equipment-api linux/arm64
```

## Run the service

```bash
docker run --rm -it -p 8115:8115 lab-equipment-api:latest
```

The service listens on port `8115`. Set `DB_PATH` when a persistent database
location is needed.

## Standard validation commands

```bash
go build ./...
go test -buildvcs=false -count=1 ./...
go test -buildvcs=false -count=1 -race ./...
go vet ./...
```

The API health check is available at `GET /health` after the service starts.
