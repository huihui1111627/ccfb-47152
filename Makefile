.PHONY: run build test race vet fmt bench clean

run: ## 启动网页控制台 (http://localhost:8080)
	go run ./cmd/shipdb -addr :8080 -ships 300

build: ## 编译全部包
	go build ./...

test: ## 运行全部自测
	go test ./... -count=1

race: ## 竞态检测 + 全部自测
	go test -race ./... -count=1

vet: ## go vet
	go vet ./...

fmt: ## 格式化所有 Go 文件
	gofmt -w cmd internal

bench: ## 保存点规模基准测试（输出日志中的 ns/op）
	go test ./internal/engine -run 'TestBenchmarkReportRuns|TestSavepointTenThousand' -count=1 -v

clean:
	rm -f /tmp/shipdb
