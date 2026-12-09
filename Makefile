# WattHarbor 仓库任务入口：统一托管 Go 后端检查、契约/集成测试、构建与开发栈控制。
SHELL := /bin/sh
.DEFAULT_GOAL := help

TASKS := fmt lint vuln test test-contract test-integration build build-all check clean dev-up dev-down

SERVICES := gateway central simulator
BACKEND_GO := backend
BIN_DIR := bin
INTEGRATION_VARS := TEST_MYSQL_URL TEST_REDIS_URL
GOLANGCI_LINT ?= golangci-lint
GOVULNCHECK ?= govulncheck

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
	@echo "    自动准备隔离单库 wattharbor 并测试：bash scripts/db/test-integration.sh"
	@echo "    契约测试：make test-contract（核对协议与三装配面/Gateway 契约，无需数据库）。"
	@echo "    漏洞扫描：make vuln（执行 govulncheck，需安装 govulncheck 并可访问漏洞库）。"
	@echo "check 顺序执行 gofmt/goimports 检查、go vet、golangci-lint 与 go test -race；构建产物位于 bin/。"
	@echo "clean 仅删除 bin/；dev-down 保留容器与数据卷。"

fmt:
	@command -v "$(GOLANGCI_LINT)" >/dev/null 2>&1 || { \
		echo "缺少 $(GOLANGCI_LINT)。可执行 brew install golangci-lint 安装。" >&2; \
		exit 2; \
	}
	cd $(BACKEND_GO) && $(GOLANGCI_LINT) fmt ./...

lint:
	@command -v "$(GOLANGCI_LINT)" >/dev/null 2>&1 || { \
		echo "缺少 $(GOLANGCI_LINT)。可执行 brew install golangci-lint 安装。" >&2; \
		exit 2; \
	}
	cd $(BACKEND_GO) && go vet ./...
	cd $(BACKEND_GO) && $(GOLANGCI_LINT) run ./...

vuln:
	@command -v "$(GOVULNCHECK)" >/dev/null 2>&1 || { \
		echo "缺少 $(GOVULNCHECK)。可执行 go install golang.org/x/vuln/cmd/govulncheck@latest 安装。" >&2; \
		exit 2; \
	}
	cd $(BACKEND_GO) && $(GOVULNCHECK) ./...

test:
	cd $(BACKEND_GO) && go test -race ./...

test-contract:
	cd $(BACKEND_GO) && go test -race ./internal/central/... ./internal/gateway ./internal/gateway/internalapi ./internal/protocol/dc589

test-integration:
	@for var in $(INTEGRATION_VARS); do \
		eval "val=\$$$${var}"; \
		if [ -z "$$(printf '%s' "$$val" | tr -d '[:space:]')" ]; then \
			echo "缺少真库测试连接或证书配置。可执行 bash scripts/db/test-integration.sh 自动启动隔离环境。" >&2; \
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

check:
	@command -v "$(GOLANGCI_LINT)" >/dev/null 2>&1 || { \
		echo "缺少 $(GOLANGCI_LINT)。可执行 brew install golangci-lint 安装。" >&2; \
		exit 2; \
	}
	@unformatted="$$(cd $(BACKEND_GO) && gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then \
		echo "以下 Go 文件未格式化："; \
		echo "$$unformatted"; \
		exit 1; \
	fi
	@lint_diff="$$(cd $(BACKEND_GO) && $(GOLANGCI_LINT) fmt --diff ./...)"; \
	lint_status=$$?; \
	if [ "$$lint_status" -ne 0 ] || [ -n "$$lint_diff" ]; then \
		echo "以下 Go 文件未通过 golangci-lint 格式检查："; \
		printf '%s\n' "$$lint_diff"; \
		exit 1; \
	fi
	$(MAKE) lint
	$(MAKE) test

clean:
	rm -rf $(BIN_DIR)

dev-up:
	docker compose -f deploy/composer/compose.dev.yaml up -d --build --wait --remove-orphans
	@echo "Admin: http://127.0.0.1:5173/admin/ (admin / ChangeMe!Admin2026)"
	@echo "WattHarbor API: http://127.0.0.1:8080"
	@echo "User H5: http://127.0.0.1:5174/ (tester-1)"
	@echo "Simulator: http://127.0.0.1:9190/simulator/"

dev-down:
	docker compose -f deploy/composer/compose.dev.yaml stop
