# newsdesk —— 构建与自检
#
# 二进制装进 bin/（已 gitignore）。不写绝对路径：程序自己从可执行文件位置
# 往上找仓库根目录，也可以用 NEWSDESK_ROOT 指定。

GO      ?= go
BIN     := bin/newsdesk
VERSION := $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: all build test test-go test-ts check fmt fmt-check vet clean install doctor

all: build

build:
	@mkdir -p bin
	$(GO) -C go build -ldflags "-X main.version=$(VERSION)" -o ../$(BIN) ./cmd/newsdesk
	@echo "  → $(BIN)  ($(VERSION))"

test: test-go test-ts

test-go:
	$(GO) -C go test ./...

test-ts:
	@cd ts && [ -d node_modules ] || npm install --silent
	@cd ts && node --test

# 提交前跑这个
check: fmt-check vet test
	@cd ts && npx tsc --project tsconfig.json

fmt:
	$(GO) -C go fmt ./...

# fmt 是就地改写、永远退 0——在 CI 里等于没检查（工作区改了又丢弃）。
# 提交门禁必须用只读的 gofmt -l 判空，不合格就列文件并失败。
fmt-check:
	@files=$$(gofmt -l go/cmd go/internal); \
	if [ -n "$$files" ]; then echo "以下 Go 文件未格式化（跑 make fmt 修）:"; echo "$$files"; exit 1; fi

vet:
	$(GO) -C go vet ./...

install: build
	@echo "把 $(PWD)/bin 加进 PATH，或："
	@echo "  ln -sf $(PWD)/$(BIN) /usr/local/bin/newsdesk"

# 逐条实测配置、时间表、沙箱边界、发布链路
doctor: build
	@./$(BIN) doctor

clean:
	rm -rf bin
