.PHONY: frontend build build-linux test docker

frontend:
	cd web/admin && npm ci && npm run build

build:
	go build -o bin/many-mouth ./cmd/gateway

build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bin/many-mouth-linux-amd64 ./cmd/gateway

build-linux-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o bin/many-mouth-linux-arm64 ./cmd/gateway

test:
	go test -count=1 ./...

docker:
	docker build -t many-mouth:latest .
