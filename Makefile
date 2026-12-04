STATICCHECK := honnef.co/go/tools/cmd/staticcheck@2026.2.2
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@latest

ENGINE := engine/build/tsbox-engine.wasm
SHA256 = $$( (sha256sum $(1) 2>/dev/null || shasum -a 256 $(1)) | cut -d' ' -f1)

.PHONY: test test-unit test-e2e engine engine-hash lint vet staticcheck vulncheck fmt bench clean

## test: unit + end-to-end tests
test: test-unit test-e2e

## test-unit: fast tests of pure Go logic; never needs the engine
test-unit:
	go test -race -count=1 -shuffle=on ./...

## engine: build the WebAssembly engine from pinned, verified sources (engine/build.sh)
engine: $(ENGINE)
$(ENGINE): engine/tsbox_engine.c engine/build.sh
	engine/build.sh $(ENGINE)

## engine-hash: print the built engine's sha256 (what EngineSHA256 should be for a release)
engine-hash: $(ENGINE)
	@echo $(call SHA256,$(ENGINE))

## test-e2e: executes TypeScript in the sandbox, the HTTP handler, and the example service binary
test-e2e: $(ENGINE)
	TSBOX_ENGINE_PATH=$(abspath $(ENGINE)) TSBOX_ENGINE_SHA256=$(call SHA256,$(ENGINE)) \
		go test -tags e2e -race -count=1 -timeout 10m ./...

## lint: formatting, vet, staticcheck, vulnerability scan
lint: vet staticcheck vulncheck
	@test -z "$$(gofmt -l .)" || (echo "gofmt needed:"; gofmt -l .; exit 1)
	go mod tidy -diff

vet:
	go vet ./...
	go vet -tags e2e ./...

staticcheck:
	go run $(STATICCHECK) ./...
	go run $(STATICCHECK) -tags e2e ./...

vulncheck:
	go run $(GOVULNCHECK) ./...

fmt:
	gofmt -w .

bench: $(ENGINE)
	TSBOX_ENGINE_PATH=$(abspath $(ENGINE)) TSBOX_ENGINE_SHA256=$(call SHA256,$(ENGINE)) \
		go test -tags e2e -run '^$$' -bench . ./...

clean:
	rm -rf engine/build
