# SPDX-License-Identifier: MIT
#
# Identity hook. Called from the root Makefile ($(MAKE) -C hook, $(MAKE) -C hook check).
#   all    libgeforce_sriov.so (the shipped LD_PRELOAD library)
#   check  builds the behavioural fixtures into build/ and runs them (no GPU, driver or root)
#   clean  removes both

CC ?= cc
CFLAGS ?= -O2
WARN := -std=c11 -D_GNU_SOURCE -Wall -Wextra -Werror
CPPFLAGS += -I../include -Itests
LIB_CFLAGS := -fPIC -fvisibility=hidden
LIB_LDFLAGS := -shared -Wl,-z,defs -Wl,-z,now -Wl,-z,relro
LIB_LDLIBS := -Wl,--no-as-needed -l:libdl.so.2 -ldl -Wl,--as-needed

HEADERS := ../include/gs_hook.h ../include/gs_majors.h ../include/gs_devices.h
FIXTURE := tests/fixture.h
BUILD := build

all: libgeforce_sriov.so

libgeforce_sriov.so: gs_hook.c $(HEADERS)
	$(CC) $(WARN) $(CPPFLAGS) $(CFLAGS) $(LIB_CFLAGS) $(LDFLAGS) $(LIB_LDFLAGS) \
		-o $@ gs_hook.c $(LIB_LDLIBS)
	@$(MAKE) --no-print-directory check-abi

# Verify libgeforce_sriov.so requires no GLIBC symbol newer than 2.33
# (Unraid 6.12 / Slackware 15.0 ships glibc 2.33), no GLIBC_PRIVATE symbols,
# and preserves DT_NEEDED: libdl.so.2 even when built on glibc >= 2.34.
# Skips only if readelf is absent and REQUIRE_ABI_CHECK is not set.
check-abi: libgeforce_sriov.so
	@if ! command -v readelf >/dev/null 2>&1; then \
		if [ "$${REQUIRE_ABI_CHECK:-0}" = "1" ]; then \
			echo "ERROR: readelf not found for check-abi" >&2; exit 1; \
		fi; \
		echo "check-abi: readelf not found, skipping"; \
		exit 0; \
	fi; \
	bad=$$(readelf -V libgeforce_sriov.so | awk '/Name:[[:space:]]*GLIBC_/ { \
		for (i = 1; i <= NF; i++) { \
			if ($$i == "GLIBC_PRIVATE") { \
				print $$i; \
			} else if ($$i ~ /^GLIBC_[0-9]+\.[0-9]+/) { \
				v = $$i; sub(/^GLIBC_/, "", v); \
				n = split(v, a, "."); \
				maj = a[1] + 0; min = a[2] + 0; \
				if (maj > 2 || (maj == 2 && min > 33)) print $$i; \
			} \
		} \
	}'); \
	if [ -n "$$bad" ]; then \
		echo "ERROR: libgeforce_sriov.so requires unsupported GLIBC version (> 2.33 or GLIBC_PRIVATE):" >&2; \
		echo "$$bad" >&2; \
		exit 1; \
	fi; \
	if ! readelf -d libgeforce_sriov.so | grep -q 'NEEDED.*\[libdl\.so\.2\]'; then \
		echo "ERROR: libgeforce_sriov.so is missing DT_NEEDED libdl.so.2 (required for glibc <= 2.33)" >&2; \
		readelf -d libgeforce_sriov.so | grep NEEDED >&2 || true; \
		exit 1; \
	fi

# The test build differs only by -DGS_HOOK_TEST_ENV (test path overrides, stderr logging).
$(BUILD)/libgeforce_sriov_test.so: gs_hook.c $(HEADERS) | $(BUILD)
	$(CC) $(WARN) $(CPPFLAGS) $(CFLAGS) -DGS_HOOK_TEST_ENV $(LIB_CFLAGS) $(LDFLAGS) \
		$(LIB_LDFLAGS) -o $@ gs_hook.c $(LIB_LDLIBS)

$(BUILD)/fake_driver.so: tests/fake_driver.c $(FIXTURE) $(HEADERS) | $(BUILD)
	$(CC) $(WARN) $(CPPFLAGS) $(CFLAGS) $(LIB_CFLAGS) $(LDFLAGS) $(LIB_LDFLAGS) \
		-o $@ tests/fake_driver.c -ldl

# Must be named nvidia-vgpud: the hook acts only in a process of that name.
$(BUILD)/nvidia-vgpud: tests/vgpud.c $(FIXTURE) $(HEADERS) | $(BUILD)
	$(CC) $(WARN) $(CPPFLAGS) $(CFLAGS) $(LDFLAGS) -o $@ tests/vgpud.c -ldl -pthread

$(BUILD)/nvidia-vgpu-mgr: $(BUILD)/nvidia-vgpud
	cp $< $@

$(BUILD)/run_hook_tests: tests/run_hook_tests.c $(FIXTURE) $(HEADERS) | $(BUILD)
	$(CC) $(WARN) $(CPPFLAGS) $(CFLAGS) $(LDFLAGS) -o $@ tests/run_hook_tests.c

$(BUILD):
	mkdir -p $@

check: libgeforce_sriov.so check-abi $(BUILD)/libgeforce_sriov_test.so $(BUILD)/fake_driver.so \
		$(BUILD)/nvidia-vgpud $(BUILD)/nvidia-vgpu-mgr $(BUILD)/run_hook_tests
	$(BUILD)/run_hook_tests "$(CURDIR)/$(BUILD)/libgeforce_sriov_test.so" \
		"$(CURDIR)/$(BUILD)/fake_driver.so" "$(CURDIR)/$(BUILD)/nvidia-vgpud" \
		"$(CURDIR)/$(BUILD)/nvidia-vgpu-mgr"

clean:
	rm -rf $(BUILD) libgeforce_sriov.so

.PHONY: all check check-abi clean
