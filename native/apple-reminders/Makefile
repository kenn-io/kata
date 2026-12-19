.PHONY: build bundle test install verify-install authorize discover clean

PRODUCT := kata-reminders
BUNDLE := KataReminders.app
BUILD_DIR := .build/release
BUNDLE_DIR := $(BUILD_DIR)/$(BUNDLE)
INSTALL_DIR ?= $(HOME)/.local/lib/kata
BIN_DIR ?= $(HOME)/.local/bin
INSTALLED_BUNDLE := $(INSTALL_DIR)/$(BUNDLE)
SWIFT_PLUGIN ?= $(dir $(shell xcrun --find swiftc))../lib/swift/host/plugins/testing/libTestingMacros.dylib

build:
	swift build -c release --product $(PRODUCT)

bundle: build
	rm -rf -- "$(BUNDLE_DIR)"
	mkdir -p "$(BUNDLE_DIR)/Contents/MacOS" "$(BUNDLE_DIR)/Contents/Resources"
	cp "$(BUILD_DIR)/$(PRODUCT)" "$(BUNDLE_DIR)/Contents/MacOS/$(PRODUCT)"
	cp Resources/Info.plist "$(BUNDLE_DIR)/Contents/Info.plist"
	/usr/bin/codesign --force --deep --sign - "$(BUNDLE_DIR)"

test:
	swift test -Xswiftc -load-plugin-library -Xswiftc "$(SWIFT_PLUGIN)"

install: bundle
	mkdir -p "$(INSTALL_DIR)" "$(BIN_DIR)"
	rm -rf -- "$(INSTALLED_BUNDLE)"
	cp -R "$(BUNDLE_DIR)" "$(INSTALLED_BUNDLE)"
	ln -sf "$(INSTALLED_BUNDLE)/Contents/MacOS/$(PRODUCT)" "$(BIN_DIR)/$(PRODUCT)"
	@echo "Installed $(BIN_DIR)/$(PRODUCT) (bundle: $(INSTALLED_BUNDLE))"

verify-install:
	@set -eu; \
	tmp_dir="$$(mktemp -d "$${TMPDIR:-/tmp}/kata-reminders-install.XXXXXX")"; \
	trap 'rm -rf -- "$$tmp_dir"' EXIT; \
	$(MAKE) install INSTALL_DIR="$$tmp_dir/lib/kata" BIN_DIR="$$tmp_dir/bin"; \
	bundle="$$tmp_dir/lib/kata/$(BUNDLE)"; \
	test -L "$$tmp_dir/bin/$(PRODUCT)"; \
	test -x "$$tmp_dir/bin/$(PRODUCT)"; \
	test -f "$$bundle/Contents/MacOS/$(PRODUCT)"; \
	/usr/bin/plutil -extract NSRemindersFullAccessUsageDescription raw -o - "$$bundle/Contents/Info.plist" >/dev/null; \
	/usr/bin/codesign --verify --deep --strict "$$bundle"; \
	test "$$(readlink "$$tmp_dir/bin/$(PRODUCT)")" = "$$bundle/Contents/MacOS/$(PRODUCT)"; \
	echo "Verified isolated install layout (helper was not invoked)"

authorize:
	printf '%s\n' '{"version":1,"action":"authorize"}' | "$(BIN_DIR)/$(PRODUCT)"

discover:
	printf '%s\n' '{"version":1,"action":"lists"}' | "$(BIN_DIR)/$(PRODUCT)"

clean:
	swift package clean
