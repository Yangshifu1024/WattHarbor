# WattHarbor 仓库任务入口：统一托管 Go 后端检查、契约/集成测试、构建与开发栈控制。
SHELL := /bin/sh
.DEFAULT_GOAL := help

TASKS := fmt lint test test-contract test-integration build build-all check-rules check clean dev-up dev-down

SERVICES := gateway central simulator
BACKEND_GO := backend-go
BIN_DIR := bin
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
	@echo "单服务构建：make build SERVICE=<服务>"
	@echo "服务：$(SERVICES)"
	@echo "真库测试：设置 $(INTEGRATION_VARS) 后执行 make test-integration。"
	@echo "    自动准备隔离数据库并测试：node scripts/db/test-integration.mjs"
	@echo "    契约测试：make test-contract（核对协议与三装配面/Gateway 契约，无需数据库）。"
	@echo "    规则层检查：make check-rules（只读文档与迁移 schema，不连数据库）。"
	@echo "check 顺序执行 check-rules、gofmt 检查、go vet 与 go test -race；构建产物位于 bin/。"
	@echo "clean 仅删除 bin/；dev-down 保留容器与数据卷。"

check-rules:
	node scripts/rules/check-rules.mjs

fmt:
	cd $(BACKEND_GO) && gofmt -w .

lint:
	cd $(BACKEND_GO) && go vet ./...

test:
	cd $(BACKEND_GO) && go test -race ./...

test-contract:
	cd $(BACKEND_GO) && go test -race ./bootstrap ./internal/app/... ./internal/protocol/dc589 ./internal/gateway/httpapi

test-integration:
	@for var in $(INTEGRATION_VARS); do \
		eval "val=\$$$${var}"; \
		if [ -z "$$(printf '%s' "$$val" | tr -d '[:space:]')" ]; then \
			echo "缺少真库测试连接或证书配置。可执行 node scripts/db/test-integration.mjs 自动启动隔离环境。" >&2; \
			exit 2; \
		fi; \
	done
	cd $(BACKEND_GO) && go test -race ./...

build:
	@case "$(SERVICE)" in \
		gateway|central|simulator) ;; \
		*) echo "用法：make build SERVICE=<服务>；服务：$(SERVICES)" >&2; exit 2 ;; \
	esac
	mkdir -p $(BIN_DIR)
	cd $(BACKEND_GO) && go build -o "../$(BIN_DIR)/$(SERVICE)$(EXE)" "./cmd/$(SERVICE)"

build-all:
	mkdir -p $(BIN_DIR)
	@for svc in $(SERVICES); do \
		(cd $(BACKEND_GO) && go build -o "../$(BIN_DIR)/$$svc$(EXE)" "./cmd/$$svc") || exit $$?; \
	done

check: check-rules
	@unformatted="$$(cd $(BACKEND_GO) && gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then \
		echo "以下 Go 文件未格式化："; \
		echo "$$unformatted"; \
		exit 1; \
	fi
	$(MAKE) lint
	$(MAKE) test

clean:
	rm -rf $(BIN_DIR)

dev-up:
	node scripts/dev/start.mjs

dev-down:
	docker compose -f deploy/compose.dev.yaml stop
