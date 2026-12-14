BIN ?= vitals
VERSION ?= $(shell git describe --tags --always 2>/dev/null || echo dev)

.PHONY: build test vet run docker clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o $(BIN) ./cmd/vitals

test:
	go test ./...

vet:
	go vet ./...

run: build
	./$(BIN) -data-dir ./data -listen 127.0.0.1:19990

docker:
	docker build -t vitals:$(VERSION) .

clean:
	rm -f $(BIN)
