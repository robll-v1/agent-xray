BINARY := bin/agent-xray

.PHONY: build vet test smoke clean

build:
	mkdir -p "bin"
	CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "$(BINARY)" ./cmd/agent-xray

vet:
	CGO_ENABLED=0 go vet ./...

test:
	go test -race -count=1 ./...

smoke: build
	"./$(BINARY)" smoke

clean:
	rm -rf "bin" coverage.* tmp-export-*.html
