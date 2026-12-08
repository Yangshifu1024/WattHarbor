# WattHarbor 仓库任务入口：替代原 tasks.mjs，统一托管 Rust 现行门禁与 Go 并行重构任务。
SHELL := /bin/sh
.DEFAULT_GOAL := help

TASKS := fmt lint test test-contract test-integration build build-all check-rules check clean dev-up dev-down go-fmt go-vet go-test go-check go-build go-build-all

SERVICES := gateway central simulator
BACKEND_RUST := backend
BACKEND_GO := backend-go
BIN_DIR := bin
BIN_GO_DIR := bin/go
RUST_TARGET := $(BACKEND_RUST)/target
INTEGRATION_VARS := TEST_MYSQL_URL TEST_GATEWAY_MYSQL_URL TEST_WORKER_MYSQL_URL TEST_MYSQL_CA TEST_MYSQL_WRONG_HOST_URL TEST_MYSQL_WRONG_CA TEST_REDIS_URL

ifeq ($(OS),Windows_NT)
	EXE := .exe
else
	EXE :=
endif

.PHONY: help $(TASKS)

help:
	@echo "用法：make <任务>"
	@echo "任务：$(TASKS)"
	@echo "单服务构建：make build SERVICE=<服务> 或 make go-build SERVICE=<服务>"
	@echo "服务：$(SERVICES)"
	@echo "真库测试：设置 $(INTEGRATION_VARS) 后执行 make test-integration。"
	@echo "    自动准备隔离数据库并测试：node scripts/db/test-integration.mjs"
	@echo "    契约测试：make test-contract（核对协议与独立 Central 用例，无需数据库）。"
	@echo "    规则层检查：make check-rules（只读文档与迁移 schema，不连数据库）。"
	@echo "check 顺序执行 check-rules、Rust 格式检查、lint、test；构建产物位于 bin/。"
	@echo "go-check 顺序执行 check-rules、Go 格式检查、go vet 与 go test -race。"
	@echo "clean 仅删除 bin/；dev-down 保留容器与数据卷。"

check-rules:
	node scripts/rules/check-rules.mjs

fmt:
	cd $(BACKEND_RUST) && cargo fmt --all

lint:
	cd $(BACKEND_RUST) && cargo clippy --locked --workspace --all-targets -- -D warnings

test:
	cd $(BACKEND_RUST) && cargo test --locked --workspace

test-contract:
	cd $(BACKEND_RUST) && cargo test --locked -p central
	cd $(BACKEND_RUST) && cargo test --locked -p protocol-dc589 --no-default-features

test-integration:
	@for var in $(INTEGRATION_VARS); do \
		eval "val=\$$$${var}"; \
		if [ -z "$$(printf '%s' "$$val" | tr -d '[:space:]')" ]; then \
			echo "缺少真库测试连接或证书配置。可执行 node scripts/db/test-integration.mjs 自动启动隔离环境。" >&2; \
			exit 2; \
		fi; \
	done
	cd $(BACKEND_RUST) && cargo test --locked -p backend-infra -- --ignored
	cd $(BACKEND_RUST) && TEST_MYSQL_URL="$(TEST_GATEWAY_MYSQL_URL)" cargo test --locked -p gateway -- --ignored
	cd $(BACKEND_RUST) && MYSQL_CA_PATH="$(TEST_MYSQL_CA)" cargo test --locked -p central -- --ignored --skip tests::serve_long_order_fixture

build:
	@case "$(SERVICE)" in \
		gateway|central|simulator) ;; \
		*) echo "用法：make build SERVICE=<服务>；服务：$(SERVICES)" >&2; exit 2 ;; \
	esac
	cd $(BACKEND_RUST) && cargo build --release --locked --bins --target-dir target -p "$(SERVICE)"
	mkdir -p $(BIN_DIR)
	cp "$(RUST_TARGET)/release/$(SERVICE)$(EXE)" "$(BIN_DIR)/$(SERVICE)$(EXE)"

build-all:
	cd $(BACKEND_RUST) && cargo build --release --locked --bins --target-dir target --workspace
	mkdir -p $(BIN_DIR)
	@for svc in $(SERVICES); do \
		cp "$(RUST_TARGET)/release/$$svc$(EXE)" "$(BIN_DIR)/$$svc$(EXE)"; \
	done

check: check-rules
	cd $(BACKEND_RUST) && cargo fmt --all -- --check
	$(MAKE) lint
	$(MAKE) test

clean:
	rm -rf $(BIN_DIR)

dev-up:
	node scripts/dev/start.mjs

dev-down:
	docker compose -f deploy/compose.dev.yaml stop

go-fmt:
	cd $(BACKEND_GO) && gofmt -w .

go-vet:
	cd $(BACKEND_GO) && go vet ./...

go-test:
	cd $(BACKEND_GO) && go test -race ./...

go-check: check-rules
	@unformatted="$$(cd $(BACKEND_GO) && gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then \
		echo "以下 Go 文件未格式化："; \
		echo "$$unformatted"; \
		exit 1; \
	fi
	$(MAKE) go-vet
	$(MAKE) go-test

go-build:
	@case "$(SERVICE)" in \
		gateway|central|simulator) ;; \
		*) echo "用法：make go-build SERVICE=<服务>；服务：$(SERVICES)" >&2; exit 2 ;; \
	esac
	mkdir -p $(BIN_GO_DIR)
	cd $(BACKEND_GO) && go build -o "../$(BIN_GO_DIR)/$(SERVICE)$(EXE)" "./cmd/$(SERVICE)"

go-build-all:
	mkdir -p $(BIN_GO_DIR)
	@for svc in $(SERVICES); do \
		(cd $(BACKEND_GO) && go build -o "../$(BIN_GO_DIR)/$$svc$(EXE)" "./cmd/$$svc") || exit $$?; \
	done
