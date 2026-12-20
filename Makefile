VERSION ?= 0.5.0
.PHONY: build test dist zip clean
build:
	CGO_ENABLED=0 go build -trimpath -o dist/autopkg-local .
test:
	go vet ./... && go test ./...
dist: test
	mkdir -p dist
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w" -o dist/autopkg-linux-amd64 .
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o dist/autopkg-linux-arm64 .
clean:
	rm -rf dist
