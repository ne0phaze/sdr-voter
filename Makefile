BINARY := sdr-voter
PKG := ./cmd/sdr-voter
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
LINUX_ARCHES := amd64 arm64 armhf
WIN_RTLSDR_ZIP := dist/cache/Release.zip

.PHONY: all build test vet fmt clean cross-amd64 cross-arm64 cross-armhf cross-windows-amd64 cross-all package run-synth

all: build

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(BINARY) $(PKG)

test:
	go test -race -v ./...

vet:
	go vet ./...

fmt:
	gofmt -w .

cross-amd64:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-linux-amd64 $(PKG)

cross-arm64:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-linux-arm64 $(PKG)

cross-armhf:
	CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-linux-armhf $(PKG)

cross-windows-amd64:
	CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -trimpath -ldflags "$(LDFLAGS)" -o dist/$(BINARY)-windows-amd64.exe $(PKG)

cross-all: cross-amd64 cross-arm64 cross-armhf cross-windows-amd64

package: cross-all
	@rm -rf dist/release
	@mkdir -p dist/release
	@chmod +x scripts/install.sh scripts/uninstall.sh
	@for arch in $(LINUX_ARCHES); do \
		stage="dist/release/$(BINARY)-$(VERSION)-linux-$$arch"; \
		mkdir -p "$$stage"; \
		cp "dist/$(BINARY)-linux-$$arch" "$$stage/$(BINARY)"; \
		chmod +x "$$stage/$(BINARY)"; \
		cp configs/sdr-voter.example.toml "$$stage/sdr-voter.example.toml"; \
		cp packaging/sdr-voter.service "$$stage/sdr-voter.service"; \
		cp scripts/install.sh "$$stage/install.sh"; \
		cp scripts/uninstall.sh "$$stage/uninstall.sh"; \
		cp README.md "$$stage/README.md"; \
		cp LICENSE "$$stage/LICENSE"; \
		tar -C dist/release -czf "dist/release/$(BINARY)-$(VERSION)-linux-$$arch.tar.gz" "$(BINARY)-$(VERSION)-linux-$$arch"; \
		rm -rf "$$stage"; \
	done
	@stage="dist/release/$(BINARY)-$(VERSION)-windows-amd64"; \
		mkdir -p "$$stage"; \
		cp "dist/$(BINARY)-windows-amd64.exe" "$$stage/$(BINARY).exe"; \
		cp configs/sdr-voter.example.toml "$$stage/sdr-voter.example.toml"; \
		cp scripts/install.ps1 "$$stage/install.ps1"; \
		cp scripts/uninstall.ps1 "$$stage/uninstall.ps1"; \
		cp README.md "$$stage/README.md"; \
		cp LICENSE "$$stage/LICENSE"; \
		if [ -f "$(WIN_RTLSDR_ZIP)" ]; then \
			python3 -c 'import zipfile, os, sys; z=zipfile.ZipFile(sys.argv[1]); dst=sys.argv[2]; files=["x64/rtl_tcp.exe","x64/rtl_sdr.exe","x64/rtl_test.exe","x64/rtlsdr.dll","x64/pthreadVC2.dll","x64/msvcr100.dll"]; [open(os.path.join(dst, os.path.basename(f)),"wb").write(z.read(f)) for f in files]' "$(WIN_RTLSDR_ZIP)" "$$stage"; \
			cp packaging/THIRD_PARTY_NOTICES.windows.txt "$$stage/THIRD_PARTY_NOTICES.txt"; \
		else \
			echo "WARNING: $(WIN_RTLSDR_ZIP) not found; building Windows zip without bundled rtl_tcp.exe/rtlsdr.dll"; \
		fi; \
		(cd dist/release && zip -rq "$(BINARY)-$(VERSION)-windows-amd64.zip" "$(BINARY)-$(VERSION)-windows-amd64"); \
		rm -rf "$$stage"
	@cp scripts/install.sh dist/release/install.sh
	@cp scripts/uninstall.sh dist/release/uninstall.sh
	@cp scripts/install.ps1 dist/release/install.ps1
	@cp scripts/uninstall.ps1 dist/release/uninstall.ps1
	@cd dist/release && sha256sum $(BINARY)-$(VERSION)-linux-*.tar.gz $(BINARY)-$(VERSION)-windows-*.zip install.sh uninstall.sh install.ps1 uninstall.ps1 > SHA256SUMS
	@ls -lh dist/release/

run-synth: build
	./bin/$(BINARY) --backend synth --ctcss 100.0 --duration 10s

clean:
	rm -rf bin dist
