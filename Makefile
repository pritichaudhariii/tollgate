.PHONY: check test results run

check:
	test -z "$$(gofmt -l .)"
	go vet ./...
	go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...

test:
	go test -race -count=1 ./...

results:
	go run ./cmd/experiments -out results/experiments.json -report docs/RESULTS.md -chart docs/results.svg -check

run:
	go run ./cmd/mockllm & go run ./cmd/tollgate serve -config examples/local.json
