PROFILE ?= developer
OFFLINE ?= 0

.PHONY: firmware test-firmware
firmware:
	python3 firmware/build.py --profile '$(PROFILE)' $(if $(filter 1,$(OFFLINE)),--offline)

test-firmware:
	python3 firmware/smoke.py --profile '$(PROFILE)'

GO ?= $(if $(wildcard $(CURDIR)/build/gateway/toolchain/go/bin/go),$(CURDIR)/build/gateway/toolchain/go/bin/go,go)
export GOCACHE ?= $(CURDIR)/build/gateway/gocache
export GOMODCACHE ?= $(CURDIR)/build/gateway/gomod
.PHONY: gateway test-gateway gateway-package gateway-image test-gateway-vm
gateway:
	mkdir -p build/gateway
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) -C gateway build -buildvcs=false -trimpath -ldflags='-s -w' -o ../build/gateway/campus-gatewayd .

test-gateway:
	$(GO) -C gateway test -race ./...

gateway-package: gateway
	python3 openwrt/package.py

gateway-image: gateway-package
	python3 firmware/build.py --profile developer --gateway $(if $(filter 1,$(OFFLINE)),--offline)

test-gateway-vm: gateway-mock
	python3 tests/vm.py

.PHONY: gateway-mock
gateway-mock:
	mkdir -p build/gateway
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) -C gateway build -buildvcs=false -trimpath -ldflags='-s -w' -o ../build/gateway/mock-campus ./cmd/mock-campus

.PHONY: test-gateway-kernel
test-gateway-kernel:
	unshare --user --map-root-user --net env CAMPUS_KERNEL_TEST=1 $(GO) -C gateway test -run '^TestKernelPolicy$$' -count=1 -v

.PHONY: test-gateway-stress test-gateway-capacity gateway-stress-binary
gateway-stress-binary: gateway-mock
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 $(GO) -C gateway test -c -ldflags='-s -w' -o ../build/gateway/stress.test .

test-gateway-stress: gateway-stress-binary
	CAMPUS_STRESS=1 python3 tests/vm.py

test-gateway-capacity: gateway-stress-binary
	CAMPUS_CAPACITY=1 python3 tests/vm.py
