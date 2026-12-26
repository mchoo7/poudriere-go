# GNU make and BSD make. Keep the development and installed trees alike.
PREFIX ?= /usr/local
DESTDIR ?=
BUILDDIR ?= build
STAGE ?= dist/stage
ARCHIVE ?= dist/poudriere.txz
GO ?= go
GOFLAGS ?=
CC ?= cc
CFLAGS ?= -O2
LDFLAGS ?=

BIN = $(BUILDDIR)/bin/poudriere
TOOLS = $(BUILDDIR)/libexec/poudriere
# Portable bmake's sys.mk adds -nostdinc and DESTDIR/usr/include to CPPFLAGS.
# DESTDIR is only a staging root here. Use the caller's exported CPPFLAGS
# for cgo and let build-cpdup.sh inherit the same flags.
GO_ENV = CGO_ENABLED=1 CC="$(CC)" GOFLAGS="$(GOFLAGS)" CGO_CPPFLAGS="$${CPPFLAGS-}" CGO_CFLAGS="$(CFLAGS)" CGO_LDFLAGS="$(LDFLAGS)"
BUILD_CPDUP = CC="$(CC)" CFLAGS="$(CFLAGS)" LDFLAGS="$(LDFLAGS)" scripts/build-cpdup.sh

.PHONY: all check install stage dist clean $(BIN)

all: $(BIN) $(TOOLS)/cpdup

$(BUILDDIR)/.poudriere-build:
	@test -n "$(BUILDDIR)" && test "$(BUILDDIR)" != /
	@mkdir -p "$(BUILDDIR)/bin" "$(BUILDDIR)/sbin" "$(TOOLS)"
	@touch "$(BUILDDIR)/.poudriere-build"

# Let Go check its build cache, including embedded web assets and PREFIX.
$(BIN): $(BUILDDIR)/.poudriere-build
	$(GO_ENV) $(GO) build -trimpath -ldflags "-X poudriere/internal/config.DefaultEtc=$(PREFIX)/etc" -o "$@" .
	@for link in "$(BUILDDIR)/sbin/poudriered" "$(TOOLS)/poudriere-report"; do \
		test "$@" -ef "$$link" || ln -f "$@" "$$link" || exit 1; \
	done

$(TOOLS)/cpdup: $(BUILDDIR)/.poudriere-build scripts/build-cpdup.sh external/cpdup/src/*.c external/cpdup/src/*.h
	$(BUILD_CPDUP) "$(TOOLS)"

check: all
	$(GO_ENV) $(GO) vet ./...
	# On FreeBSD the race runtime can exit successfully before main with
	# ASLR enabled. Apply proccontrol only to race test executables.
	@set --; if [ "$$(uname -s)" = FreeBSD ]; then \
		set -- -exec '/usr/bin/proccontrol -m aslr -s disable'; \
	fi; \
	POUDRIERE_TEST_TOOLS="$$(cd "$(TOOLS)" && pwd)" $(GO_ENV) $(GO) test -race -count=1 "$$@" ./...

install: all
	scripts/install.sh "$(BUILDDIR)" "$(DESTDIR)" "$(PREFIX)"

stage: all
	scripts/dist.sh stage "$(BUILDDIR)" "$(STAGE)" "$(ARCHIVE)" "$(PREFIX)"

dist: stage
	scripts/dist.sh dist "$(BUILDDIR)" "$(STAGE)" "$(ARCHIVE)" "$(PREFIX)"

clean:
	scripts/dist.sh clean "$(BUILDDIR)" "$(STAGE)" "$(ARCHIVE)" "$(PREFIX)"
