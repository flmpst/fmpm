.PHONY: build test test-cgo clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o build/fmpm ./cmd/fmpm

test:
	go test -v ./...

test-cgo:
	CGO_ENABLED=1 go test -tags cgo_sqlite -v ./...

clean:
	rm -rf build
