.PHONY: test lint build clean completions man

test:
	go test ./...

lint:
	golangci-lint run
	actionlint .github/workflows/*.yml
	zizmor --pedantic --no-ignores .github/workflows

build:
	go build -o ./dist/work .

completions: build
	mkdir -p ./dist/completions
	./dist/work completion bash > ./dist/completions/work.bash
	./dist/work completion zsh > ./dist/completions/_work
	./dist/work completion fish > ./dist/completions/work.fish

man: build
	mkdir -p ./dist/man
	./dist/work man ./dist/man

clean:
	rm -rf ./dist
