.PHONY: frontend build build-updater build-linux test docker

frontend:
	cd web/admin && npm ci && npm run build

build: build-updater
	go build -o bin/many-mouth ./cmd/gateway

build-updater:
	go build -o bin/updater ./cmd/updater

build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/many-mouth-linux-amd64 ./cmd/gateway
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/updater-linux-amd64 ./cmd/updater

test:
	go test -count=1 ./...

docker:
	docker build -t many-mouth:latest .
