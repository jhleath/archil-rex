# rex-dispatch runs on your machine; a Linux build of it also goes into the
# template sandbox, where it runs the template session.
.PHONY: all clean
all:
	go build -o rex-dispatch .
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o rex-dispatch-linux-amd64 .
clean:
	rm -f rex-dispatch rex-dispatch-linux-amd64
