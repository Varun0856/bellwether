
.PHONY: test build run docker fmt

test:
	go vet ./... && go test -race -count=1 ./...

build:
	CGO_ENABLED=0 go build -trimpath -o bin/bellwether ./cmd/bellwether

run: build
	BELLWETHER_AUTH_DISABLED=true ./bin/bellwether

docker:
	docker build -t bellwether:dev .

fmt:
	gofmt -w .
