.PHONY: build build-capi test test-cgo test-capi clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o build/fmpm ./cmd/fmpm

build-capi:
	CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -buildmode=c-shared -o build/libfmpm.so ./capi

test:
	go test -v ./...

test-cgo:
	CGO_ENABLED=1 go test -tags cgo_sqlite -v ./...

test-capi:
	CGO_ENABLED=1 go build -tags cgo_sqlite -buildmode=c-shared -o build/libfmpm.so ./capi
	gcc -Wall -Wextra -Werror -Icapi capi/test_capi.c -Lbuild -Wl,-rpath,'$$ORIGIN' -lfmpm -o build/test_capi
	@tmproot=$$(mktemp -d); ./build/test_capi "$$tmproot"; rm -rf "$$tmproot"

clean:
	rm -rf build
