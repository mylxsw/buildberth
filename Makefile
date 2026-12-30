PLATFORMS := darwin-arm64 darwin-amd64 linux-arm64 linux-amd64
ARCHIVES := $(PLATFORMS:%=dist/buildberth-%.tar.gz)

.PHONY: build dist
build:
	CGO_ENABLED=0 go build -trimpath -o buildberth .

dist: $(ARCHIVES)
	cd dist && shasum -a 256 $(notdir $(ARCHIVES)) > SHA256SUMS

dist/buildberth-%.tar.gz: $(wildcard *.go) go.mod go.sum LICENSE README.md Makefile
	@set -eu; \
	mkdir -p dist; \
	work=$$(mktemp -d dist/work.XXXXXXXX); \
	trap 'rm -rf "$$work"' EXIT; \
	echo "Building $*"; \
	CGO_ENABLED=0 GOOS=$(word 1,$(subst -, ,$*)) GOARCH=$(word 2,$(subst -, ,$*)) \
		go build -trimpath -buildvcs=false -ldflags="-s -w" -o "$$work/buildberth" .; \
	cp LICENSE README.md "$$work"; \
	goroot=$$(go env GOROOT); \
	go_license="$$goroot/LICENSE"; \
	if [ ! -f "$$go_license" ] && [ "$${goroot##*/}" = libexec ]; then go_license="$$goroot/../LICENSE"; fi; \
	cp "$$go_license" "$$work/LICENSE-go"; \
	cp "$$(go list -m -f '{{.Dir}}' golang.org/x/sys)/LICENSE" "$$work/LICENSE-sys"; \
	cp "$$(go list -m -f '{{.Dir}}' golang.org/x/text)/LICENSE" "$$work/LICENSE-text"; \
	tar -C "$$work" -czf "$$work/bundle.tar.gz" buildberth README.md LICENSE LICENSE-go LICENSE-sys LICENSE-text; \
	mv "$$work/bundle.tar.gz" "$@"
