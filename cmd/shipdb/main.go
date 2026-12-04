// Command shipdb starts the ShipDB in-process relational database kernel and
// serves the multi-session transaction console over HTTP.
package main

import (
	"context"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"shipdb/internal/engine"
	"shipdb/internal/server"
)

func main() {
	addr := flag.String("addr", ":8080", "HTTP 监听地址")
	seed := flag.Int64("seed", 20261205, "船籍数据固定随机种子")
	nShips := flag.Int("ships", 300, "生成的船条数")
	lockTimeout := flag.Duration("lock-timeout", 30*time.Second, "行锁等待超时")
	flag.Parse()

	eng := engine.NewEngine(engine.WithLockTimeout(*lockTimeout))
	seedSess, err := engine.SeedShips(eng, *seed, *nShips)
	if err != nil {
		log.Fatalf("初始化船籍数据失败: %v", err)
	}
	// The seeding session is internal; remove it from the console's session
	// list so the first browser window starts clean.
	eng.CloseSession(seedSess.ID)
	log.Printf("ShipDB 内核已启动: 固定种子 %d, 船籍 %d 条, 表 ships + 3 个索引", *seed, *nShips)

	srv := server.New(eng)
	httpSrv := &http.Server{
		Addr:              *addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		// No WriteTimeout: a session statement may legitimately block on a row
		// lock while the console polls the wait-for graph over other requests.
	}

	go func() {
		log.Printf("网页控制台: http://localhost%s/", *addr)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("HTTP 服务失败: %v", err)
		}
	}()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	<-stop
	log.Printf("收到退出信号, 正在关闭…")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(ctx); err != nil {
		log.Printf("优雅关闭失败: %v", err)
	}
}
