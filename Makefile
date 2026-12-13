BINARY := ciel

COUNT := $(shell git rev-list --count HEAD 2>/dev/null)
HASH  := $(shell git rev-parse HEAD 2>/dev/null | cut -c1-6)

# Keep the defaults from main.go when there is no git history.
ifneq ($(HASH),)
LDFLAGS := -X main.commitCount=$(COUNT) -X main.commitHash=$(HASH)
endif

.PHONY: build install clean version

build:
	go build -ldflags "$(LDFLAGS)" -o $(BINARY) .

install:
	go install -ldflags "$(LDFLAGS)" .

version: build
	./$(BINARY) --version

clean:
	rm -f $(BINARY)