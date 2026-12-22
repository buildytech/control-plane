.PHONY: build vet test validate entity-fingerprint entity-ddl entity-bind clean

BINARY ?= control-plane

build:
	go build -o $(BINARY) ./cmd/control-plane

vet:
	go vet ./...

test:
	go test -count=1 -race ./...

validate:
	bash scripts/validate-contracts.sh

entity-fingerprint:
	go run ./cmd/control-plane entity:fingerprint

entity-ddl:
	go run ./cmd/control-plane entity:ddl

entity-bind:
	go run ./cmd/control-plane entity:bind

clean:
	rm -f $(BINARY)
