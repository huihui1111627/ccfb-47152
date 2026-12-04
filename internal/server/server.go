// Package server exposes the ShipDB engine over HTTP and serves the embedded
// single-page control console.
package server

import (
	"context"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"sync/atomic"
	"time"

	"shipdb/internal/engine"
)

// Server wires an engine to HTTP routes. The engine pointer is atomic so the
// admin reseed action can swap in a fresh instance.
type Server struct {
	eng atomic.Pointer[engine.Engine]
	mux *http.ServeMux
}

func New(eng *engine.Engine) *Server {
	s := &Server{mux: http.NewServeMux()}
	s.eng.Store(eng)
	s.routes()
	return s
}

func (s *Server) Engine() *engine.Engine { return s.eng.Load() }

func (s *Server) Handler() http.Handler { return s.mux }

func (s *Server) routes() {
	s.mux.HandleFunc("GET /", s.handleIndex)
	s.mux.HandleFunc("GET /api/health", s.handleHealth)
	s.mux.HandleFunc("POST /api/sessions", s.handleCreateSession)
	s.mux.HandleFunc("GET /api/sessions", s.handleListSessions)
	s.mux.HandleFunc("GET /api/sessions/{id}", s.handleGetSession)
	s.mux.HandleFunc("DELETE /api/sessions/{id}", s.handleDeleteSession)
	s.mux.HandleFunc("POST /api/sessions/{id}/exec", s.handleExec)
	s.mux.HandleFunc("GET /api/graph", s.handleGraph)
	s.mux.HandleFunc("GET /api/catalog", s.handleCatalog)
	s.mux.HandleFunc("GET /api/bench/savepoints", s.handleBench)
	s.mux.HandleFunc("POST /api/admin/reseed", s.handleReseed)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"ok": false, "code": code, "error": msg})
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" && r.URL.Path != "/index.html" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(indexHTML)
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	e := s.Engine()
	writeJSON(w, 200, map[string]any{
		"ok":         true,
		"service":    "shipdb",
		"time":       time.Now().Format(time.RFC3339),
		"started_at": e.StartedAt.Format(time.RFC3339),
	})
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	sess := s.Engine().CreateSession()
	writeJSON(w, 200, sess.State())
}

func (s *Server) handleListSessions(w http.ResponseWriter, r *http.Request) {
	g := s.Engine().Graph()
	sort.Slice(g.Sessions, func(i, j int) bool { return g.Sessions[i].ID < g.Sessions[j].ID })
	writeJSON(w, 200, g.Sessions)
}

func (s *Server) handleGetSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, ok := s.Engine().GetSession(id)
	if !ok {
		writeError(w, 404, "SESSION_NOT_FOUND", "会话 "+id+" 不存在")
		return
	}
	writeJSON(w, 200, sess.State())
}

func (s *Server) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.Engine().CloseSession(id) {
		writeError(w, 404, "SESSION_NOT_FOUND", "会话 "+id+" 不存在")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

type execRequest struct {
	SQL string `json:"sql"`
}

func (s *Server) handleExec(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	sess, ok := s.Engine().GetSession(id)
	if !ok {
		writeError(w, 404, "SESSION_NOT_FOUND", "会话 "+id+" 不存在")
		return
	}
	var req execRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, 400, engine.ErrParse, "请求体不是合法 JSON: "+err.Error())
		return
	}
	if req.SQL == "" {
		writeError(w, 400, engine.ErrParse, "sql 不能为空")
		return
	}
	// Use the request context so a disconnected browser unblocks a lock wait.
	res := s.Engine().ExecSQL(r.Context(), sess, req.SQL)
	writeJSON(w, 200, res)
}

func (s *Server) handleGraph(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.Engine().Graph())
}

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.Engine().Catalog())
}

func (s *Server) handleBench(w http.ResponseWriter, r *http.Request) {
	counts := []int{100, 300, 1000, 3000, 8000, 16000}
	if q := r.URL.Query().Get("counts"); q != "" {
		counts = nil
		for _, part := range splitComma(q) {
			n, err := strconv.Atoi(part)
			if err != nil || n <= 0 || n > 50000 {
				writeError(w, 400, "BAD_COUNTS", "counts 必须是 1..50000 的逗号分隔正整数")
				return
			}
			counts = append(counts, n)
		}
	}
	// Benchmark runs its own isolated engines; bound request time.
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	done := make(chan engine.BenchReport, 1)
	go func() { done <- engine.RunSavepointBenchmarks(counts) }()
	select {
	case rep := <-done:
		writeJSON(w, 200, rep)
	case <-ctx.Done():
		writeError(w, 504, "BENCH_TIMEOUT", "性能基准超时")
	}
}

func splitComma(s string) []string {
	var out []string
	cur := ""
	for _, c := range s {
		if c == ',' {
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
			continue
		}
		cur += string(c)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

type reseedRequest struct {
	Seed int64 `json:"seed"`
	N    int   `json:"n"`
}

// handleReseed swaps in a fresh engine with deterministic ship data. The old
// engine and its sessions are discarded (the console reloads its session list).
func (s *Server) handleReseed(w http.ResponseWriter, r *http.Request) {
	var req reseedRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	if req.Seed == 0 {
		req.Seed = 20261205
	}
	if req.N <= 0 {
		req.N = 300
	}
	if req.N > 5000 {
		req.N = 5000
	}
	e := engine.NewEngine(engine.WithLockTimeout(30 * time.Second))
	seedSess, err := engine.SeedShips(e, req.Seed, req.N)
	if err != nil {
		writeError(w, 500, "SEED_FAILED", err.Error())
		return
	}
	e.CloseSession(seedSess.ID)
	s.eng.Store(e)
	writeJSON(w, 200, map[string]any{"ok": true, "seed": req.Seed, "ships": req.N})
}
