# rex-dispatch runs on your machine or in a sandbox; a Linux build of it also
# goes into the template, where it opens Claude and signs in.
.PHONY: all test dist clean
all:
	go build -o rex-dispatch ./cmd/rex-dispatch
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o rex-dispatch-linux-amd64 ./cmd/rex-dispatch

test:
	go vet ./...
	go test ./...

# Release binaries, named as install.sh downloads them.
dist:
	mkdir -p dist
	for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do \
		GOOS=$${t%/*} GOARCH=$${t#*/} CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o dist/rex-dispatch-$${t%/*}-$${t#*/} ./cmd/rex-dispatch || exit 1; \
	done

clean:
	rm -f rex-dispatch rex-dispatch-linux-amd64 dist/rex-dispatch-*
